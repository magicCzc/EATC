package quota

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/magicCzc/EATC/gateway/internal/redisx"
	"github.com/redis/go-redis/v9"
)

// Store 是额度存储的抽象接口。
//
// 说明：抽出接口是为了让额度层可以在没有 Redis 的环境下
// 被替换实现（测试替身、内存实现），而不影响上层调用方。
type Store interface {
	// Reserve 原子预占额度。
	Reserve(ctx context.Context, scope Scope, limit int64, idemKey string, cost int64, ttl int64) (ReserveResult, error)
	// Settle 原子结算，用真实用量替换预占值。
	Settle(ctx context.Context, scope Scope, idemKey string, actualCost int64, ttl int64) (SettleResult, error)
	// Release 异常路径全额释放预占。
	Release(ctx context.Context, scope Scope, idemKey string, ttl int64) error
	// Reclaim 回收已过期但未结算的预占。
	//
	// 说明：单桶语义，只能回收指定作用域的桶。
	// 命名空间级回收请用 ReclaimNamespace。
	Reclaim(ctx context.Context, scope Scope, limit int64, ttl int64) (int64, int64, error)
	// ReclaimNamespace 回收指定命名空间下全部桶的过期预占。
	//
	// 说明：回收任务用它做全量扫描。
	// 相比逐桶调用 Reclaim，它的优势是不需要预先知道有哪些桶——
	// 桶的组合（主体×模型×类别）随策略动态变化，
	// 调用方无法枚举。
	//
	// 参数说明：
	//   - ctx: 上下文
	//   - namespace: 命名空间，通常是租户 ID
	//   - limit: 单次回收的最大条数
	//   - ttl: 桶过期秒数
	//
	// 返回说明：
	//   - int64: 回收的预占条数
	//   - int64: 归还的额度总量
	//   - error: 执行失败
	ReclaimNamespace(ctx context.Context, namespace string, limit int64, ttl int64) (int64, int64, error)
	// Used 查询累计已用量。
	Used(ctx context.Context, scope Scope) (int64, error)
	// BucketUsed 查询桶内当前净占用额度。
	BucketUsed(ctx context.Context, scope Scope) (int64, error)
	// Ping 检查底层存储是否可用。
	//
	// 说明：
	//   供网关的 /readyz 就绪探针使用。
	//   额度层是 fail-close 的——存储不可用等于无法保证预算硬上限，
	//   此时实例应该退出流量而不是继续接单。
	Ping(ctx context.Context) error
}

// ChainStore 是支持多桶原子预占的额度存储扩展接口。
//
// 说明：四层聚合预算要求一次请求同时冻结组织链上的所有预算桶。
// 单桶 Reserve 无法保证「父级额度与子级额度同时扣减」的原子性，
// 因此链路操作必须走独立脚本（reserve_chain / settle_chain / release_chain），
// 且所有桶必须落在同一 hash tag（同一租户命名空间）下。
//
// 实现者约定：RedisStore 实现本接口；测试替身可按需实现，
// 未实现时调用方必须 fail-close（拒绝请求），不得退化为单桶预占。
type ChainStore interface {
	// ReserveChain 在同一命名空间下的多个预算桶上原子预占。
	ReserveChain(ctx context.Context, namespace string, buckets []ChainBucket, idemKey string, cost int64, ttl int64) (ReserveResult, error)
	// SettleChain 原子结算链路上的所有桶。
	SettleChain(ctx context.Context, namespace string, buckets []ChainBucket, idemKey string, actualCost int64, ttl int64) (SettleResult, error)
	// ReleaseChain 异常路径全额释放链路上的所有桶。
	ReleaseChain(ctx context.Context, namespace string, buckets []ChainBucket, idemKey string, ttl int64) error
}

// RedisStore 是基于 Redis Lua 脚本的额度存储实现。
type RedisStore struct {
	client *redisx.Client
	keys   *redisx.KeyBuilder
	// reclaimGrace 是回收任务相对截止时间的额外宽限期（秒）。
	//
	// 说明：预占记录的 TTL 必须大于 deadline + grace，
	// 否则回收任务只能看到孤立的索引成员，额度会永久泄漏。
	reclaimGrace int64
}

// NewRedisStore 创建 Redis 额度存储。
//
// 参数说明：
//   - client: Redis 客户端
//   - keyPrefix: 键前缀，用于与其他系统隔离
//
// 返回说明：
//   - *RedisStore: 存储实例
func NewRedisStore(client *redisx.Client, keyPrefix string) *RedisStore {
	return &RedisStore{
		client:       client,
		keys:         redisx.NewKeyBuilder(keyPrefix),
		reclaimGrace: 300,
	}
}

// Keys 暴露 key 构造器，供控制面查询使用。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - *redisx.KeyBuilder: key 构造器
func (s *RedisStore) Keys() *redisx.KeyBuilder {
	return s.keys
}

// bucketTag 返回桶维度标识的转义形式。
//
// 说明：只用维度组合（主体|模型|类别）转义，不含命名空间前缀。
// 两个原因：
//  1. 索引成员格式是 <桶标识>|<幂等键>，
//     桶标识里若含未转义的竖线，回收脚本按竖线拆分时会拆错位置。
//  2. 命名空间已经在 key 前缀里，不必重复。
//
// 参数说明：
//   - scope: 作用域
//
// 返回说明：
//   - string: 转义后的桶维度标识
func (s *RedisStore) bucketTag(scope Scope) string {
	return redisx.EscapeSegment(scope.BucketID())
}

// Reserve 原子预占额度。
//
// 参数说明：
//   - ctx: 上下文
//   - scope: 作用域（租户/主体/模型/类别）
//   - limit: 预算上限，<= 0 表示不限额
//   - idemKey: 幂等键（consumer + attempt_id）
//   - cost: 预占额度
//   - ttl: 预占有效期（秒）
//
// 返回说明：
//   - ReserveResult: 预占结果
//   - error: 额度不足返回包装 ErrQuotaExceeded 的错误；
//     Redis 故障返回包装 ErrRedisUnavailable 的错误
//
// 异常情况：
//   - cost <= 0：返回包装 ErrInvalidCost 的错误
//   - 额度不足：返回包装 ErrQuotaExceeded 的错误，result.Available 给出剩余额度
//
// 使用示例：
//
//	result, err := store.Reserve(ctx, scope, 10000, "consumer|attempt-1", 500, 300)
//	if errors.Is(err, quota.ErrQuotaExceeded) {
//	    // 拒绝请求
//	}
func (s *RedisStore) Reserve(
	ctx context.Context,
	scope Scope,
	limit int64,
	idemKey string,
	cost int64,
	ttl int64,
) (ReserveResult, error) {
	if cost <= 0 {
		return ReserveResult{}, fmt.Errorf("%w: cost 必须为正数, got=%d", ErrInvalidCost, cost)
	}
	if idemKey == "" {
		return ReserveResult{}, fmt.Errorf("%w: 幂等键不能为空", ErrInvalidCost)
	}
	if ttl <= 0 {
		return ReserveResult{}, fmt.Errorf("%w: ttl 必须为正数, got=%d", ErrInvalidCost, ttl)
	}

	bucketKey := s.keys.BucketKey(scope.Namespace, scope.BucketID())
	tag := s.bucketTag(scope)
	resvKey := s.keys.ReservationKey(scope.Namespace, tag, idemKey)
	expiryKey := s.keys.ExpiryKey(scope.Namespace)

	// IMPORTANT: 传给脚本的幂等键必须是转义后的形式。
	// 记录 key 与索引成员用同一个转义值，
	// 否则回收脚本按成员反查 key 时会拼出不同的 key，
	// 表现为「预占已过期但回收不到，额度永久泄漏」。
	idem := redisx.EscapeSegment(idemKey)

	res, err := reserveScript.Run(ctx, s.client, []string{bucketKey, resvKey, expiryKey},
		cost, limit, idem, ttl, 0, tag)
	if err != nil {
		if redisx.IsUnavailable(err) {
			return ReserveResult{}, fmt.Errorf("%w: %w", ErrRedisUnavailable, err)
		}
		return ReserveResult{}, fmt.Errorf("quota: 预占脚本执行失败: %w", err)
	}

	values, err := toInt64Slice(res)
	if err != nil {
		return ReserveResult{}, err
	}
	if len(values) < 3 {
		return ReserveResult{}, fmt.Errorf("quota: 预占脚本返回值长度异常, got=%d", len(values))
	}

	switch values[0] {
	case ScriptOK:
		return ReserveResult{
			OK:        true,
			Reserved:  cost,
			Available: values[1],
		}, nil
	case ScriptReserveExceeded:
		return ReserveResult{
			OK:         false,
			Available:  values[1],
			RetryAfter: values[2],
		}, fmt.Errorf("%w: 可用 %d, 需要 %d", ErrQuotaExceeded, values[1], cost)
	case ScriptIdempotent:
		return ReserveResult{
			OK:         true,
			Idempotent: true,
			Reserved:   cost,
			Available:  values[1],
		}, nil
	case ScriptInvalid:
		return ReserveResult{}, fmt.Errorf("%w: 预占脚本判定参数非法", ErrInvalidCost)
	default:
		return ReserveResult{}, fmt.Errorf("quota: 预占脚本返回未知码 %d", values[0])
	}
}

// Settle 原子结算，用真实用量替换预占值。
//
// 参数说明：
//   - ctx: 上下文
//   - scope: 作用域
//   - idemKey: 幂等键
//   - actualCost: 真实用量
//   - ttl: 桶与计数器过期秒数
//
// 返回说明：
//   - SettleResult: 结算结果
//   - error: 预占不存在返回 ErrReservationNotFound；
//     状态不允许返回 ErrInvalidState
//
// 异常情况：
//   - actualCost < 0：返回包装 ErrInvalidCost 的错误
//
// 使用示例：
//
//	result, err := store.Settle(ctx, scope, "consumer|attempt-1", 480, 300)
func (s *RedisStore) Settle(
	ctx context.Context,
	scope Scope,
	idemKey string,
	actualCost int64,
	ttl int64,
) (SettleResult, error) {
	if actualCost < 0 {
		return SettleResult{}, fmt.Errorf("%w: actualCost 不能为负, got=%d", ErrInvalidCost, actualCost)
	}
	if idemKey == "" {
		return SettleResult{}, fmt.Errorf("%w: 幂等键不能为空", ErrInvalidCost)
	}

	bucketKey := s.keys.BucketKey(scope.Namespace, scope.BucketID())
	tag := s.bucketTag(scope)
	resvKey := s.keys.ReservationKey(scope.Namespace, tag, idemKey)
	usedCount := s.keys.UsedCounterKey(scope.Namespace, scope.BucketID())
	expiryKey := s.keys.ExpiryKey(scope.Namespace)

	res, err := settleScript.Run(ctx, s.client, []string{bucketKey, resvKey, usedCount, expiryKey},
		actualCost, redisx.EscapeSegment(idemKey), ttl, tag)
	if err != nil {
		if redisx.IsUnavailable(err) {
			return SettleResult{}, fmt.Errorf("%w: %w", ErrRedisUnavailable, err)
		}
		return SettleResult{}, fmt.Errorf("quota: 结算脚本执行失败: %w", err)
	}

	values, err := toInt64Slice(res)
	if err != nil {
		return SettleResult{}, err
	}
	if len(values) < 3 {
		return SettleResult{}, fmt.Errorf("quota: 结算脚本返回值长度异常, got=%d", len(values))
	}

	switch values[0] {
	case ScriptOK:
		return SettleResult{
			OK:     true,
			Refund: values[1],
			Delta:  values[2],
		}, nil
	case ScriptIdempotent:
		return SettleResult{
			OK:         true,
			Idempotent: true,
			Refund:     values[1],
			Delta:      values[2],
		}, nil
	case ScriptRecordNotFound:
		return SettleResult{}, fmt.Errorf("%w: 幂等键=%s", ErrReservationNotFound, idemKey)
	case ScriptSettleBadState:
		return SettleResult{}, fmt.Errorf("%w: 幂等键=%s 已是终态", ErrInvalidState, idemKey)
	case ScriptInvalid:
		return SettleResult{}, fmt.Errorf("%w: 结算脚本判定参数非法", ErrInvalidCost)
	default:
		return SettleResult{}, fmt.Errorf("quota: 结算脚本返回未知码 %d", values[0])
	}
}

// Release 异常路径全额释放预占。
//
// 参数说明：
//   - ctx: 上下文
//   - scope: 作用域
//   - idemKey: 幂等键
//   - ttl: 桶过期秒数
//
// 返回说明：
//   - error: 预占不存在返回 ErrReservationNotFound
//
// 异常情况：
//   - 预占已结算：视为幂等命中，不报错也不重复退还
//
// 使用示例：
//
//	err := store.Release(ctx, scope, "consumer|attempt-1", 300)
func (s *RedisStore) Release(
	ctx context.Context,
	scope Scope,
	idemKey string,
	ttl int64,
) error {
	if idemKey == "" {
		return fmt.Errorf("%w: 幂等键不能为空", ErrInvalidCost)
	}

	bucketKey := s.keys.BucketKey(scope.Namespace, scope.BucketID())
	tag := s.bucketTag(scope)
	resvKey := s.keys.ReservationKey(scope.Namespace, tag, idemKey)
	expiryKey := s.keys.ExpiryKey(scope.Namespace)

	res, err := releaseScript.Run(ctx, s.client, []string{bucketKey, resvKey, expiryKey},
		redisx.EscapeSegment(idemKey), ttl, tag)
	if err != nil {
		if redisx.IsUnavailable(err) {
			return fmt.Errorf("%w: %w", ErrRedisUnavailable, err)
		}
		return fmt.Errorf("quota: 释放脚本执行失败: %w", err)
	}

	values, err := toInt64Slice(res)
	if err != nil {
		return err
	}
	if len(values) < 2 {
		return fmt.Errorf("quota: 释放脚本返回值长度异常, got=%d", len(values))
	}

	switch values[0] {
	case ScriptOK:
		return nil
	case ScriptIdempotent:
		// 已结算或已释放：不重复退还，也不视为错误。
		return nil
	case ScriptRecordNotFound:
		return fmt.Errorf("%w: 幂等键=%s", ErrReservationNotFound, idemKey)
	case ScriptInvalid:
		return fmt.Errorf("%w: 释放脚本判定参数非法", ErrInvalidCost)
	default:
		return fmt.Errorf("quota: 释放脚本返回未知码 %d", values[0])
	}
}

// Reclaim 回收已过期但未结算的预占。
//
// 参数说明：
//   - ctx: 上下文
//   - scope: 作用域
//   - limit: 单次回收的最大条数
//   - ttl: 桶过期秒数
//
// 返回说明：
//   - int64: 回收条数
//   - int64: 归还额度合计
//   - error: 执行失败
//
// 使用示例：
//
//	count, refund, err := store.Reclaim(ctx, scope, 100, 300)
func (s *RedisStore) Reclaim(
	ctx context.Context,
	scope Scope,
	limit int64,
	ttl int64,
) (int64, int64, error) {
	bucketKey := s.keys.BucketKey(scope.Namespace, scope.BucketID())
	expiryKey := s.keys.ExpiryKey(scope.Namespace)
	tag := s.bucketTag(scope)
	resvPrefix := s.keys.ReservationPrefix(scope.Namespace, tag)

	res, err := reclaimScript.Run(ctx, s.client, []string{bucketKey, expiryKey},
		0, limit, resvPrefix, ttl, tag)
	if err != nil {
		if redisx.IsUnavailable(err) {
			return 0, 0, fmt.Errorf("%w: %w", ErrRedisUnavailable, err)
		}
		return 0, 0, fmt.Errorf("quota: 回收脚本执行失败: %w", err)
	}

	values, err := toInt64Slice(res)
	if err != nil {
		return 0, 0, err
	}
	if len(values) < 3 {
		return 0, 0, fmt.Errorf("quota: 回收脚本返回值长度异常, got=%d", len(values))
	}
	return values[1], values[2], nil
}

// ReclaimNamespace 回收指定命名空间下全部桶的过期预占。
//
// 参数说明：
//   - ctx: 上下文
//   - namespace: 命名空间，通常是租户 ID
//   - limit: 单次回收的最大条数
//   - ttl: 桶过期秒数
//
// 返回说明：
//   - int64: 回收条数
//   - int64: 归还额度合计
//   - error: 执行失败
//
// 使用示例：
//
//	count, refund, err := store.ReclaimNamespace(ctx, "tenant-a", 200, 300)
func (s *RedisStore) ReclaimNamespace(
	ctx context.Context,
	namespace string,
	limit int64,
	ttl int64,
) (int64, int64, error) {
	expiryKey := s.keys.ExpiryKey(namespace)
	bucketPrefix := s.keys.BucketPrefix(namespace)
	resvRoot := s.keys.ReservationRoot(namespace)

	res, err := reclaimNamespaceScript.Run(ctx, s.client, []string{expiryKey, bucketPrefix},
		0, limit, resvRoot, ttl)
	if err != nil {
		if redisx.IsUnavailable(err) {
			return 0, 0, fmt.Errorf("%w: %w", ErrRedisUnavailable, err)
		}
		return 0, 0, fmt.Errorf("quota: 命名空间回收脚本执行失败: %w", err)
	}

	values, err := toInt64Slice(res)
	if err != nil {
		return 0, 0, err
	}
	if len(values) < 3 {
		return 0, 0, fmt.Errorf("quota: 命名空间回收脚本返回值长度异常, got=%d", len(values))
	}
	return values[1], values[2], nil
}

// ReserveChain 在同一命名空间下的多个预算桶上原子预占。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - namespace: [string] 租户命名空间（hash tag），链上所有桶必须同属它
//   - buckets: [[]ChainBucket] 预算桶列表（含各自上限）
//   - idemKey: [string] 幂等键（consumer + attempt_id）
//   - cost: [int64] 预占额度
//   - ttl: [int64] 预占有效期（秒）
//
// 返回说明：
//   - [ReserveResult] 预占结果（Available 为链上最紧的剩余额度）
//   - [error] 任一桶额度不足返回包装 ErrQuotaExceeded 的错误；
//     Redis 故障返回包装 ErrRedisUnavailable 的错误
//
// 异常情况：
//   - cost <= 0 / 幂等键为空 / ttl 非法 / 桶列表为空：返回 ErrInvalidCost
//
// 说明：
//
//	IMPORTANT: 所有桶必须落在同一命名空间（hash tag）下，
//	否则 Lua 脚本涉及跨 slot key，Redis Cluster 直接报 CROSSSLOT。
//	控制面下发时已保证链上桶同属一个租户。
func (s *RedisStore) ReserveChain(
	ctx context.Context,
	namespace string,
	buckets []ChainBucket,
	idemKey string,
	cost int64,
	ttl int64,
) (ReserveResult, error) {
	if cost <= 0 {
		return ReserveResult{}, fmt.Errorf("%w: cost 必须为正数, got=%d", ErrInvalidCost, cost)
	}
	if idemKey == "" {
		return ReserveResult{}, fmt.Errorf("%w: 幂等键不能为空", ErrInvalidCost)
	}
	if ttl <= 0 {
		return ReserveResult{}, fmt.Errorf("%w: ttl 必须为正数, got=%d", ErrInvalidCost, ttl)
	}
	if len(buckets) == 0 {
		return ReserveResult{}, fmt.Errorf("%w: 链路桶列表为空", ErrInvalidCost)
	}
	for _, b := range buckets {
		if b.BucketID == "" {
			return ReserveResult{}, fmt.Errorf("%w: 链路桶维度为空", ErrInvalidCost)
		}
	}

	// KEYS 布局：[expiry, bucket_1..N, resv_1..N]；ARGV 布局见 reserve_chain.lua。
	keys := make([]string, 0, 1+2*len(buckets))
	keys = append(keys, s.keys.ExpiryKey(namespace))
	for _, b := range buckets {
		keys = append(keys, s.keys.BucketKey(namespace, b.BucketID))
	}
	for _, b := range buckets {
		keys = append(keys, s.keys.ReservationKey(
			namespace, redisx.EscapeSegment(b.BucketID), idemKey))
	}

	args := make([]any, 0, 4+2*len(buckets))
	args = append(args, cost, redisx.EscapeSegment(idemKey), ttl, len(buckets))
	for _, b := range buckets {
		args = append(args, b.Limit)
	}
	for _, b := range buckets {
		args = append(args, redisx.EscapeSegment(b.BucketID))
	}

	res, err := reserveChainScript.Run(ctx, s.client, keys, args...)
	if err != nil {
		if redisx.IsUnavailable(err) {
			return ReserveResult{}, fmt.Errorf("%w: %w", ErrRedisUnavailable, err)
		}
		return ReserveResult{}, fmt.Errorf("quota: 链路预占脚本执行失败: %w", err)
	}

	values, err := toInt64Slice(res)
	if err != nil {
		return ReserveResult{}, err
	}
	if len(values) < 3 {
		return ReserveResult{}, fmt.Errorf("quota: 链路预占脚本返回值长度异常, got=%d", len(values))
	}

	switch values[0] {
	case ScriptOK:
		return ReserveResult{OK: true, Reserved: cost, Available: values[1]}, nil
	case ScriptReserveExceeded:
		return ReserveResult{
			OK:         false,
			Available:  values[1],
			RetryAfter: values[2],
		}, fmt.Errorf("%w: 链上最紧桶可用 %d, 需要 %d", ErrQuotaExceeded, values[1], cost)
	case ScriptIdempotent:
		return ReserveResult{
			OK:         true,
			Idempotent: true,
			Reserved:   cost,
			Available:  values[1],
		}, nil
	case ScriptInvalid, ScriptChainEmpty:
		return ReserveResult{}, fmt.Errorf("%w: 链路预占脚本判定参数非法", ErrInvalidCost)
	default:
		return ReserveResult{}, fmt.Errorf("quota: 链路预占脚本返回未知码 %d", values[0])
	}
}

// SettleChain 原子结算链路上的所有桶。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - namespace: [string] 租户命名空间
//   - buckets: [[]ChainBucket] 预占时的桶列表（Limit 字段不参与结算）
//   - idemKey: [string] 幂等键
//   - actualCost: [int64] 真实用量
//   - ttl: [int64] 桶与计数器过期秒数
//
// 返回说明：
//   - [SettleResult] 结算结果
//   - [error] 任一桶记录不存在返回 ErrReservationNotFound；
//     状态不允许返回 ErrInvalidState
//
// 说明：
//
//	桶列表必须与预占时完全一致（顺序与维度），
//	否则会结算到别的桶的预占记录上。
func (s *RedisStore) SettleChain(
	ctx context.Context,
	namespace string,
	buckets []ChainBucket,
	idemKey string,
	actualCost int64,
	ttl int64,
) (SettleResult, error) {
	if actualCost < 0 {
		return SettleResult{}, fmt.Errorf("%w: actualCost 不能为负, got=%d", ErrInvalidCost, actualCost)
	}
	if idemKey == "" {
		return SettleResult{}, fmt.Errorf("%w: 幂等键不能为空", ErrInvalidCost)
	}
	if len(buckets) == 0 {
		return SettleResult{}, fmt.Errorf("%w: 链路桶列表为空", ErrInvalidCost)
	}

	// KEYS 布局：[expiry, bucket_1..N, resv_1..N, usedCount_1..N]。
	keys := make([]string, 0, 1+3*len(buckets))
	keys = append(keys, s.keys.ExpiryKey(namespace))
	for _, b := range buckets {
		keys = append(keys, s.keys.BucketKey(namespace, b.BucketID))
	}
	for _, b := range buckets {
		keys = append(keys, s.keys.ReservationKey(
			namespace, redisx.EscapeSegment(b.BucketID), idemKey))
	}
	for _, b := range buckets {
		keys = append(keys, s.keys.UsedCounterKey(namespace, b.BucketID))
	}

	args := make([]any, 0, 4+len(buckets))
	args = append(args, actualCost, redisx.EscapeSegment(idemKey), ttl, len(buckets))
	for _, b := range buckets {
		args = append(args, redisx.EscapeSegment(b.BucketID))
	}

	res, err := settleChainScript.Run(ctx, s.client, keys, args...)
	if err != nil {
		if redisx.IsUnavailable(err) {
			return SettleResult{}, fmt.Errorf("%w: %w", ErrRedisUnavailable, err)
		}
		return SettleResult{}, fmt.Errorf("quota: 链路结算脚本执行失败: %w", err)
	}

	values, err := toInt64Slice(res)
	if err != nil {
		return SettleResult{}, err
	}
	if len(values) < 3 {
		return SettleResult{}, fmt.Errorf("quota: 链路结算脚本返回值长度异常, got=%d", len(values))
	}

	switch values[0] {
	case ScriptOK, ScriptIdempotent:
		return SettleResult{
			OK:         values[0] == ScriptOK,
			Idempotent: values[0] == ScriptIdempotent,
			Refund:     values[1],
			Delta:      values[2],
		}, nil
	case ScriptRecordNotFound:
		return SettleResult{}, fmt.Errorf("%w: 幂等键=%s", ErrReservationNotFound, idemKey)
	case ScriptSettleBadState:
		// 4 号码在 settle 链路里兼表「链上存在终态记录」；
		// 空桶列表已在 Go 侧入参校验拦截，不会到达脚本。
		return SettleResult{}, fmt.Errorf("%w: 幂等键=%s 链上存在终态记录", ErrInvalidState, idemKey)
	case ScriptInvalid:
		return SettleResult{}, fmt.Errorf("%w: 链路结算脚本判定参数非法", ErrInvalidCost)
	default:
		return SettleResult{}, fmt.Errorf("quota: 链路结算脚本返回未知码 %d", values[0])
	}
}

// ReleaseChain 异常路径全额释放链路上的所有桶。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - namespace: [string] 租户命名空间
//   - buckets: [[]ChainBucket] 预占时的桶列表（Limit 字段不参与释放）
//   - idemKey: [string] 幂等键
//   - ttl: [int64] 桶过期秒数
//
// 返回说明：
//   - [error] 任一桶记录不存在返回 ErrReservationNotFound；
//     已结算或已释放视为幂等命中，返回 nil
func (s *RedisStore) ReleaseChain(
	ctx context.Context,
	namespace string,
	buckets []ChainBucket,
	idemKey string,
	ttl int64,
) error {
	if idemKey == "" {
		return fmt.Errorf("%w: 幂等键不能为空", ErrInvalidCost)
	}
	if len(buckets) == 0 {
		return fmt.Errorf("%w: 链路桶列表为空", ErrInvalidCost)
	}

	// KEYS 布局：[expiry, bucket_1..N, resv_1..N]。
	keys := make([]string, 0, 1+2*len(buckets))
	keys = append(keys, s.keys.ExpiryKey(namespace))
	for _, b := range buckets {
		keys = append(keys, s.keys.BucketKey(namespace, b.BucketID))
	}
	for _, b := range buckets {
		keys = append(keys, s.keys.ReservationKey(
			namespace, redisx.EscapeSegment(b.BucketID), idemKey))
	}

	args := make([]any, 0, 3+len(buckets))
	args = append(args, redisx.EscapeSegment(idemKey), ttl, len(buckets))
	for _, b := range buckets {
		args = append(args, redisx.EscapeSegment(b.BucketID))
	}

	res, err := releaseChainScript.Run(ctx, s.client, keys, args...)
	if err != nil {
		if redisx.IsUnavailable(err) {
			return fmt.Errorf("%w: %w", ErrRedisUnavailable, err)
		}
		return fmt.Errorf("quota: 链路释放脚本执行失败: %w", err)
	}

	values, err := toInt64Slice(res)
	if err != nil {
		return err
	}
	if len(values) < 2 {
		return fmt.Errorf("quota: 链路释放脚本返回值长度异常, got=%d", len(values))
	}

	switch values[0] {
	case ScriptOK, ScriptIdempotent:
		return nil
	case ScriptRecordNotFound:
		return fmt.Errorf("%w: 幂等键=%s", ErrReservationNotFound, idemKey)
	case ScriptInvalid, ScriptChainEmpty:
		return fmt.Errorf("%w: 链路释放脚本判定参数非法", ErrInvalidCost)
	default:
		return fmt.Errorf("quota: 链路释放脚本返回未知码 %d", values[0])
	}
}

// Used 查询累计已用量。
//
// 说明：这是单调递增的计数器，答「总共花了多少」。
//
// 参数说明：
//   - ctx: 上下文
//   - scope: 作用域
//
// 返回说明：
//   - int64: 累计已用量，桶不存在时为 0
//   - error: 执行失败
func (s *RedisStore) Used(ctx context.Context, scope Scope) (int64, error) {
	key := s.keys.UsedCounterKey(scope.Namespace, scope.BucketID())
	val, err := s.client.Get(ctx, key).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			// 桶惰性创建，不存在意味着还没用过，不是故障。
			return 0, nil
		}
		if redisx.IsUnavailable(err) {
			return 0, fmt.Errorf("%w: %w", ErrRedisUnavailable, err)
		}
		return 0, fmt.Errorf("quota: 查询累计用量失败: %w", err)
	}
	return strconv.ParseInt(val, 10, 64)
}

// BucketUsed 查询桶内当前净占用额度。
//
// 说明：这是「还剩多少」的口径，与 Used 不是一个概念。
//
// 参数说明：
//   - ctx: 上下文
//   - scope: 作用域
//
// 返回说明：
//   - int64: 净占用额度，桶不存在时为 0
//   - error: 执行失败
func (s *RedisStore) BucketUsed(ctx context.Context, scope Scope) (int64, error) {
	key := s.keys.BucketKey(scope.Namespace, scope.BucketID())
	val, err := s.client.HGet(ctx, key, "used").Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return 0, nil
		}
		if redisx.IsUnavailable(err) {
			return 0, fmt.Errorf("%w: %w", ErrRedisUnavailable, err)
		}
		return 0, fmt.Errorf("quota: 查询桶占用失败: %w", err)
	}
	return strconv.ParseInt(val, 10, 64)
}

// Ping 检查 Redis 是否可用。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [error] Redis 不可用时返回错误
//
// 说明：
//
//	用 PING 而不是读某个 key——读 key 可能命中已存在的正常数据，
//	在「数据还在但连接断了」的边界情况下会误报健康。
func (s *RedisStore) Ping(ctx context.Context) error {
	if err := s.client.Ping(ctx).Err(); err != nil {
		if redisx.IsUnavailable(err) {
			return fmt.Errorf("%w: %w", ErrRedisUnavailable, err)
		}
		return fmt.Errorf("quota: 健康检查失败: %w", err)
	}
	return nil
}

// toInt64Slice 把 Lua 返回值转为整数切片。
//
// 说明：解析失败直接报错而非静默取 0。
// 静默取 0 会让额度判断出现难以发现的错误——
// 比如把「额度不足」误读成「还有额度」。
//
// 参数说明：
//   - res: Lua 返回值
//
// 返回说明：
//   - []int64: 整数切片
//   - error: 类型无法解析
func toInt64Slice(res interface{}) ([]int64, error) {
	switch v := res.(type) {
	case []interface{}:
		out := make([]int64, 0, len(v))
		for _, item := range v {
			n, err := toInt64(item)
			if err != nil {
				return nil, err
			}
			out = append(out, n)
		}
		return out, nil
	case int64:
		return []int64{v}, nil
	case nil:
		return nil, fmt.Errorf("quota: 脚本返回空值")
	default:
		return nil, fmt.Errorf("quota: 脚本返回值类型不支持: %T", res)
	}
}

// toInt64 把单个 Lua 返回值转为 int64。
//
// 参数说明：
//   - v: 单个返回值
//
// 返回说明：
//   - int64: 整数值
//   - error: 类型无法解析
func toInt64(v interface{}) (int64, error) {
	switch n := v.(type) {
	case int64:
		return n, nil
	case int:
		return int64(n), nil
	case float64:
		return int64(n), nil
	case bool:
		if n {
			return 1, nil
		}
		return 0, nil
	case []byte:
		return strconv.ParseInt(string(n), 10, 64)
	case string:
		return strconv.ParseInt(n, 10, 64)
	default:
		return 0, fmt.Errorf("quota: 无法把 %T 转为 int64", v)
	}
}
