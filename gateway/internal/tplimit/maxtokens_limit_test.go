package tplimit

// 本文件验证「单请求输出 Token 上限」的生效值计算。
//
// 说明：MaxTokensLimit 只读规则快照，不触碰 Redis，
// 因此可以脱离真实 Redis 单测（与 limiter_test.go 的集成测试互补）。

import (
	"testing"
)

// newSnapshotLimiter 创建一个只含规则快照的限流器。
//
// 参数说明：
//   - rules: [*PolicyRuleset] 下发的规则集
//
// 返回说明：
//   - [*Limiter] 限流器实例
func newSnapshotLimiter(rules *PolicyRuleset) *Limiter {
	l := New(Options{KeyPrefix: "eatc:tl:unit"})
	l.ApplyRules(rules)
	return l
}

// TestMaxTokensLimitTakesSmallest 验证生效上限取组织链上的最小非零值。
func TestMaxTokensLimitTakesSmallest(t *testing.T) {
	l := newSnapshotLimiter(&PolicyRuleset{
		Revision: "test",
		Rules: []PolicyRule{
			{
				Consumer: "auth:testkey",
				Limits: []PolicyLimit{
					{Subject: "organization:1", MaxTokens: 8000},
					{Subject: "application:9", MaxTokens: 2000},
				},
			},
		},
	})

	limit, shadow := l.MaxTokensLimit("auth:testkey", "gpt-x", "chat")
	if limit != 2000 {
		t.Errorf("生效上限期望取最小值 2000，实际 %d", limit)
	}
	if shadow {
		t.Errorf("非影子规则不应返回 shadow=true")
	}
}

// TestMaxTokensLimitSkipsUnmatchedModel 验证模型不匹配的规则不参与取小。
func TestMaxTokensLimitSkipsUnmatchedModel(t *testing.T) {
	l := newSnapshotLimiter(&PolicyRuleset{
		Revision: "test",
		Rules: []PolicyRule{
			{
				Consumer: "auth:testkey",
				Limits: []PolicyLimit{
					{Subject: "application:9", ModelSlug: "other-model", MaxTokens: 100},
					{Subject: "application:10", MaxTokens: 4096},
				},
			},
		},
	})

	limit, _ := l.MaxTokensLimit("auth:testkey", "gpt-x", "chat")
	if limit != 4096 {
		t.Errorf("生效上限期望 4096（跳过模型不匹配规则），实际 %d", limit)
	}
}

// TestMaxTokensLimitZeroMeansUnlimited 验证 0 表示不限。
func TestMaxTokensLimitZeroMeansUnlimited(t *testing.T) {
	l := newSnapshotLimiter(&PolicyRuleset{
		Revision: "test",
		Rules: []PolicyRule{
			{
				Consumer: "auth:testkey",
				Limits: []PolicyLimit{
					{Subject: "application:9", MaxTokens: 0},
				},
			},
		},
	})

	limit, _ := l.MaxTokensLimit("auth:testkey", "gpt-x", "chat")
	if limit != 0 {
		t.Errorf("上限为 0 时应返回 0（不限），实际 %d", limit)
	}
}

// TestMaxTokensLimitUnknownConsumer 验证未知消费方返回不限。
func TestMaxTokensLimitUnknownConsumer(t *testing.T) {
	l := newSnapshotLimiter(&PolicyRuleset{
		Revision: "test",
		Rules: []PolicyRule{
			{
				Consumer: "auth:testkey",
				Limits: []PolicyLimit{
					{Subject: "application:9", MaxTokens: 2000},
				},
			},
		},
	})

	limit, _ := l.MaxTokensLimit("auth:unknown", "gpt-x", "chat")
	if limit != 0 {
		t.Errorf("未知消费方应返回 0（不限），实际 %d", limit)
	}
}

// TestMaxTokensLimitReportsShadow 验证影子规则被正确标记。
func TestMaxTokensLimitReportsShadow(t *testing.T) {
	l := newSnapshotLimiter(&PolicyRuleset{
		Revision: "test",
		Rules: []PolicyRule{
			{
				Consumer: "auth:testkey",
				Limits: []PolicyLimit{
					{Subject: "application:9", MaxTokens: 2000, Shadow: true},
				},
			},
		},
	})

	limit, shadow := l.MaxTokensLimit("auth:testkey", "gpt-x", "chat")
	if limit != 2000 {
		t.Errorf("生效上限期望 2000，实际 %d", limit)
	}
	if !shadow {
		t.Errorf("影子规则应返回 shadow=true")
	}
}

// TestMaxTokensLimitSkipsDenyRule 验证 deny 规则不携带输出上限。
func TestMaxTokensLimitSkipsDenyRule(t *testing.T) {
	l := newSnapshotLimiter(&PolicyRuleset{
		Revision: "test",
		Rules: []PolicyRule{
			{
				Consumer: "auth:testkey",
				Limits: []PolicyLimit{
					{Subject: "application:9", Deny: true, MaxTokens: 100},
				},
			},
		},
	})

	limit, _ := l.MaxTokensLimit("auth:testkey", "gpt-x", "chat")
	if limit != 0 {
		t.Errorf("deny 规则不应贡献输出上限，实际 %d", limit)
	}
}
