package authn

// 本文件测试凭证目录表与入口校验器的核心判定语义。
//
// 覆盖的不变量：
//   - 目录整体替换，吊销的凭证会从表里消失；
//   - 未加载过目录时按 fail-close 拒绝、fail-open 放行；
//   - 凭证在清单内才放行；
//   - 已过期的凭证即使在清单里也要拒绝；
//   - key: 前缀（X-Api-Key 口径）不参与目录匹配。

import (
	"testing"
	"time"
)

// TestTableApplyReplaces 验证目录是整体替换而非增量合并。
//
// 说明：
//
//	吊销凭证后控制面下发的清单里不再有它，
//	网关必须同步从表中移除——若做增量合并会残留已吊销凭证。
func TestTableApplyReplaces(t *testing.T) {
	table := NewTable()

	table.Apply(&Catalog{
		Revision: "v1",
		Entries: []Entry{
			{Consumer: "auth:aaa", TenantID: 1},
			{Consumer: "auth:bbb", TenantID: 1},
		},
	})
	if table.Size() != 2 {
		t.Fatalf("目录数量不对：期望 2，实际 %d", table.Size())
	}

	// 第二份清单里只有 aaa——bbb 相当于被吊销了。
	table.Apply(&Catalog{
		Revision: "v2",
		Entries: []Entry{
			{Consumer: "auth:aaa", TenantID: 1},
		},
	})
	if table.Size() != 1 {
		t.Fatalf("目录未整体替换，数量仍为 %d", table.Size())
	}
	if _, ok := table.Lookup("auth:bbb"); ok {
		t.Error("已吊销的凭证仍留在目录中")
	}
	if table.Revision() != "v2" {
		t.Errorf("版本号不对：期望 v2，实际 %s", table.Revision())
	}
}

// TestTableSkipsEmptyConsumer 验证空 consumer 记录被忽略。
func TestTableSkipsEmptyConsumer(t *testing.T) {
	table := NewTable()
	table.Apply(&Catalog{
		Entries: []Entry{
			{Consumer: ""},
			{Consumer: "auth:aaa"},
		},
	})
	if table.Size() != 1 {
		t.Errorf("空 consumer 应被忽略，实际数量 %d", table.Size())
	}
}

// TestVerifyMissingCredential 验证未携带凭证被拒绝。
func TestVerifyMissingCredential(t *testing.T) {
	table := NewTable()
	table.Apply(&Catalog{Entries: []Entry{{Consumer: "auth:aaa"}}})

	v := NewVerifier(table, false)
	res := v.Verify("ip:127.0.0.1", false)
	if res.Allowed {
		t.Error("未携带凭证的请求不应放行")
	}
	if res.Reason != "missing_credential" {
		t.Errorf("拒绝原因不对：期望 missing_credential，实际 %s", res.Reason)
	}
}

// TestVerifyCatalogNotLoadedFailClose 验证目录未加载过时默认拒绝。
//
// 说明：
//
//	这是最关键的一条安全不变量：无法校验时不能放行。
func TestVerifyCatalogNotLoadedFailClose(t *testing.T) {
	table := NewTable()
	v := NewVerifier(table, false)

	res := v.Verify("auth:aaa", true)
	if res.Allowed {
		t.Error("目录未加载时不应放行（fail-close 被破坏）")
	}
	if res.Reason != "catalog_unavailable" {
		t.Errorf("拒绝原因不对：期望 catalog_unavailable，实际 %s", res.Reason)
	}
}

// TestVerifyCatalogNotLoadedFailOpen 验证 fail-open 时目录未加载放行。
func TestVerifyCatalogNotLoadedFailOpen(t *testing.T) {
	table := NewTable()
	v := NewVerifier(table, true)

	res := v.Verify("auth:aaa", true)
	if !res.Allowed {
		t.Error("fail-open 模式下目录未加载应放行")
	}
}

// TestVerifyEmptyCatalogRejects 验证「加载过但清单为空」时全部拒绝。
//
// 说明：
//
//	这与「从未加载」是两种不同的状态：
//	前者说明控制面确实没有生效凭证，拒绝全部是正确的；
//	后者说明控制面不可达，行为由 fail-open 开关决定。
func TestVerifyEmptyCatalogRejects(t *testing.T) {
	table := NewTable()
	table.Apply(&Catalog{Entries: []Entry{}})

	v := NewVerifier(table, true) // 即使 fail-open 也应拒绝
	res := v.Verify("auth:aaa", true)
	if res.Allowed {
		t.Error("清单为空时不应放行")
	}
	if res.Reason != "invalid_credential" {
		t.Errorf("拒绝原因不对：期望 invalid_credential，实际 %s", res.Reason)
	}
}

// TestVerifyValidCredential 验证有效凭证放行。
func TestVerifyValidCredential(t *testing.T) {
	table := NewTable()
	table.Apply(&Catalog{
		Entries: []Entry{
			{Consumer: "auth:aaa", TenantID: 7, ApplicationID: 9},
		},
	})

	v := NewVerifier(table, false)
	res := v.Verify("auth:aaa", true)
	if !res.Allowed {
		t.Fatalf("有效凭证被拒绝：reason=%s", res.Reason)
	}
	if res.Entry.TenantID != 7 || res.Entry.ApplicationID != 9 {
		t.Errorf("命中的凭证信息不对：%+v", res.Entry)
	}
}

// TestVerifyInvalidCredential 验证清单外的凭证被拒绝。
func TestVerifyInvalidCredential(t *testing.T) {
	table := NewTable()
	table.Apply(&Catalog{Entries: []Entry{{Consumer: "auth:aaa"}}})

	v := NewVerifier(table, false)
	res := v.Verify("auth:zzz", true)
	if res.Allowed {
		t.Error("清单外的凭证不应放行")
	}
	if res.Reason != "invalid_credential" {
		t.Errorf("拒绝原因不对：期望 invalid_credential，实际 %s", res.Reason)
	}
}

// TestVerifyKeyPrefixRejected 验证 key: 前缀不参与目录匹配。
//
// 说明：
//
//	控制面按 "Bearer " + 明文 计算哈希，
//	X-Api-Key 头的哈希口径与之不同，不能混用同一张表。
func TestVerifyKeyPrefixRejected(t *testing.T) {
	table := NewTable()
	table.Apply(&Catalog{Entries: []Entry{{Consumer: "auth:aaa"}}})

	v := NewVerifier(table, false)
	res := v.Verify("key:aaa", true)
	if res.Allowed {
		t.Error("key: 前缀不应通过 auth: 目录校验")
	}
	if res.Reason != "invalid_credential" {
		t.Errorf("拒绝原因不对：期望 invalid_credential，实际 %s", res.Reason)
	}
}

// TestVerifyExpiredCredential 验证过期凭证被拒绝。
//
// 说明：
//
//	目录是周期拉取的，凭证可能在拉取之后、请求到达之前过期。
//	这里再判一次，避免放过这个窗口内的过期凭证。
func TestVerifyExpiredCredential(t *testing.T) {
	past := time.Now().Add(-time.Minute)
	table := NewTable()
	table.Apply(&Catalog{
		Entries: []Entry{
			{Consumer: "auth:aaa", ExpiresAt: &past},
			{Consumer: "auth:bbb"},
		},
	})

	v := NewVerifier(table, false)

	res := v.Verify("auth:aaa", true)
	if res.Allowed {
		t.Error("已过期凭证不应放行")
	}

	res = v.Verify("auth:bbb", true)
	if !res.Allowed {
		t.Errorf("未设过期时间的凭证应放行：reason=%s", res.Reason)
	}
}
