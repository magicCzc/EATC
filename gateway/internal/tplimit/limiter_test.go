package tplimit

// tplimit 集成测试：必须连真实 Redis。
//
// 说明：与 quota 包测试同理，用 mock 替身测不出 Lua 脚本的
// 原子性与滑窗语义（出窗释放、幂等结算），必须真实执行。
// Redis 地址通过 EATC_TEST_REDIS 覆盖，默认 127.0.0.1:6379 DB 15。

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/redisx"
)

// newTestLimiter 创建连测试 Redis 的限流器。
//
// 参数说明：
//   - t: 测试上下文
//   - tpm: TPM 上限（0 不限）
//   - rpm: RPM 上限（0 不限）
//
// 返回说明：
//   - *Limiter: 限流器实例（已下发一条测试规则）
func newTestLimiter(t *testing.T, tpm, rpm int) *Limiter {
	t.Helper()

	addr := os.Getenv("EATC_TEST_REDIS")
	if addr == "" {
		addr = "127.0.0.1:6379"
	}

	client, err := redisx.NewClient(redisx.Options{
		Addrs: []string{addr},
		DB:    15,
	})
	if err != nil {
		t.Fatalf("连接测试 Redis 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
	})

	l := New(Options{
		Client:    client,
		KeyPrefix: "eatc:tl:test",
		WindowSec: 60,
		FailOpen:  false,
		Log:       nil,
	})
	// 清理本次测试键。
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, err := client.Keys(ctx, "eatc:tl:test:*").Result()
		if err == nil && len(keys) > 0 {
			_ = client.Del(ctx, keys...).Err()
		}
	})

	l.ApplyRules(&PolicyRuleset{
		Revision: "test",
		Rules: []PolicyRule{
			{
				Consumer:  "auth:testkey",
				Namespace: "1",
				Limits: []PolicyLimit{
					{Subject: "application:9", TPMLimit: tpm, RPMLimit: rpm},
				},
			},
		},
	})
	return l
}

// TestCheckAndSettleTPM 验证 TPM 窗口：放行→结算→超限拒绝。
func TestCheckAndSettleTPM(t *testing.T) {
	// TPM 上限 1000，RPM 不限。
	l := newTestLimiter(t, 1000, 0)
	ctx := context.Background()

	// 第一次请求：预估 400，放行。
	r := l.Check(ctx, "auth:testkey", "gpt-x", "chat", "req-1", 400)
	if !r.Allowed {
		t.Fatalf("第一次请求应放行: %+v", r)
	}
	// 结算真实 usage 300：窗口内已有 300。
	if err := l.Settle(ctx, "auth:testkey", "gpt-x", "chat", "req-1", 300); err != nil {
		t.Fatalf("结算失败: %v", err)
	}

	// 第二次请求：预估 400，放行（300+400=700 < 1000）。
	r = l.Check(ctx, "auth:testkey", "gpt-x", "chat", "req-2", 400)
	if !r.Allowed {
		t.Fatalf("第二次请求应放行: %+v", r)
	}
	// 结算真实 usage 400：累计 700。
	if err := l.Settle(ctx, "auth:testkey", "gpt-x", "chat", "req-2", 400); err != nil {
		t.Fatalf("结算失败: %v", err)
	}

	// 第三次请求：预估 400，拒绝（700+400=1100 > 1000），
	// IMPORTANT: 窗口里是真实结算量 700，不是预估累计 800。
	r = l.Check(ctx, "auth:testkey", "gpt-x", "chat", "req-3", 400)
	if r.Allowed {
		t.Fatal("第三次请求应被拒绝")
	}
	if r.Reason != "tpm_exceeded" {
		t.Fatalf("拒绝原因应为 tpm_exceeded, got %s", r.Reason)
	}
	if r.RetryAfterMS <= 0 {
		t.Fatalf("RetryAfterMS 应为正数, got %d", r.RetryAfterMS)
	}
}

// TestSettleIdempotent 验证结算幂等：同一请求重复结算不重复累计。
func TestSettleIdempotent(t *testing.T) {
	l := newTestLimiter(t, 100, 0)
	ctx := context.Background()

	if !l.Check(ctx, "auth:testkey", "m", "chat", "req-1", 0).Allowed {
		t.Fatal("应放行")
	}
	// 同一请求结算两次，各 80：窗口累计应仍是 80 而非 160。
	_ = l.Settle(ctx, "auth:testkey", "m", "chat", "req-1", 80)
	_ = l.Settle(ctx, "auth:testkey", "m", "chat", "req-1", 80)

	// 再来 40 应超限（80+40=120 > 100）；若重复累计成 160 也超限，
	// 但再来 10 应放行（80+10=90）才证明没重复累计。
	if r := l.Check(ctx, "auth:testkey", "m", "chat", "req-2", 10); !r.Allowed {
		t.Fatalf("幂等结算后 90 < 100 应放行: %+v", r)
	}
}

// TestRPMWindow 验证 RPM 窗口按请求次数限制。
func TestRPMWindow(t *testing.T) {
	l := newTestLimiter(t, 0, 2) // RPM=2，TPM 不限
	ctx := context.Background()

	for i := 1; i <= 2; i++ {
		r := l.Check(ctx, "auth:testkey", "m", "chat", fmt.Sprintf("req-%d", i), 0)
		if !r.Allowed {
			t.Fatalf("第 %d 次请求应放行: %+v", i, r)
		}
		if err := l.Settle(ctx, "auth:testkey", "m", "chat", fmt.Sprintf("req-%d", i), 0); err != nil {
			t.Fatalf("结算失败: %v", err)
		}
	}
	// 第 3 次应拒绝（RPM=2 已用满）。
	r := l.Check(ctx, "auth:testkey", "m", "chat", "req-3", 0)
	if r.Allowed || r.Reason != "rpm_exceeded" {
		t.Fatalf("第 3 次请求应因 rpm_exceeded 拒绝: %+v", r)
	}
}

// TestDenyPolicy 验证 deny 规则直接拒绝。
func TestDenyPolicy(t *testing.T) {
	l := newTestLimiter(t, 0, 0)
	l.ApplyRules(&PolicyRuleset{
		Rules: []PolicyRule{
			{
				Consumer:  "auth:testkey",
				Namespace: "1",
				Limits: []PolicyLimit{
					{Subject: "application:9", ModelSlug: "bad-model", Deny: true},
				},
			},
		},
	})

	r := l.Check(context.Background(), "auth:testkey", "bad-model", "chat", "req-1", 0)
	if r.Allowed || r.Reason != "deny_policy" || r.DenyModel != "bad-model" {
		t.Fatalf("deny 模型应拒绝: %+v", r)
	}
	// 其它模型不受影响。
	if r := l.Check(context.Background(), "auth:testkey", "good-model", "chat", "req-2", 0); !r.Allowed {
		t.Fatalf("非 deny 模型应放行: %+v", r)
	}
}

// TestDenyPrecedesWindowLimit 回归测试：deny 终态必须先于窗口检查。
//
// 背景：规则集是组织链限制列表（通配 allow + 精确 deny）。
// 曾出现的缺陷：按列表顺序边扫边查窗口，通配 allow 的 RPM 窗口满时
// 请求先拿到 429，永远轮不到 deny 规则——语义退化。
// 正确语义：deny 命中无论窗口状态一律 403。
func TestDenyPrecedesWindowLimit(t *testing.T) {
	l := newTestLimiter(t, 0, 0)
	l.ApplyRules(&PolicyRuleset{
		Rules: []PolicyRule{
			{
				Consumer:  "auth:testkey",
				Namespace: "1",
				// 第 1 条：通配 allow（RPM=1，窗口即刻满）；
				// 第 2 条：对 bad-model 精确 deny。
				Limits: []PolicyLimit{
					{Subject: "application:9", RPMLimit: 1},
					{Subject: "application:9", ModelSlug: "bad-model", Deny: true},
				},
			},
		},
	})
	ctx := context.Background()

	// 先用掉通配窗口唯一的名额（good-model 结算入窗）。
	if r := l.Check(ctx, "auth:testkey", "good-model", "chat", "req-ok", 0); !r.Allowed {
		t.Fatalf("首次请求应放行: %+v", r)
	}
	if err := l.Settle(ctx, "auth:testkey", "good-model", "chat", "req-ok", 10); err != nil {
		t.Fatalf("结算失败: %v", err)
	}

	// bad-model 请求：窗口已满，但 deny 是终态，必须 403 而非 429。
	r := l.Check(ctx, "auth:testkey", "bad-model", "chat", "req-deny", 0)
	if r.Allowed || r.Reason != "deny_policy" {
		t.Fatalf("窗口满时 deny 仍应优先拒绝(deny_policy): %+v", r)
	}
}

// TestWildcardAndExact 验证通配与精确规则的优先级。
func TestWildcardAndExact(t *testing.T) {
	l := newTestLimiter(t, 0, 0)
	l.ApplyRules(&PolicyRuleset{
		Rules: []PolicyRule{
			{
				Consumer:  "auth:testkey",
				Namespace: "1",
				// 组织链两层：租户通配 TPM 500，应用对 gpt-x 精确 TPM 100。
				Limits: []PolicyLimit{
					{Subject: "tenant:1", TPMLimit: 500},
					{Subject: "application:9", ModelSlug: "gpt-x", TPMLimit: 100},
				},
			},
		},
	})
	ctx := context.Background()

	// gpt-x 走精确规则（100）+ 租户通配（500），两道都查。
	if !l.Check(ctx, "auth:testkey", "gpt-x", "chat", "r1", 50).Allowed {
		t.Fatal("应放行")
	}
	_ = l.Settle(ctx, "auth:testkey", "gpt-x", "chat", "r1", 60)
	// 精确维度已 60/100；再预估 50 应被精确维度拒绝（60+50=110>100）。
	if r := l.Check(ctx, "auth:testkey", "gpt-x", "chat", "r2", 50); r.Allowed {
		t.Fatal("精确维度应拒绝")
	}
	// 其它模型只走租户通配维度（0/500），放行。
	if !l.Check(ctx, "auth:testkey", "other-model", "chat", "r3", 100).Allowed {
		t.Fatal("通配维度应放行")
	}
}

// TestNoRulePassAll 验证无规则 consumer 全放行。
func TestNoRulePassAll(t *testing.T) {
	l := newTestLimiter(t, 100, 1)
	// unknown consumer 不在规则里。
	for i := 0; i < 5; i++ {
		if r := l.Check(context.Background(), "auth:unknown", "m", "chat", "r", 0); !r.Allowed {
			t.Fatalf("无规则 consumer 应放行: %+v", r)
		}
	}
}
