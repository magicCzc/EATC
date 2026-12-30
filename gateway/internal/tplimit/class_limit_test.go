package tplimit

// 本文件验证「限流的端点类别维度」。
//
// 覆盖三组语义：
//  1. 类别独立分桶：图像端点的额度与对话端点的额度互不干扰；
//  2. 类别匹配：规则声明的类别不匹配时不适用；
//  3. 向后兼容：无类别规则的 Redis 键与本能力上线前完全一致。
//
// 说明：
//
//	第 1、2 组需要真实 Redis（限流器走 Lua 脚本做窗口判定）；
//	第 3 组是纯字符串拼装，不需要 Redis。

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/redisx"
)

// newClassLimiter 创建一个带类别规则的限流器。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - limits: [[]PolicyLimit] 下发的限制列表
//
// 返回说明：
//   - [*Limiter] 限流器实例
func newClassLimiter(t *testing.T, limits []PolicyLimit) *Limiter {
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
		KeyPrefix: "eatc:tl:classtest",
		WindowSec: 60,
		FailOpen:  false,
		Log:       nil,
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, err := client.Keys(ctx, "eatc:tl:classtest:*").Result()
		if err == nil && len(keys) > 0 {
			_ = client.Del(ctx, keys...).Err()
		}
	})

	l.ApplyRules(&PolicyRuleset{
		Revision: "class-test",
		Rules: []PolicyRule{
			{
				Consumer:  "auth:testkey",
				Namespace: "1",
				Limits:    limits,
			},
		},
	})
	return l
}

// TestClassDimension_独立分桶 验证图像端点与对话端点的额度互不干扰。
//
// 说明：
//
//	这是本能力的核心价值：
//	「图像 10 RPM」与「对话 100 RPM」必须是两个独立的桶。
//	若共用一个桶，一次批量出图就能把对话业务的额度吃光。
func TestClassDimension_独立分桶(t *testing.T) {
	l := newClassLimiter(t, []PolicyLimit{
		{Subject: "application:9", EndpointClass: "image", RPMLimit: 2},
		{Subject: "application:9", EndpointClass: "chat", RPMLimit: 100},
	})
	ctx := context.Background()

	// 用掉图像端点的 2 个名额。
	for i := 1; i <= 2; i++ {
		r := l.Check(ctx, "auth:testkey", "m", "image",
			imageReqID(i), 0)
		if !r.Allowed {
			t.Fatalf("图像第 %d 次请求应放行: %+v", i, r)
		}
		if err := l.Settle(ctx, "auth:testkey", "m", "image",
			imageReqID(i), 0); err != nil {
			t.Fatalf("图像结算失败: %v", err)
		}
	}

	// 图像第 3 次应被拒绝（图像桶已满）。
	r := l.Check(ctx, "auth:testkey", "m", "image", "image-3", 0)
	if r.Allowed || r.Reason != "rpm_exceeded" {
		t.Fatalf("图像第 3 次应因 rpm_exceeded 拒绝: %+v", r)
	}

	// 关键断言：对话端点的桶完全独立，不受图像用量影响。
	r = l.Check(ctx, "auth:testkey", "m", "chat", "chat-1", 0)
	if !r.Allowed {
		t.Fatalf("对话请求不应受图像桶影响: %+v", r)
	}
}

// TestClassDimension_类别不匹配不适用 验证规则只作用于声明的类别。
//
// 说明：
//
//	「图像 10 RPM」的规则不该拦对话请求，
//	否则用户会看到「明明在聊天却被限流」这种无法理解的报错。
func TestClassDimension_类别不匹配不适用(t *testing.T) {
	l := newClassLimiter(t, []PolicyLimit{
		{Subject: "application:9", EndpointClass: "image", RPMLimit: 1},
	})
	ctx := context.Background()

	// 对话请求完全不匹配图像规则，应放行（且不计数）。
	for i := 1; i <= 5; i++ {
		r := l.Check(ctx, "auth:testkey", "m", "chat", chatReqID(i), 0)
		if !r.Allowed {
			t.Fatalf("对话第 %d 次请求应放行: %+v", i, r)
		}
	}
}

// TestClassDimension_通配规则覆盖全部类别 验证空类别规则对所有类别生效。
//
// 说明：
//
//	空类别 = 通配，与 model_slug 的空串约定一致。
//	存量规则不改任何东西就继续对全部端点生效。
func TestClassDimension_通配规则覆盖全部类别(t *testing.T) {
	l := newClassLimiter(t, []PolicyLimit{
		{Subject: "application:9", RPMLimit: 1},
	})
	ctx := context.Background()

	// 任意类别都消耗同一个通配桶。
	r := l.Check(ctx, "auth:testkey", "m", "chat", "w-1", 0)
	if !r.Allowed {
		t.Fatalf("首次请求应放行: %+v", r)
	}
	if err := l.Settle(ctx, "auth:testkey", "m", "chat", "w-1", 0); err != nil {
		t.Fatalf("结算失败: %v", err)
	}

	// 换个类别，同一个桶已满 → 拒绝。
	r = l.Check(ctx, "auth:testkey", "m", "image", "w-2", 0)
	if r.Allowed || r.Reason != "rpm_exceeded" {
		t.Fatalf("通配桶跨类别共享，应拒绝: %+v", r)
	}
}

// TestClassDimension_Deny按类别拒绝 验证 deny 规则能按类别生效。
//
// 说明：
//
//	「禁止该凭证调用图像生成端点」是最常见的成本防护诉求。
//	只按模型名禁用禁不住多厂商的绘图模型，
//	按类别禁用才能一次覆盖。
func TestClassDimension_Deny按类别拒绝(t *testing.T) {
	l := newClassLimiter(t, []PolicyLimit{
		{Subject: "application:9", EndpointClass: "image", Deny: true},
	})
	ctx := context.Background()

	// 图像端点被拒。
	r := l.Check(ctx, "auth:testkey", "any-model", "image", "d-1", 0)
	if r.Allowed || r.Reason != "deny_policy" {
		t.Fatalf("图像端点应被 deny 拒绝: %+v", r)
	}

	// 对话端点放行。
	r = l.Check(ctx, "auth:testkey", "any-model", "chat", "d-2", 0)
	if !r.Allowed {
		t.Fatalf("对话端点不应被图像 deny 规则影响: %+v", r)
	}
}

// TestClassDimension_键格式向后兼容 验证无类别规则的键格式未变。
//
// 说明：
//
//	这是整个设计能安全上线的前提：
//
//	存量规则的 Redis 键必须与本能力上线前**逐字节相同**，
//	否则：
//	  - 存量 key 立刻失效，限流窗口从零开始，
//	    发布瞬间会出现「限流失效」的空窗期；
//	  - 且限流脚本没有 TTL，旧 key 会永久残留占用 Redis 内存。
//
//	所以「无类别规则沿用旧格式」不是可选优化，是硬约束。
func TestClassDimension_键格式向后兼容(t *testing.T) {
	// 无类别：应与旧格式逐字节相同。
	got := dimensionOf("application:9", "gpt-x", "").key()
	const want = "application_3A9:gpt-x"
	if got != want {
		t.Fatalf("无类别维度键 = %q，期望 %q（必须与本能力上线前一致）",
			got, want)
	}

	// 有类别：主体段之后追加类别段。
	got = dimensionOf("application:9", "gpt-x", "image").key()
	const wantClass = "application_3A9:gpt-x:image"
	if got != wantClass {
		t.Fatalf("带类别维度键 = %q，期望 %q", got, wantClass)
	}
}

// TestClassDimension_空类别不产出类别段 验证类别段的可选性。
//
// 说明：
//
//	若空类别也产出一个段（如 "*"），
//	键格式就会从两段变三段，
//	存量 key 全部失效——正是上面那条测试要防的事。
func TestClassDimension_空类别不产出类别段(t *testing.T) {
	withClass := dimensionOf("application:9", "gpt-x", "image").key()
	withoutClass := dimensionOf("application:9", "gpt-x", "").key()

	if strings.Count(withClass, ":") != strings.Count(withoutClass, ":")+1 {
		t.Fatalf("带类别键应恰好多一段: %q vs %q", withClass, withoutClass)
	}
	// 通配模型段用星号，类别段不用——
	// 类别段省略而非写 "*"，是这个设计的要点。
	if strings.Contains(withoutClass, "*") {
		t.Fatalf("无类别维度不应出现通配符: %q", withoutClass)
	}
}

// imageReqID 构造图像端点的请求 ID。
//
// 参数说明：
//   - n: [int] 序号
//
// 返回说明：
//   - [string] 请求 ID
func imageReqID(n int) string {
	return "image-" + string(rune('0'+n))
}

// chatReqID 构造对话端点的请求 ID。
//
// 参数说明：
//   - n: [int] 序号
//
// 返回说明：
//   - [string] 请求 ID
func chatReqID(n int) string {
	return "chat-" + string(rune('0'+n))
}
