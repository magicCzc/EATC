package proxy

// 本文件验证跨副本共享熔断器的两类行为：
//
//  1. fail-open 降级（用替身验证，不依赖外部服务）：
//     Redis 不可用时探测放行、记录不生效、状态查询视为放行——
//     熔断器是保护措施，Redis 抖动不能让整个网关拒绝请求。
//
//  2. 跨副本状态共享（用真实 Redis 验证，不可达时跳过）：
//     两个熔断器实例连同一个 Redis key，模拟两个副本——
//     A 副本记的失败，B 副本必须立刻看得见；
//     半开探测名额被 A 抢走后，B 必须拿不到。
//     这正是「多副本下阈值被放大 N 倍」问题的反向证明。

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/magicCzc/EATC/gateway/internal/config"
	"github.com/magicCzc/EATC/gateway/internal/redisx"
)

// fakeBreakerRedis 是共享熔断器测试用的 Redis 替身。
//
// 说明：
//
//	每个依赖点都可以注入一个错误，模拟 Redis 故障。
//	错误为 nil 时返回零值结果（脚本返回 nil、hash 字段全空）。
type fakeBreakerRedis struct {
	// evalErr 是脚本执行错误。
	evalErr error
	// scriptErr 是脚本加载错误。
	scriptErr error
	// hmgetErr 是状态读取错误。
	hmgetErr error
	// evalCalls 统计脚本执行次数，用于验证「禁用时零调用」。
	evalCalls int
	// hmgetCalls 统计状态读取次数。
	hmgetCalls int
}

// EvalSha 执行脚本（替身：只计数并返回预置错误）。
func (f *fakeBreakerRedis) EvalSha(
	_ context.Context, _ string, _ []string, _ ...interface{},
) *redis.Cmd {
	f.evalCalls++
	return redis.NewCmdResult(nil, f.evalErr)
}

// ScriptLoad 加载脚本（替身：返回预置错误）。
func (f *fakeBreakerRedis) ScriptLoad(
	_ context.Context, _ string,
) *redis.StringCmd {
	cmd := &redis.StringCmd{}
	cmd.SetErr(f.scriptErr)
	return cmd
}

// HMGet 批量读 hash 字段（替身：只计数并返回预置错误）。
func (f *fakeBreakerRedis) HMGet(
	_ context.Context, _ string, _ ...string,
) *redis.SliceCmd {
	f.hmgetCalls++
	cmd := &redis.SliceCmd{}
	cmd.SetErr(f.hmgetErr)
	return cmd
}

// newTestSharedBreakerCfg 构造测试用共享熔断配置。
func newTestSharedBreakerCfg() config.CircuitBreakerConfig {
	return config.CircuitBreakerConfig{
		Enabled:           true,
		FailureThreshold:  3,
		Cooldown:          30 * time.Second,
		HalfOpenMaxProbes: 1,
	}
}

// newTestSharedLogger 返回静音日志器（测试输出不刷屏）。
func newTestSharedLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestSharedBreakerFailOpenOnRedisError 验证 Redis 故障时按 fail-open 放行。
//
// 说明：
//
//	这是共享熔断器最重要的安全属性：
//	熔断器是保护措施，Redis 抖动不该让整个网关拒绝所有请求。
func TestSharedBreakerFailOpenOnRedisError(t *testing.T) {
	redisErr := errors.New("connection refused")
	fake := &fakeBreakerRedis{
		evalErr:   redisErr,
		scriptErr: redisErr,
		hmgetErr:  redisErr,
	}
	sb := newSharedBreaker(fake, "", newTestSharedBreakerCfg(), newTestSharedLogger())
	ctx := context.Background()

	// 故障时探测放行。
	if !sb.tryAcquire(ctx, "upstream-a") {
		t.Errorf("Redis 故障时探测应放行（fail-open）")
	}
	// 故障时记录不生效，也不报告跃迁。
	if sb.record(ctx, "upstream-a", true) {
		t.Errorf("Redis 故障时记录不应报告熔断跃迁")
	}
	// 故障时状态查询视为放行。
	if sb.isOpen(ctx, "upstream-a") {
		t.Errorf("Redis 故障时状态查询应视为放行（fail-open）")
	}
}

// TestSharedBreakerDisabledNeverTouchesRedis 验证开关关闭时零 Redis 调用。
func TestSharedBreakerDisabledNeverTouchesRedis(t *testing.T) {
	fake := &fakeBreakerRedis{}
	cfg := newTestSharedBreakerCfg()
	cfg.Enabled = false
	sb := newSharedBreaker(fake, "", cfg, newTestSharedLogger())
	ctx := context.Background()

	if !sb.tryAcquire(ctx, "upstream-a") {
		t.Errorf("开关关闭时探测应放行")
	}
	if sb.record(ctx, "upstream-a", true) {
		t.Errorf("开关关闭时记录不应报告跃迁")
	}
	if sb.isOpen(ctx, "upstream-a") {
		t.Errorf("开关关闭时不应判定熔断")
	}
	if fake.evalCalls != 0 || fake.hmgetCalls != 0 {
		t.Errorf("开关关闭时不应产生 Redis 调用，脚本 %d 次、读取 %d 次",
			fake.evalCalls, fake.hmgetCalls)
	}
}

// TestSharedBreakerConfigRefresh 验证配置热刷新生效。
//
// 说明：
//
//	配置在实例创建时被快照固定是「配置写了不起作用」的典型形态，
//	共享实现与本地实现必须遵守同一约定。
func TestSharedBreakerConfigRefresh(t *testing.T) {
	fake := &fakeBreakerRedis{}
	cfg := newTestSharedBreakerCfg()
	cfg.Enabled = false
	sb := newSharedBreaker(fake, "", cfg, newTestSharedLogger())
	ctx := context.Background()

	// 关闭状态：零 Redis 调用。
	if sb.isOpen(ctx, "upstream-a") {
		t.Errorf("开关关闭时不应判定熔断")
	}
	if fake.hmgetCalls != 0 {
		t.Fatalf("开关关闭时不应产生状态查询调用")
	}

	// 热更新：打开开关后应开始查询状态。
	sb.applyConfig(newTestSharedBreakerCfg())
	_ = sb.isOpen(ctx, "upstream-a")
	if fake.hmgetCalls == 0 {
		t.Errorf("开关打开后应产生状态查询调用")
	}
}

// TestSharedBreakerCrossReplicaOpens 验证失败计数跨副本共享。
//
// 说明：
//
//	副本 A 记 2 次失败，副本 B 记第 3 次失败——阈值 3，
//	B 触发跃迁后 A 必须立刻看到熔断。
//	本地熔断器做不到这一点：A、B 各数各的，谁也到不了 3。
//	Redis 不可达时跳过（CI 的无外部服务档不执行真实 Redis 用例）。
func TestSharedBreakerCrossReplicaOpens(t *testing.T) {
	client := newTestSharedRedisClient(t, "eatc:cbtest-xreplica")
	ctx := context.Background()
	prefix := "eatc:cbtest-xreplica"

	cfg := newTestSharedBreakerCfg()
	replicaA := newSharedBreaker(client, prefix, cfg, newTestSharedLogger())
	replicaB := newSharedBreaker(client, prefix, cfg, newTestSharedLogger())

	// 副本 A 记 2 次失败。
	if replicaA.record(ctx, "upstream-a", true) {
		t.Fatalf("未达阈值不应报告跃迁")
	}
	if replicaA.record(ctx, "upstream-a", true) {
		t.Fatalf("未达阈值不应报告跃迁")
	}
	// 副本 B 此时应看到 2 次失败，尚未熔断。
	if replicaB.isOpen(ctx, "upstream-a") {
		t.Fatalf("未达阈值不应熔断")
	}
	// 副本 B 记第 3 次失败：跨副本达到阈值，应触发跃迁。
	if !replicaB.record(ctx, "upstream-a", true) {
		t.Fatalf("跨副本达到阈值应报告跃迁")
	}
	// 副本 A 必须立刻看到熔断。
	if !replicaA.isOpen(ctx, "upstream-a") {
		t.Errorf("副本 A 应看到副本 B 触发的熔断")
	}
	// 副本 A 的探测请求应被拒绝。
	if replicaA.tryAcquire(ctx, "upstream-a") {
		t.Errorf("熔断中副本 A 的探测请求应被拒绝")
	}
}

// TestSharedBreakerHalfOpenCrossReplicaExclusive 验证半开探测名额跨副本互斥。
//
// 说明：
//
//	冷却结束后只有一个副本能抢到探测名额，
//	另一个副本必须被拒绝——否则冷却一过，
//	两个副本各发一个探测请求，等于用双倍流量打还没恢复的上游。
func TestSharedBreakerHalfOpenCrossReplicaExclusive(t *testing.T) {
	client := newTestSharedRedisClient(t, "eatc:cbtest-halfopen")
	ctx := context.Background()
	prefix := "eatc:cbtest-halfopen"

	cfg := newTestSharedBreakerCfg()
	cfg.FailureThreshold = 1
	cfg.Cooldown = 20 * time.Millisecond
	replicaA := newSharedBreaker(client, prefix, cfg, newTestSharedLogger())
	replicaB := newSharedBreaker(client, prefix, cfg, newTestSharedLogger())

	// 达到阈值，熔断打开。
	if !replicaA.record(ctx, "upstream-a", true) {
		t.Fatalf("达到阈值应报告跃迁")
	}
	// 等冷却结束。
	time.Sleep(40 * time.Millisecond)

	// 副本 A 抢到探测名额。
	if !replicaA.tryAcquire(ctx, "upstream-a") {
		t.Fatalf("冷却结束后副本 A 应抢到探测名额")
	}
	// 副本 B 名额已被占用，必须被拒绝。
	if replicaB.tryAcquire(ctx, "upstream-a") {
		t.Errorf("半开探测名额应跨副本互斥")
	}
	// 状态查询不应消耗名额：B 多次查询结果一致。
	for i := 0; i < 3; i++ {
		if !replicaB.isOpen(ctx, "upstream-a") {
			t.Errorf("名额已满时状态查询应判定拒绝")
		}
	}
	// A 探测成功：熔断关闭，B 恢复放行。
	replicaA.record(ctx, "upstream-a", false)
	if replicaB.isOpen(ctx, "upstream-a") {
		t.Errorf("探测成功后副本 B 应恢复放行")
	}
	if !replicaB.tryAcquire(ctx, "upstream-a") {
		t.Errorf("探测成功后副本 B 应能正常拿到探测名额")
	}
}

// TestSharedBreakerProbeFailureReopensAcrossReplicas 验证探测失败跨副本重新熔断。
//
// 说明：
//
//	半开期探测失败后，发起探测的副本与另一个副本都必须回到熔断态——
//	探测失败意味着上游确实没恢复，这个结论属于全体副本。
func TestSharedBreakerProbeFailureReopensAcrossReplicas(t *testing.T) {
	client := newTestSharedRedisClient(t, "eatc:cbtest-reopen")
	ctx := context.Background()
	prefix := "eatc:cbtest-reopen"

	cfg := newTestSharedBreakerCfg()
	cfg.FailureThreshold = 1
	cfg.Cooldown = 20 * time.Millisecond
	replicaA := newSharedBreaker(client, prefix, cfg, newTestSharedLogger())
	replicaB := newSharedBreaker(client, prefix, cfg, newTestSharedLogger())

	if !replicaA.record(ctx, "upstream-a", true) {
		t.Fatalf("达到阈值应报告跃迁")
	}
	time.Sleep(40 * time.Millisecond)

	if !replicaA.tryAcquire(ctx, "upstream-a") {
		t.Fatalf("冷却结束后副本 A 应抢到探测名额")
	}
	// 探测失败：应报告重新熔断的跃迁。
	if !replicaA.record(ctx, "upstream-a", true) {
		t.Fatalf("半开期探测失败应报告重新熔断跃迁")
	}
	// 副本 B 必须同步回到熔断态。
	if !replicaB.isOpen(ctx, "upstream-a") {
		t.Errorf("探测失败后副本 B 应回到熔断态")
	}
	if replicaB.tryAcquire(ctx, "upstream-a") {
		t.Errorf("探测失败后副本 B 的探测请求应被拒绝")
	}
}

// newTestSharedRedisClient 创建连到测试 Redis 的客户端，并清理测试键。
//
// 参数说明：
//   - t: 测试上下文
//   - prefixes: 本用例使用的 key 前缀列表，
//     每个前缀的 "<prefix>:state" 会在测试开始前与结束后被删除——
//     状态必须幂等，否则上一轮运行残留的熔断态会让本轮断言全部错乱。
//
// 异常情况：
//   - Redis 不可达：跳过测试（这些用例验证的是 Lua 状态机的跨副本语义，
//     替身模拟不了，必须有真实 Redis；CI 的无外部服务档会跳过它们）。
func newTestSharedRedisClient(t *testing.T, prefixes ...string) *redisx.Client {
	t.Helper()

	addr := os.Getenv("EATC_TEST_REDIS")
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	client, err := redisx.NewClient(redisx.Options{
		Addrs: []string{addr},
		DB:    15, // 用独立的 DB，避免污染开发库
	})
	if err != nil {
		t.Skipf("跨副本熔断器用例需要真实 Redis，当前不可达: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
	})

	// 测试前后各清理一次：前置清理防上一轮残留，后置清理防污染下一轮。
	cleanupKeys := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, prefix := range prefixes {
			_ = client.Del(ctx, prefix+":state").Err()
		}
	}
	cleanupKeys()
	t.Cleanup(cleanupKeys)
	return client
}
