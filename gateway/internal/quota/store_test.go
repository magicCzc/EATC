package quota

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/redisx"
)

// 测试用 Redis 地址。可通过 EATC_TEST_REDIS 环境变量覆盖。
const defaultTestRedisAddr = "127.0.0.1:6379"

// newTestStore 创建一个连到测试 Redis 的 Store。
//
// 参数说明：
//   - t: 测试上下文
//   - prefix: 键前缀（每个用例独立，避免相互干扰）
//
// 返回说明：
//   - *RedisStore: Store 实例
//
// 异常情况：
//   - Redis 不可达：测试直接 Fail（额度层必须真实可测，
//     用 mock 替身测不出 Lua 原子性的问题）
func newTestStore(t *testing.T, prefix string) *RedisStore {
	t.Helper()

	addr := os.Getenv("EATC_TEST_REDIS")
	if addr == "" {
		addr = defaultTestRedisAddr
	}

	client, err := redisx.NewClient(redisx.Options{
		Addrs: []string{addr},
		DB:    15, // 用独立的 DB，避免污染开发库
	})
	if err != nil {
		t.Fatalf("连接测试 Redis 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
	})

	store := NewRedisStore(client, prefix)
	// 清理本次测试用到的所有 key。
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, err := client.Keys(ctx, prefix+"*").Result()
		if err != nil {
			return
		}
		if len(keys) > 0 {
			_ = client.Del(ctx, keys...).Err()
		}
	})

	return store
}

// 测试作用域。
func testScope() Scope {
	return Scope{
		Namespace: "tenant-test",
		SubjectID: "app-a",
		Model:     "gpt-4",
		Class:     "chat",
	}
}

// testChainBuckets 返回链路预占测试用的两桶链（企业桶 + 应用桶）。
func testChainBuckets() []ChainBucket {
	return []ChainBucket{
		{BucketID: "tenant:1||chat", Limit: 10000},
		{BucketID: "application:7||chat", Limit: 5000},
	}
}

// chainScope 返回与链桶维度对应的 Scope（用于查询桶占用）。
//
// 参数说明：
//   - namespace: 命名空间
//   - subjectID: 主体维度（如 "tenant:1"）
//   - class: 请求类别
//
// 说明：
//
//	IMPORTANT: Scope.BucketID() = SubjectID|Model|Class。
//	链桶的完整维度是 subject||class（模型空），
//	所以这里必须传主体与类别两个参数，让 Scope 自己拼完整维度；
//	把完整维度当 SubjectID 传入会多拼一层（subject||class||），
//	读到一个不存在的桶。
func chainScope(namespace, subjectID, class string) Scope {
	return Scope{Namespace: namespace, SubjectID: subjectID, Model: "", Class: class}
}

// bucketScopeOf 从链桶结构还原查询作用域。
func bucketScopeOf(namespace string, b ChainBucket) Scope {
	// BucketID = subject||class（链桶模型维度恒为空）。
	idx := strings.Index(b.BucketID, "||")
	if idx < 0 {
		panic("链桶维度格式非法: " + b.BucketID)
	}
	return chainScope(namespace, b.BucketID[:idx], b.BucketID[idx+2:])
}

// TestReserveChainHappyPath 验证链路预占正常流程。
func TestReserveChainHappyPath(t *testing.T) {
	store := newTestStore(t, "eatc:test:chain:happy:")
	buckets := testChainBuckets()
	ns := "tenant-1"
	ctx := context.Background()

	result, err := store.ReserveChain(ctx, ns, buckets, "consumer|attempt-1", 800, 300)
	if err != nil {
		t.Fatalf("链路预占应成功, got err=%v", err)
	}
	if !result.OK || result.Reserved != 800 {
		t.Fatalf("预占结果不符: %+v", result)
	}
	// available 应为链上最紧桶的余额：5000-800=4200。
	if result.Available != 4200 {
		t.Fatalf("剩余额度应为 4200, got=%d", result.Available)
	}

	// 两个桶都要被冻结。
	for _, b := range buckets {
		used, err := store.BucketUsed(ctx, bucketScopeOf(ns, b))
		if err != nil {
			t.Fatalf("查询桶占用失败: %v", err)
		}
		if used != 800 {
			t.Fatalf("桶 %s 占用应为 800, got=%d", b.BucketID, used)
		}
	}
}

// TestReserveChainExceededNoPartial 验证链上任一桶超限时整体拒绝且无部分扣减。
func TestReserveChainExceededNoPartial(t *testing.T) {
	store := newTestStore(t, "eatc:test:chain:exceed:")
	ns := "tenant-1"
	ctx := context.Background()

	// 先占掉应用桶的大部分额度。
	buckets := testChainBuckets()
	if _, err := store.ReserveChain(ctx, ns, buckets, "consumer|a-0", 4500, 300); err != nil {
		t.Fatalf("首次预占应成功: %v", err)
	}

	// 再预占 800：应用桶只剩 500，应整体拒绝。
	result, err := store.ReserveChain(ctx, ns, buckets, "consumer|a-1", 800, 300)
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("链路超限应返回 ErrQuotaExceeded, got=%v", err)
	}
	if result.OK {
		t.Fatalf("超限时不应预占成功")
	}
	if result.Available != 500 {
		t.Fatalf("剩余额度应为 500, got=%d", result.Available)
	}

	// 关键：企业桶不能被部分扣减（无中间态）。
	tenantUsed, err := store.BucketUsed(ctx, chainScope(ns, "tenant:1", "chat"))
	if err != nil {
		t.Fatalf("查询桶占用失败: %v", err)
	}
	if tenantUsed != 4500 {
		t.Fatalf("企业桶不应被部分扣减, got=%d", tenantUsed)
	}
}

// TestReserveChainIdempotent 验证同一幂等键的重复预占不重复扣减。
func TestReserveChainIdempotent(t *testing.T) {
	store := newTestStore(t, "eatc:test:chain:idem:")
	buckets := testChainBuckets()
	ns := "tenant-1"
	ctx := context.Background()

	if _, err := store.ReserveChain(ctx, ns, buckets, "consumer|a-1", 800, 300); err != nil {
		t.Fatalf("首次预占应成功: %v", err)
	}
	// 幂等命中：即便额度不够重复预占，也必须返回首次结果而非拒绝。
	result, err := store.ReserveChain(ctx, ns, buckets, "consumer|a-1", 99999, 300)
	if err != nil {
		t.Fatalf("幂等重放应成功: %v", err)
	}
	if !result.Idempotent {
		t.Fatalf("应标记幂等命中")
	}
	used, err := store.BucketUsed(ctx, chainScope(ns, "tenant:1", "chat"))
	if err != nil {
		t.Fatalf("查询桶占用失败: %v", err)
	}
	if used != 800 {
		t.Fatalf("幂等重放不应重复扣减, got=%d", used)
	}
}

// TestSettleChain 验证链路结算：真实用量替换预占，两桶同步调整。
func TestSettleChain(t *testing.T) {
	store := newTestStore(t, "eatc:test:chain:settle:")
	buckets := testChainBuckets()
	ns := "tenant-1"
	ctx := context.Background()

	if _, err := store.ReserveChain(ctx, ns, buckets, "consumer|a-1", 800, 300); err != nil {
		t.Fatalf("预占应成功: %v", err)
	}

	// 实际用量 300 < 预占 800：每桶退还 500。
	result, err := store.SettleChain(ctx, ns, buckets, "consumer|a-1", 300, 300)
	if err != nil {
		t.Fatalf("链路结算应成功: %v", err)
	}
	if !result.OK || result.Refund != 500 || result.Delta != -500 {
		t.Fatalf("结算结果不符: %+v", result)
	}
	for _, b := range buckets {
		used, err := store.BucketUsed(ctx, bucketScopeOf(ns, b))
		if err != nil {
			t.Fatalf("查询桶占用失败: %v", err)
		}
		if used != 300 {
			t.Fatalf("桶 %s 结算后占用应为 300, got=%d", b.BucketID, used)
		}
	}

	// 重复结算必须幂等，绝不重复退差额。
	again, err := store.SettleChain(ctx, ns, buckets, "consumer|a-1", 300, 300)
	if err != nil {
		t.Fatalf("重复结算应幂等成功: %v", err)
	}
	if !again.Idempotent {
		t.Fatalf("重复结算应标记幂等")
	}
	used, _ := store.BucketUsed(ctx, chainScope(ns, "tenant:1", "chat"))
	if used != 300 {
		t.Fatalf("幂等结算不应再改动桶占用, got=%d", used)
	}
}

// TestSettleChainOverrun 验证实际用量超出预占时记账不退还（超支入账）。
func TestSettleChainOverrun(t *testing.T) {
	store := newTestStore(t, "eatc:test:chain:overrun:")
	buckets := testChainBuckets()
	ns := "tenant-1"
	ctx := context.Background()

	if _, err := store.ReserveChain(ctx, ns, buckets, "consumer|a-1", 800, 300); err != nil {
		t.Fatalf("预占应成功: %v", err)
	}
	// 实际用量 1000 > 预占 800：每桶多记 200。
	result, err := store.SettleChain(ctx, ns, buckets, "consumer|a-1", 1000, 300)
	if err != nil {
		t.Fatalf("结算应成功: %v", err)
	}
	if result.Delta != 200 {
		t.Fatalf("超支应记账 delta=200, got=%d", result.Delta)
	}
	used, _ := store.BucketUsed(ctx, chainScope(ns, "tenant:1", "chat"))
	if used != 1000 {
		t.Fatalf("桶占用应为 1000, got=%d", used)
	}
}

// TestReleaseChain 验证异常路径全额释放。
func TestReleaseChain(t *testing.T) {
	store := newTestStore(t, "eatc:test:chain:release:")
	buckets := testChainBuckets()
	ns := "tenant-1"
	ctx := context.Background()

	if _, err := store.ReserveChain(ctx, ns, buckets, "consumer|a-1", 800, 300); err != nil {
		t.Fatalf("预占应成功: %v", err)
	}
	if err := store.ReleaseChain(ctx, ns, buckets, "consumer|a-1", 300); err != nil {
		t.Fatalf("链路释放应成功: %v", err)
	}
	for _, b := range buckets {
		used, err := store.BucketUsed(ctx, bucketScopeOf(ns, b))
		if err != nil {
			t.Fatalf("查询桶占用失败: %v", err)
		}
		if used != 0 {
			t.Fatalf("桶 %s 释放后占用应为 0, got=%d", b.BucketID, used)
		}
	}

	// 重复释放必须幂等，绝不二次退还。
	if err := store.ReleaseChain(ctx, ns, buckets, "consumer|a-1", 300); err != nil {
		t.Fatalf("重复释放应幂等成功: %v", err)
	}
}

// TestReleaseChainAfterSettle 验证已结算的链路释放是幂等命中（不免费使用）。
func TestReleaseChainAfterSettle(t *testing.T) {
	store := newTestStore(t, "eatc:test:chain:rel-settle:")
	buckets := testChainBuckets()
	ns := "tenant-1"
	ctx := context.Background()

	if _, err := store.ReserveChain(ctx, ns, buckets, "consumer|a-1", 800, 300); err != nil {
		t.Fatalf("预占应成功: %v", err)
	}
	if _, err := store.SettleChain(ctx, ns, buckets, "consumer|a-1", 800, 300); err != nil {
		t.Fatalf("结算应成功: %v", err)
	}
	// 已结算后再释放：不得退钱，否则等于免费使用。
	if err := store.ReleaseChain(ctx, ns, buckets, "consumer|a-1", 300); err != nil {
		t.Fatalf("已结算后释放应幂等返回 nil, got=%v", err)
	}
	used, _ := store.BucketUsed(ctx, chainScope(ns, "tenant:1", "chat"))
	if used != 800 {
		t.Fatalf("已结算的占用不得被释放退回, got=%d", used)
	}
}

// TestReserveHappyPath 验证正常预占流程。
func TestReserveHappyPath(t *testing.T) {
	store := newTestStore(t, "eatc:test:happy:")
	scope := testScope()
	ctx := context.Background()

	result, err := store.Reserve(ctx, scope, 10000, "consumer|attempt-1", 500, 300)
	if err != nil {
		t.Fatalf("预占应成功, got err=%v", err)
	}
	if !result.OK {
		t.Fatalf("预占应成功, got OK=false")
	}
	if result.Reserved != 500 {
		t.Fatalf("预占额度应为 500, got=%d", result.Reserved)
	}
	if result.Available != 9500 {
		t.Fatalf("剩余额度应为 9500, got=%d", result.Available)
	}

	// 桶内净占用应为 500。
	used, err := store.BucketUsed(ctx, scope)
	if err != nil {
		t.Fatalf("查询桶占用失败: %v", err)
	}
	if used != 500 {
		t.Fatalf("桶占用应为 500, got=%d", used)
	}
}

// TestReserveExceeded 验证额度不足时被拒绝。
func TestReserveExceeded(t *testing.T) {
	store := newTestStore(t, "eatc:test:exceed:")
	scope := testScope()
	ctx := context.Background()

	// 上限 1000，预占 800 成功。
	if _, err := store.Reserve(ctx, scope, 1000, "consumer|a-1", 800, 300); err != nil {
		t.Fatalf("首次预占应成功: %v", err)
	}
	// 再预占 500 应被拒绝（800+500 > 1000）。
	result, err := store.Reserve(ctx, scope, 1000, "consumer|a-2", 500, 300)
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("应返回额度不足错误, got err=%v", err)
	}
	if result.OK {
		t.Fatalf("额度不足时 OK 应为 false")
	}
	if result.Available != 200 {
		t.Fatalf("剩余额度应为 200, got=%d", result.Available)
	}

	// 桶占用不应被失败的预占改变。
	used, _ := store.BucketUsed(ctx, scope)
	if used != 800 {
		t.Fatalf("失败的预占不应改变桶占用, got=%d 期望=800", used)
	}
}

// TestReserveIdempotent 验证幂等：同一幂等键重复预占不重复扣减。
//
// 这是防超卖的关键。若不幂等，重试会重复冻结额度，
// 用户看到的是「额度莫名其妙少了」。
func TestReserveIdempotent(t *testing.T) {
	store := newTestStore(t, "eatc:test:idem:")
	scope := testScope()
	ctx := context.Background()

	first, err := store.Reserve(ctx, scope, 10000, "consumer|same", 500, 300)
	if err != nil {
		t.Fatalf("首次预占应成功: %v", err)
	}
	if first.Idempotent {
		t.Fatalf("首次预占不应命中幂等")
	}

	second, err := store.Reserve(ctx, scope, 10000, "consumer|same", 500, 300)
	if err != nil {
		t.Fatalf("重复预占应成功（幂等命中）: %v", err)
	}
	if !second.Idempotent {
		t.Fatalf("重复预占应命中幂等")
	}

	// 关键断言：桶占用仍为 500，未被重复扣减。
	used, _ := store.BucketUsed(ctx, scope)
	if used != 500 {
		t.Fatalf("幂等预占不应重复扣减, 桶占用=%d 期望=500", used)
	}
}

// TestSettleRefund 验证结算退还多冻结部分。
func TestSettleRefund(t *testing.T) {
	store := newTestStore(t, "eatc:test:refund:")
	scope := testScope()
	ctx := context.Background()

	if _, err := store.Reserve(ctx, scope, 10000, "consumer|a-1", 800, 300); err != nil {
		t.Fatalf("预占应成功: %v", err)
	}

	// 实际只用 300，应退还 500。
	result, err := store.Settle(ctx, scope, "consumer|a-1", 300, 300)
	if err != nil {
		t.Fatalf("结算应成功: %v", err)
	}
	if !result.OK {
		t.Fatalf("结算应成功")
	}
	if result.Refund != 500 {
		t.Fatalf("应退还 500, got=%d", result.Refund)
	}
	if result.Delta != -500 {
		t.Fatalf("净变化应为 -500, got=%d", result.Delta)
	}

	used, _ := store.BucketUsed(ctx, scope)
	if used != 300 {
		t.Fatalf("结算后桶占用应为 300, got=%d", used)
	}

	// 累计已用应为 300（与桶净占用口径不同）。
	total, _ := store.Used(ctx, scope)
	if total != 300 {
		t.Fatalf("累计已用应为 300, got=%d", total)
	}
}

// TestSettleOverdraw 验证实际用量超预占时，多消耗部分被记账。
//
// 这是最容易被写错的地方：若只退不记，
// 等于账本替租户免单，预算上限形同虚设。
func TestSettleOverdraw(t *testing.T) {
	store := newTestStore(t, "eatc:test:overdraw:")
	scope := testScope()
	ctx := context.Background()

	if _, err := store.Reserve(ctx, scope, 10000, "consumer|a-1", 500, 300); err != nil {
		t.Fatalf("预占应成功: %v", err)
	}

	// 实际用了 800，比预占多 300。
	result, err := store.Settle(ctx, scope, "consumer|a-1", 800, 300)
	if err != nil {
		t.Fatalf("结算应成功: %v", err)
	}
	if result.Refund != 0 {
		t.Fatalf("多消耗时不应退还, got refund=%d", result.Refund)
	}
	if result.Delta != 300 {
		t.Fatalf("净变化应为 +300, got=%d", result.Delta)
	}

	// 桶占用必须变成 800（多消耗被记账），而不是停在 500。
	used, _ := store.BucketUsed(ctx, scope)
	if used != 800 {
		t.Fatalf("多消耗部分必须被记账, 桶占用=%d 期望=800", used)
	}

	total, _ := store.Used(ctx, scope)
	if total != 800 {
		t.Fatalf("累计已用应为 800, got=%d", total)
	}
}

// TestSettleIdempotent 验证重复结算不重复退差额。
func TestSettleIdempotent(t *testing.T) {
	store := newTestStore(t, "eatc:test:settle-idem:")
	scope := testScope()
	ctx := context.Background()

	if _, err := store.Reserve(ctx, scope, 10000, "consumer|a-1", 800, 300); err != nil {
		t.Fatalf("预占应成功: %v", err)
	}
	if _, err := store.Settle(ctx, scope, "consumer|a-1", 300, 300); err != nil {
		t.Fatalf("首次结算应成功: %v", err)
	}

	// 第二次结算应幂等命中。
	result, err := store.Settle(ctx, scope, "consumer|a-1", 300, 300)
	if err != nil {
		t.Fatalf("重复结算应幂等命中而非报错: %v", err)
	}
	if !result.Idempotent {
		t.Fatalf("重复结算应命中幂等")
	}

	// 桶占用仍应是 300，未被二次退还抬高。
	used, _ := store.BucketUsed(ctx, scope)
	if used != 300 {
		t.Fatalf("重复结算不应再次退还, 桶占用=%d 期望=300", used)
	}
}

// TestRelease 验证异常路径全额释放。
func TestRelease(t *testing.T) {
	store := newTestStore(t, "eatc:test:release:")
	scope := testScope()
	ctx := context.Background()

	if _, err := store.Reserve(ctx, scope, 10000, "consumer|a-1", 800, 300); err != nil {
		t.Fatalf("预占应成功: %v", err)
	}
	if err := store.Release(ctx, scope, "consumer|a-1", 300); err != nil {
		t.Fatalf("释放应成功: %v", err)
	}

	used, _ := store.BucketUsed(ctx, scope)
	if used != 0 {
		t.Fatalf("释放后桶占用应为 0, got=%d", used)
	}

	// 重复释放不应把桶占用减成负数。
	if err := store.Release(ctx, scope, "consumer|a-1", 300); err != nil {
		t.Fatalf("重复释放应幂等命中而非报错: %v", err)
	}
	used, _ = store.BucketUsed(ctx, scope)
	if used != 0 {
		t.Fatalf("重复释放后桶占用仍应为 0, got=%d", used)
	}
}

// TestReleaseAfterSettle 验证已结算的预占不被全额释放。
//
// 若允许全额释放，等于免费使用——已按实际量结算并退过差额，
// 再全额退一次就是凭空造额度。
func TestReleaseAfterSettle(t *testing.T) {
	store := newTestStore(t, "eatc:test:release-settled:")
	scope := testScope()
	ctx := context.Background()

	if _, err := store.Reserve(ctx, scope, 10000, "consumer|a-1", 800, 300); err != nil {
		t.Fatalf("预占应成功: %v", err)
	}
	if _, err := store.Settle(ctx, scope, "consumer|a-1", 300, 300); err != nil {
		t.Fatalf("结算应成功: %v", err)
	}

	// 释放已结算的预占：不应改变桶占用。
	if err := store.Release(ctx, scope, "consumer|a-1", 300); err != nil {
		t.Fatalf("释放已结算预占应幂等命中: %v", err)
	}
	used, _ := store.BucketUsed(ctx, scope)
	if used != 300 {
		t.Fatalf("已结算后释放不应改变桶占用, got=%d 期望=300", used)
	}
}

// TestReclaim 验证过期预占被回收，额度归还。
func TestReclaim(t *testing.T) {
	store := newTestStore(t, "eatc:test:reclaim:")
	scope := testScope()
	ctx := context.Background()

	// TTL 1 秒，deadline 很快到期。
	if _, err := store.Reserve(ctx, scope, 10000, "consumer|a-1", 800, 1); err != nil {
		t.Fatalf("预占应成功: %v", err)
	}
	used, _ := store.BucketUsed(ctx, scope)
	if used != 800 {
		t.Fatalf("预占后桶占用应为 800, got=%d", used)
	}

	// 等待过期。
	time.Sleep(2100 * time.Millisecond)

	count, refund, err := store.Reclaim(ctx, scope, 100, 300)
	if err != nil {
		t.Fatalf("回收应成功: %v", err)
	}
	if count != 1 {
		t.Fatalf("应回收 1 条, got=%d", count)
	}
	if refund != 800 {
		t.Fatalf("应归还 800, got=%d", refund)
	}

	used, _ = store.BucketUsed(ctx, scope)
	if used != 0 {
		t.Fatalf("回收后桶占用应为 0, got=%d", used)
	}
}

// TestUnlimitedScope 验证不限额维度不拦截请求。
func TestUnlimitedScope(t *testing.T) {
	store := newTestStore(t, "eatc:test:unlimited:")
	scope := testScope()
	ctx := context.Background()

	// limit = 0 表示不限额。
	result, err := store.Reserve(ctx, scope, 0, "consumer|a-1", 999999, 300)
	if err != nil {
		t.Fatalf("不限额维度不应拒绝: %v", err)
	}
	if !result.OK {
		t.Fatalf("不限额维度预占应成功")
	}
	if result.Available != -1 {
		t.Fatalf("不限额时 Available 应为 -1, got=%d", result.Available)
	}
}

// TestDimensionIsolation 验证不同维度独立计费。
//
// 高频 embedding 请求不该吃掉 chat 的预算。
func TestDimensionIsolation(t *testing.T) {
	store := newTestStore(t, "eatc:test:dimension:")
	ctx := context.Background()

	chatScope := Scope{Namespace: "t", SubjectID: "app", Model: "gpt-4", Class: "chat"}
	embedScope := Scope{Namespace: "t", SubjectID: "app", Model: "text-embed", Class: "embedding"}

	if _, err := store.Reserve(ctx, chatScope, 1000, "consumer|c-1", 900, 300); err != nil {
		t.Fatalf("chat 预占应成功: %v", err)
	}
	// embedding 维度独立，应仍有完整额度。
	result, err := store.Reserve(ctx, embedScope, 1000, "consumer|e-1", 900, 300)
	if err != nil {
		t.Fatalf("embedding 维度预占应成功: %v", err)
	}
	if result.Available != 100 {
		t.Fatalf("embedding 维度剩余应为 100, got=%d", result.Available)
	}
}

// TestNamespaceIsolation 验证租户之间额度隔离。
func TestNamespaceIsolation(t *testing.T) {
	store := newTestStore(t, "eatc:test:ns:")
	ctx := context.Background()

	tenantA := Scope{Namespace: "tenant-a", SubjectID: "app", Model: "gpt-4", Class: "chat"}
	tenantB := Scope{Namespace: "tenant-b", SubjectID: "app", Model: "gpt-4", Class: "chat"}

	if _, err := store.Reserve(ctx, tenantA, 1000, "consumer|a-1", 1000, 300); err != nil {
		t.Fatalf("租户 A 预占应成功: %v", err)
	}
	// 租户 B 有独立额度，不应被 A 的占用影响。
	if _, err := store.Reserve(ctx, tenantB, 1000, "consumer|b-1", 1000, 300); err != nil {
		t.Fatalf("租户 B 应有独立额度: %v", err)
	}
}

// TestInvalidParams 验证非法参数被拦截。
func TestInvalidParams(t *testing.T) {
	store := newTestStore(t, "eatc:test:invalid:")
	scope := testScope()
	ctx := context.Background()

	if _, err := store.Reserve(ctx, scope, 1000, "consumer|a-1", 0, 300); !errors.Is(err, ErrInvalidCost) {
		t.Fatalf("cost=0 应返回 ErrInvalidCost, got=%v", err)
	}
	if _, err := store.Reserve(ctx, scope, 1000, "", 100, 300); !errors.Is(err, ErrInvalidCost) {
		t.Fatalf("空幂等键应返回 ErrInvalidCost, got=%v", err)
	}
	if _, err := store.Reserve(ctx, scope, 1000, "consumer|a-1", 100, 0); !errors.Is(err, ErrInvalidCost) {
		t.Fatalf("ttl=0 应返回 ErrInvalidCost, got=%v", err)
	}
}

// TestCostWeights 验证加权额度计算。
func TestCostWeights(t *testing.T) {
	w := CostWeights{Input: 1, Output: 2, Cached: 0}
	got := w.Cost(TokenUsage{Input: 100, Output: 50, Cached: 30})
	// 100*1 + 50*2 + 30*0 = 200
	if got != 200 {
		t.Fatalf("加权额度应为 200, got=%d", got)
	}

	// 缓存命中不计费时应为 0 权重。
	w2 := CostWeights{Input: 1, Output: 1, Cached: 0}
	if got := w2.Cost(TokenUsage{Input: 100, Output: 0, Cached: 100}); got != 100 {
		t.Fatalf("缓存命中不计费时应为 100, got=%d", got)
	}
}

// TestCostWeightsCacheWriteDimension 验证缓存写作为独立维度参与计费。
//
// 说明：
//
//	缓存写有真实上游成本（约输入价的 1.25 倍），
//	必须与缓存读、普通输入分开成桶，
//	否则无法按租户策略给缓存写单独定价。
func TestCostWeightsCacheWriteDimension(t *testing.T) {
	// 缓存写权重为 0（默认）：写缓存不额外消耗额度。
	w := CostWeights{Input: 1, Output: 1, Cached: 0, CacheWrite: 0}
	got := w.Cost(TokenUsage{Input: 100, Output: 50, Cached: 30, CacheWrite: 20})
	// 100*1 + 50*1 + 30*0 + 20*0 = 150
	if got != 150 {
		t.Fatalf("缓存写权重为 0 时消耗应为 150, got=%d", got)
	}

	// 缓存写权重为 1：写缓存按输入价消耗额度。
	w2 := CostWeights{Input: 1, Output: 1, Cached: 0, CacheWrite: 1}
	got2 := w2.Cost(TokenUsage{Input: 100, Output: 50, Cached: 30, CacheWrite: 20})
	// 100*1 + 50*1 + 30*0 + 20*1 = 170
	if got2 != 170 {
		t.Fatalf("缓存写权重为 1 时消耗应为 170, got=%d", got2)
	}
}

// TestCostWeightsDimensionsAreDisjoint 验证四个维度互不重叠时计费正确。
//
// 说明：
//
//	若把含缓存的总输入塞进 Input，再把缓存量塞进 Cached，
//	同一批 Token 会被计费两次。
//	调用方必须按互斥口径传值。
func TestCostWeightsDimensionsAreDisjoint(t *testing.T) {
	w := CostWeights{Input: 1, Output: 1, Cached: 0.1, CacheWrite: 1.25}

	// 互斥口径：100 普通输入 + 800 缓存读 + 200 缓存写 + 50 输出。
	got := w.Cost(TokenUsage{
		Input: 100, Output: 50, Cached: 800, CacheWrite: 200,
	})
	// 100*1 + 50*1 + 800*0.1 + 200*1.25 = 100 + 50 + 80 + 250 = 480
	if got != 480 {
		t.Fatalf("互斥分桶消耗应为 480, got=%d", got)
	}

	// 错误口径：把总输入（含缓存）也塞进 Input，会多计一次。
	bad := w.Cost(TokenUsage{
		Input: 1100, Output: 50, Cached: 800, CacheWrite: 200,
	})
	if bad <= got {
		t.Fatalf("错误口径不应比互斥口径更省, bad=%d good=%d", bad, got)
	}
}

// TestConcurrentReserveNotExceedLimit 验证并发预占不突破上限。
//
// 这是额度硬上限的核心保证。
// 若预占不是原子的，并发请求会各自读到同一个旧 used 值，
// 全部通过检查，最终占用远超上限（超卖）。
func TestConcurrentReserveNotExceedLimit(t *testing.T) {
	store := newTestStore(t, "eatc:test:concurrent:")
	scope := testScope()
	ctx := context.Background()

	const limit = 10000
	const cost = 100
	const concurrency = 200
	const expectSuccess = limit / cost

	var wg sync.WaitGroup
	var mu sync.Mutex
	successCount := 0

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			idemKey := fmt.Sprintf("consumer|attempt-%d", idx)
			if _, err := store.Reserve(ctx, scope, limit, idemKey, cost, 300); err == nil {
				mu.Lock()
				successCount++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()

	if successCount*cost > limit {
		t.Fatalf("并发预占突破了上限: 成功 %d 次 × %d = %d > %d",
			successCount, cost, successCount*cost, limit)
	}
	if successCount != expectSuccess {
		t.Fatalf("应恰好成功 %d 次, got=%d", expectSuccess, successCount)
	}

	used, _ := store.BucketUsed(ctx, scope)
	if used > limit {
		t.Fatalf("桶占用超过上限: %d > %d", used, limit)
	}
}
