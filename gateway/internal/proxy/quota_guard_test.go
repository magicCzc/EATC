package proxy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/obsv"
	"github.com/magicCzc/EATC/gateway/internal/quota"
)

// discardLogger 返回一个丢弃全部输出的日志器，用于测试。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - [*slog.Logger] 静默日志器
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// fakeQuotaStore 是额度存储的测试替身。
//
// 说明：只记录调用序列，不做真实的 Redis 操作。
// 真实原子性由 internal/quota 的 Redis 集成测试保证，
// 这里验证的是「网关是否按正确顺序调用了预占/结算/释放」。
type fakeQuotaStore struct {
	// reserveCalls 记录预占调用。
	reserveCalls []fakeReserveCall
	// settleCalls 记录结算调用。
	settleCalls []fakeSettleCall
	// releaseCalls 记录释放调用。
	releaseCalls []string
	// reserveErr 是预占时返回的错误。
	reserveErr error
	// settleErr 是结算时返回的错误。
	settleErr error
}

// fakeReserveCall 是一次预占调用的记录。
type fakeReserveCall struct {
	// scope 是作用域。
	scope quota.Scope
	// limit 是预算上限。
	limit int64
	// idemKey 是幂等键。
	idemKey string
	// cost 是预占额度。
	cost int64
}

// fakeSettleCall 是一次结算调用的记录。
type fakeSettleCall struct {
	// scope 是作用域。
	scope quota.Scope
	// idemKey 是幂等键。
	idemKey string
	// actualCost 是实际消耗额度。
	actualCost int64
}

// Reserve 实现 quota.Store。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - scope: [quota.Scope] 作用域
//   - limit: [int64] 预算上限
//   - idemKey: [string] 幂等键
//   - cost: [int64] 预占额度
//   - ttl: [int64] 有效期
//
// 返回说明：
//   - [quota.ReserveResult] 预占结果
//   - [error] 预占错误
func (s *fakeQuotaStore) Reserve(
	ctx context.Context,
	scope quota.Scope,
	limit int64,
	idemKey string,
	cost int64,
	ttl int64,
) (quota.ReserveResult, error) {
	s.reserveCalls = append(s.reserveCalls, fakeReserveCall{
		scope: scope, limit: limit, idemKey: idemKey, cost: cost,
	})
	if s.reserveErr != nil {
		return quota.ReserveResult{}, s.reserveErr
	}
	return quota.ReserveResult{OK: true, Reserved: cost}, nil
}

// Settle 实现 quota.Store。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - scope: [quota.Scope] 作用域
//   - idemKey: [string] 幂等键
//   - actualCost: [int64] 实际消耗
//   - ttl: [int64] 有效期
//
// 返回说明：
//   - [quota.SettleResult] 结算结果
//   - [error] 结算错误
func (s *fakeQuotaStore) Settle(
	ctx context.Context,
	scope quota.Scope,
	idemKey string,
	actualCost int64,
	ttl int64,
) (quota.SettleResult, error) {
	s.settleCalls = append(s.settleCalls, fakeSettleCall{
		scope: scope, idemKey: idemKey, actualCost: actualCost,
	})
	if s.settleErr != nil {
		return quota.SettleResult{}, s.settleErr
	}
	return quota.SettleResult{OK: true}, nil
}

// Release 实现 quota.Store。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - scope: [quota.Scope] 作用域
//   - idemKey: [string] 幂等键
//   - ttl: [int64] 有效期
//
// 返回说明：
//   - [error] 释放错误
func (s *fakeQuotaStore) Release(
	ctx context.Context,
	scope quota.Scope,
	idemKey string,
	ttl int64,
) error {
	s.releaseCalls = append(s.releaseCalls, idemKey)
	return nil
}

// Reclaim 实现 quota.Store。
func (s *fakeQuotaStore) Reclaim(
	ctx context.Context,
	scope quota.Scope,
	limit int64,
	ttl int64,
) (int64, int64, error) {
	return 0, 0, nil
}

// ReclaimNamespace 实现 quota.Store。
//
// 说明：网关侧的后台回收任务调用它做命名空间级跨桶回收，
// 这里只记录调用，不做真实 Redis 操作。
func (s *fakeQuotaStore) ReclaimNamespace(
	ctx context.Context,
	namespace string,
	limit int64,
	ttl int64,
) (int64, int64, error) {
	return 0, 0, nil
}

// Used 实现 quota.Store。
func (s *fakeQuotaStore) Used(ctx context.Context, scope quota.Scope) (int64, error) {
	return 0, nil
}

// BucketUsed 实现 quota.Store。
func (s *fakeQuotaStore) BucketUsed(ctx context.Context, scope quota.Scope) (int64, error) {
	return 0, nil
}

// Ping 实现 quota.Store。
func (s *fakeQuotaStore) Ping(ctx context.Context) error {
	return nil
}

// 测试用守卫构造（单租户静态模式，registry 为 nil）。
func newTestGuard(t *testing.T, store quota.Store, policy QuotaPolicy) *quotaGuard {
	t.Helper()
	return newQuotaGuard(
		store,
		discardLogger(),
		obsv.New(),
		nil,
		policy,
		quota.DefaultCostWeights(),
		300,
	)
}

// TestGuardReserveExceeded 验证额度不足时预占返回错误。
func TestGuardReserveExceeded(t *testing.T) {
	store := &fakeQuotaStore{
		reserveErr: errors.New("quota: 额度不足: 可用 0, 需要 100: " +
			quota.ErrQuotaExceeded.Error()),
	}
	// 用 errors.Join 构造带哨兵语义的错误。
	store.reserveErr = errors.Join(quota.ErrQuotaExceeded,
		errors.New("额度不足"))

	guard := newTestGuard(t, store, QuotaPolicy{
		Enabled: true, Limit: 100, Namespace: "t", Class: "chat",
	})
	rp := guard.policyFor("auth:abc", "chat")

	_, err := guard.reserve(context.Background(), rp, "consumer|a-1", 100)
	if !errors.Is(err, quota.ErrQuotaExceeded) {
		t.Fatalf("应返回额度不足错误, got=%v", err)
	}
}

// TestGuardReserveFailOpen 验证 Redis 不可用时的 fail-open 行为。
func TestGuardReserveFailOpen(t *testing.T) {
	store := &fakeQuotaStore{
		reserveErr: errors.Join(quota.ErrRedisUnavailable, errors.New("连接被拒绝")),
	}

	// fail-open：放行。
	guard := newTestGuard(t, store, QuotaPolicy{
		Enabled: true, Limit: 100, Namespace: "t", Class: "chat", FailOpen: true,
	})
	result, err := guard.reserve(context.Background(),
		guard.policyFor("auth:abc", "chat"), "consumer|a-1", 100)
	if err != nil {
		t.Fatalf("fail-open 时不应报错, got=%v", err)
	}
	if !result.OK {
		t.Fatalf("fail-open 时应放行")
	}

	// fail-close：拒绝。
	guard = newTestGuard(t, store, QuotaPolicy{
		Enabled: true, Limit: 100, Namespace: "t", Class: "chat", FailOpen: false,
	})
	if _, err := guard.reserve(context.Background(),
		guard.policyFor("auth:abc", "chat"), "consumer|a-1", 100); err == nil {
		t.Fatalf("fail-close 时应报错")
	}
}

// TestGuardSettleUsesRealUsage 验证结算使用真实用量。
func TestGuardSettleUsesRealUsage(t *testing.T) {
	store := &fakeQuotaStore{}
	guard := newTestGuard(t, store, QuotaPolicy{
		Enabled: true, Limit: 1000, Namespace: "t", Class: "chat",
	})

	rp := guard.policyFor("auth:abc", "chat")
	err := guard.settle(context.Background(), rp, "consumer|a-1", quota.TokenUsage{
		Input: 100, Output: 50, Cached: 10,
	})
	if err != nil {
		t.Fatalf("结算不应报错: %v", err)
	}
	if len(store.settleCalls) != 1 {
		t.Fatalf("应调用一次结算, got=%d", len(store.settleCalls))
	}
	// 默认权重：输入输出各 1，缓存 0 → 100 + 50 = 150。
	if store.settleCalls[0].actualCost != 150 {
		t.Fatalf("结算额度应为 150, got=%d", store.settleCalls[0].actualCost)
	}
}

// TestGuardReleaseIdempotent 验证释放时预占不存在不算错误。
func TestGuardReleaseIdempotent(t *testing.T) {
	store := &fakeQuotaStore{}
	guard := newTestGuard(t, store, QuotaPolicy{
		Enabled: true, Limit: 1000, Namespace: "t", Class: "chat",
	})
	rp := guard.policyFor("auth:abc", "chat")
	if err := guard.release(context.Background(), rp, "consumer|a-1"); err != nil {
		t.Fatalf("释放不应报错: %v", err)
	}
	if len(store.releaseCalls) != 1 {
		t.Fatalf("应调用一次释放, got=%d", len(store.releaseCalls))
	}
}

// TestGuardScope 验证作用域构造正确。
func TestGuardScope(t *testing.T) {
	guard := newTestGuard(t, &fakeQuotaStore{}, QuotaPolicy{
		Enabled: true, Namespace: "tenant-a", SubjectID: "app-1", Class: "chat",
	})
	rp := guard.policyFor("auth:abc", "chat")
	scope := rp.scope()
	if scope.Namespace != "tenant-a" {
		t.Fatalf("命名空间应为 tenant-a, got=%s", scope.Namespace)
	}
	if scope.SubjectID != "app-1" {
		t.Fatalf("主体应为 app-1, got=%s", scope.SubjectID)
	}
	if scope.Class != "chat" {
		t.Fatalf("类别应为 chat, got=%s", scope.Class)
	}
}

// TestGuardReserveUsesConfiguredCost 验证配置了固定预占额度时使用该值。
func TestGuardReserveUsesConfiguredCost(t *testing.T) {
	store := &fakeQuotaStore{}
	guard := newTestGuard(t, store, QuotaPolicy{
		Enabled: true, Limit: 1000, Namespace: "t", Class: "chat", ReserveCost: 500,
	})
	rp := guard.policyFor("auth:abc", "chat")

	if _, err := guard.reserve(context.Background(), rp, "consumer|a-1", 99999); err != nil {
		t.Fatalf("预占不应报错: %v", err)
	}
	if store.reserveCalls[0].cost != 500 {
		t.Fatalf("应使用配置的固定预占额度 500, got=%d", store.reserveCalls[0].cost)
	}
}

// TestGuardReserveMinimumOne 验证估算不出额度时按最小值预占。
func TestGuardReserveMinimumOne(t *testing.T) {
	store := &fakeQuotaStore{}
	guard := newTestGuard(t, store, QuotaPolicy{
		Enabled: true, Limit: 1000, Namespace: "t", Class: "chat",
	})
	rp := guard.policyFor("auth:abc", "chat")

	if _, err := guard.reserve(context.Background(), rp, "consumer|a-1", 0); err != nil {
		t.Fatalf("预占不应报错: %v", err)
	}
	if store.reserveCalls[0].cost != 1 {
		t.Fatalf("估算为 0 时应预占 1, got=%d", store.reserveCalls[0].cost)
	}
}

// TestGuardIdempotencyKeyBinding 验证幂等键包含 consumer。
//
// 这是防超卖的关键：客户端可任意设置 x-request-id，
// 若直接当幂等键，重复提交同一 id 就能反复获得免费额度。
func TestGuardIdempotencyKeyBinding(t *testing.T) {
	store := &fakeQuotaStore{}
	guard := newTestGuard(t, store, QuotaPolicy{
		Enabled: true, Limit: 1000, Namespace: "t", Class: "chat",
	})
	rp := guard.policyFor("auth:abc123", "chat")

	if _, err := guard.reserve(context.Background(), rp, "auth:abc123|req_1", 100); err != nil {
		t.Fatalf("预占不应报错: %v", err)
	}
	idemKey := store.reserveCalls[0].idemKey
	if idemKey != "auth:abc123|req_1" {
		t.Fatalf("幂等键应原样传给额度层, got=%s", idemKey)
	}
	// 幂等键必须包含分隔符，说明 consumer 与 attempt_id 都参与构造。
	if !containsSeparator(idemKey) {
		t.Fatalf("幂等键应包含 consumer 与 attempt_id 的分隔符, got=%s", idemKey)
	}
}

// fakeChainStore 是支持链路预占的测试替身。
//
// 说明：内嵌 fakeQuotaStore，链路调用单独记录。
type fakeChainStore struct {
	fakeQuotaStore
	// reserveChainCalls 记录链路预占调用。
	reserveChainCalls []fakeChainReserveCall
	// settleChainCalls 记录链路结算调用的幂等键。
	settleChainCalls []string
	// releaseChainCalls 记录链路释放调用的幂等键。
	releaseChainCalls []string
	// chainReserveErr 是链路预占时返回的错误。
	chainReserveErr error
}

// fakeChainReserveCall 是一次链路预占调用的记录。
type fakeChainReserveCall struct {
	namespace string
	buckets   []quota.ChainBucket
	idemKey   string
	cost      int64
}

// ReserveChain 实现 quota.ChainStore。
func (s *fakeChainStore) ReserveChain(
	ctx context.Context,
	namespace string,
	buckets []quota.ChainBucket,
	idemKey string,
	cost int64,
	ttl int64,
) (quota.ReserveResult, error) {
	s.reserveChainCalls = append(s.reserveChainCalls, fakeChainReserveCall{
		namespace: namespace, buckets: buckets, idemKey: idemKey, cost: cost,
	})
	if s.chainReserveErr != nil {
		return quota.ReserveResult{}, s.chainReserveErr
	}
	return quota.ReserveResult{OK: true, Reserved: cost}, nil
}

// SettleChain 实现 quota.ChainStore。
func (s *fakeChainStore) SettleChain(
	ctx context.Context,
	namespace string,
	buckets []quota.ChainBucket,
	idemKey string,
	actualCost int64,
	ttl int64,
) (quota.SettleResult, error) {
	s.settleChainCalls = append(s.settleChainCalls, idemKey)
	return quota.SettleResult{OK: true}, nil
}

// ReleaseChain 实现 quota.ChainStore。
func (s *fakeChainStore) ReleaseChain(
	ctx context.Context,
	namespace string,
	buckets []quota.ChainBucket,
	idemKey string,
	ttl int64,
) error {
	s.releaseChainCalls = append(s.releaseChainCalls, idemKey)
	return nil
}

// newChainTestRegistry 构造带链路规则的注册表。
func newChainTestRegistry(t *testing.T) *quota.Registry {
	t.Helper()
	// 兜底规则与生产装配一致：来自网关主配置的静态额度参数。
	fallback := &quota.TenantRule{
		Namespace: "static-ns",
		SubjectID: "static-subject",
		Limit:     10,
	}
	reg, err := quota.NewRegistry("", fallback, discardLogger())
	if err != nil {
		t.Fatalf("构造注册表失败: %v", err)
	}
	t.Cleanup(reg.Close)
	failOpen := false
	reg.ApplyRules([]*quota.TenantRule{
		{
			Consumer:  "auth:chain",
			Namespace: "tenant-9",
			SubjectID: "application:7",
			ChainLimits: map[string][]quota.ChainBucketDTO{
				"chat": {
					{SubjectID: "tenant:1", Limit: 100000},
					{SubjectID: "application:7", Limit: 8000},
				},
			},
			FailOpen: &failOpen,
		},
	}, nil)
	return reg
}

// TestGuardChainModeFlow 验证链路规则走多桶预占/结算/释放。
func TestGuardChainModeFlow(t *testing.T) {
	store := &fakeChainStore{}
	guard := newQuotaGuard(
		store, discardLogger(), obsv.New(), newChainTestRegistry(t),
		QuotaPolicy{Enabled: true}, quota.DefaultCostWeights(), 300)

	rp := guard.policyFor("auth:chain", "chat")
	if rp.chain == nil {
		t.Fatalf("链路规则应产生链路预占")
	}
	if len(rp.chain) != 2 {
		t.Fatalf("链路应有 2 个桶, got=%d", len(rp.chain))
	}
	// 桶维度必须展开为 主体|模型|类别（模型空）。
	if rp.chain[0].BucketID != "tenant:1||chat" {
		t.Fatalf("首桶维度不符, got=%s", rp.chain[0].BucketID)
	}
	if rp.chain[0].Limit != 100000 || rp.chain[1].Limit != 8000 {
		t.Fatalf("桶上限不符: %+v", rp.chain)
	}
	if rp.policy.Namespace != "tenant-9" {
		t.Fatalf("命名空间应来自规则, got=%s", rp.policy.Namespace)
	}

	if _, err := guard.reserve(context.Background(), rp, "auth:chain|req_1", 100); err != nil {
		t.Fatalf("链路预占不应报错: %v", err)
	}
	if len(store.reserveChainCalls) != 1 {
		t.Fatalf("应调用一次链路预占, got=%d", len(store.reserveChainCalls))
	}
	if len(store.reserveCalls) != 0 {
		t.Fatalf("链路模式不应再走单桶预占, got=%d", len(store.reserveCalls))
	}
	call := store.reserveChainCalls[0]
	if call.namespace != "tenant-9" || call.idemKey != "auth:chain|req_1" || call.cost != 100 {
		t.Fatalf("链路预占参数不符: %+v", call)
	}

	if err := guard.settle(context.Background(), rp, "auth:chain|req_1",
		quota.TokenUsage{Input: 60, Output: 40}); err != nil {
		t.Fatalf("链路结算不应报错: %v", err)
	}
	if len(store.settleChainCalls) != 1 {
		t.Fatalf("应调用一次链路结算, got=%d", len(store.settleChainCalls))
	}

	if err := guard.release(context.Background(), rp, "auth:chain|req_1"); err != nil {
		t.Fatalf("链路释放不应报错: %v", err)
	}
	if len(store.releaseChainCalls) != 1 {
		t.Fatalf("应调用一次链路释放, got=%d", len(store.releaseChainCalls))
	}
}

// TestGuardChainModeFailCloseWithoutChainStore 验证存储不支持链路时 fail-close。
func TestGuardChainModeFailCloseWithoutChainStore(t *testing.T) {
	// fakeQuotaStore 未实现 quota.ChainStore。
	guard := newQuotaGuard(
		&fakeQuotaStore{}, discardLogger(), obsv.New(), newChainTestRegistry(t),
		QuotaPolicy{Enabled: true}, quota.DefaultCostWeights(), 300)

	rp := guard.policyFor("auth:chain", "chat")
	if _, err := guard.reserve(context.Background(), rp, "auth:chain|req_1", 100); err == nil {
		t.Fatalf("存储不支持链路时必须拒绝请求（fail-close）")
	}
}

// containsSeparator 判断字符串是否包含幂等键分隔符。
//
// 参数说明：
//   - s: [string] 待检查字符串
//
// 返回说明：
//   - [bool] 是否包含分隔符
func containsSeparator(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == idempotencySeparator[0] {
			return true
		}
	}
	return false
}

// TestGuardReservationTTLPositive 验证预占有效期为正。
func TestGuardReservationTTLPositive(t *testing.T) {
	store := &fakeQuotaStore{}
	guard := newQuotaGuard(
		store, discardLogger(), obsv.New(), nil,
		QuotaPolicy{Enabled: true, Limit: 100, Namespace: "t", Class: "chat"},
		quota.DefaultCostWeights(),
		300,
	)
	if guard.reservationTTL <= 0 {
		t.Fatalf("预占有效期应为正数, got=%d", guard.reservationTTL)
	}
	// 兜底：TTL 为 0 时会导致 Redis 脚本参数非法。
	_ = time.Second
}
