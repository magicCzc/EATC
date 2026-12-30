package store

// 本文件验证限流策略规则集的合并逻辑与端点类别维度。
//
// 覆盖三组语义：
//  1. 分组：同主体同模型但类别不同的规则必须分成独立条目；
//  2. 合并：同组内取最小非零值，deny 为终态；
//  3. 类别归一化：非法类别必须被拒绝，不能被静默兜底成通配。
//
// 说明：
//
//	buildPolicyLimitIndex 是纯函数，不触碰数据库，
//	因此可以脱离真实 PostgreSQL 单测。

import "testing"

// TestBuildPolicyLimitIndex_不同类别独立成条 验证类别参与分组。
//
// 说明：
//
//	这是本能力的核心断言：
//	「对话 60 RPM」与「图像 10 RPM」是两条独立的限制，
//	不能被合并成一条（取小后变成「两类共用 10 RPM」，
//	图像的额度反过来把对话业务卡死）。
func TestBuildPolicyLimitIndex_不同类别独立成条(t *testing.T) {
	rules := []PolicyRule{
		{SubjectType: "application", SubjectID: 9,
			Effect: "allow", ModelSlug: "gpt-x", EndpointClass: "chat",
			RPMLimit: 60, TPMLimit: 1000},
		{SubjectType: "application", SubjectID: 9,
			Effect: "allow", ModelSlug: "gpt-x", EndpointClass: "image",
			RPMLimit: 10, TPMLimit: 500},
	}

	idx := buildPolicyLimitIndex(rules)
	key := "application:9"
	limits := idx[key]
	if len(limits) != 2 {
		t.Fatalf("同主体同模型不同类别应产生 2 条限制，实际 %d 条: %+v",
			len(limits), limits)
	}

	// 逐条核对：类别与限额必须对得上，不能串位。
	got := map[string]DataplanePolicyLimit{}
	for _, lim := range limits {
		got[lim.EndpointClass] = lim
	}
	chat, ok := got["chat"]
	if !ok {
		t.Fatalf("缺少 chat 类别的限制: %+v", limits)
	}
	if chat.RPMLimit != 60 || chat.TPMLimit != 1000 {
		t.Fatalf("chat 限额 = rpm %d / tpm %d，期望 60 / 1000",
			chat.RPMLimit, chat.TPMLimit)
	}
	image, ok := got["image"]
	if !ok {
		t.Fatalf("缺少 image 类别的限制: %+v", limits)
	}
	if image.RPMLimit != 10 || image.TPMLimit != 500 {
		t.Fatalf("image 限额 = rpm %d / tpm %d，期望 10 / 500",
			image.RPMLimit, image.TPMLimit)
	}
}

// TestBuildPolicyLimitIndex_同类规则仍取最小 验证类别维度未破坏原有取小语义。
//
// 说明：
//
//	同主体同模型同类别的多条规则仍应合并取最小非零值。
func TestBuildPolicyLimitIndex_同类规则仍取最小(t *testing.T) {
	rules := []PolicyRule{
		{SubjectType: "application", SubjectID: 9,
			Effect: "allow", ModelSlug: "gpt-x", EndpointClass: "chat",
			RPMLimit: 60},
		{SubjectType: "application", SubjectID: 9,
			Effect: "allow", ModelSlug: "gpt-x", EndpointClass: "chat",
			RPMLimit: 30},
	}

	idx := buildPolicyLimitIndex(rules)
	limits := idx["application:9"]
	if len(limits) != 1 {
		t.Fatalf("同类别规则应合并为 1 条，实际 %d 条: %+v", len(limits), limits)
	}
	if limits[0].RPMLimit != 30 {
		t.Fatalf("合并后 RPM = %d，期望取最小值 30", limits[0].RPMLimit)
	}
	if limits[0].EndpointClass != "chat" {
		t.Fatalf("合并后类别 = %q，期望 %q", limits[0].EndpointClass, "chat")
	}
}

// TestBuildPolicyLimitIndex_空类别与有类别不合并 验证通配与精确是两条独立限制。
//
// 说明：
//
//	「全部类别 100 RPM」与「图像 10 RPM」必须并存：
//	前者管总量，后者管单类，两条同时检查。
func TestBuildPolicyLimitIndex_空类别与有类别不合并(t *testing.T) {
	rules := []PolicyRule{
		{SubjectType: "application", SubjectID: 9,
			Effect: "allow", ModelSlug: "gpt-x", EndpointClass: "",
			RPMLimit: 100},
		{SubjectType: "application", SubjectID: 9,
			Effect: "allow", ModelSlug: "gpt-x", EndpointClass: "image",
			RPMLimit: 10},
	}

	idx := buildPolicyLimitIndex(rules)
	limits := idx["application:9"]
	if len(limits) != 2 {
		t.Fatalf("通配与精确类别应产生 2 条限制，实际 %d 条: %+v",
			len(limits), limits)
	}

	classes := map[string]bool{}
	for _, lim := range limits {
		classes[lim.EndpointClass] = true
	}
	if !classes[""] || !classes["image"] {
		t.Fatalf("应同时存在空类别与 image 类别的限制: %+v", limits)
	}
}

// TestBuildPolicyLimitIndex_Deny保留类别 验证 deny 规则下发时携带类别。
//
// 说明：
//
//	deny 不带类别就会变成「禁止该模型的所有端点」，
//	「禁止调用图像端点」的意图完全表达不出来。
func TestBuildPolicyLimitIndex_Deny保留类别(t *testing.T) {
	rules := []PolicyRule{
		{SubjectType: "application", SubjectID: 9,
			Effect: "deny", ModelSlug: "", EndpointClass: "image"},
	}

	idx := buildPolicyLimitIndex(rules)
	limits := idx["application:9"]
	if len(limits) != 1 {
		t.Fatalf("应产生 1 条限制，实际 %d 条: %+v", len(limits), limits)
	}
	if !limits[0].Deny {
		t.Fatal("应下发为 deny")
	}
	if limits[0].EndpointClass != "image" {
		t.Fatalf("deny 类别 = %q，期望 %q", limits[0].EndpointClass, "image")
	}
}

// TestBuildPolicyLimitIndex_空类别规则不带类别 验证存量规则下发形态不变。
//
// 说明：
//
//	空类别必须原样下发为 "",
//	不能被填成某个具体类别——
//	那会让存量规则突然只对某一类端点生效。
func TestBuildPolicyLimitIndex_空类别规则不带类别(t *testing.T) {
	rules := []PolicyRule{
		{SubjectType: "tenant", SubjectID: 1,
			Effect: "allow", ModelSlug: "", EndpointClass: "",
			RPMLimit: 100},
	}

	idx := buildPolicyLimitIndex(rules)
	limits := idx["tenant:1"]
	if len(limits) != 1 {
		t.Fatalf("应产生 1 条限制，实际 %d 条: %+v", len(limits), limits)
	}
	if limits[0].EndpointClass != "" {
		t.Fatalf("空类别应原样下发为空串，实际 %q", limits[0].EndpointClass)
	}
}

// TestNormalizePolicyEndpointClass_行为验证 验证类别归一化的完整语义。
//
// 说明：
//
//	空串合法（通配）；非法值必须被识别为非法。
//	特别地，非法值**不能**兜底成通配——
//	那会让限流范围悄悄放大到全部端点。
func TestNormalizePolicyEndpointClass_行为验证(t *testing.T) {
	// 空串合法，表示通配。
	got, ok := NormalizePolicyEndpointClass("")
	if !ok || got != "" {
		t.Fatalf("空串应合法且归一化为空串: got=%q ok=%v", got, ok)
	}

	// 大小写与空白应被归一化。
	got, ok = NormalizePolicyEndpointClass("  Chat ")
	if !ok || got != "chat" {
		t.Fatalf("应归一化为 chat: got=%q ok=%v", got, ok)
	}

	// 全部 8 个合法类别都应通过。
	for _, c := range []string{
		"chat", "embedding", "rerank", "batch",
		"image", "audio", "moderation", "other",
	} {
		got, ok = NormalizePolicyEndpointClass(c)
		if !ok || got != c {
			t.Fatalf("合法类别 %q 应通过: got=%q ok=%v", c, got, ok)
		}
	}

	// 非法值必须被识别。
	for _, c := range []string{"chatt", "imag", "chatting", "unknown"} {
		if _, ok := NormalizePolicyEndpointClass(c); ok {
			t.Fatalf("非法类别 %q 不应通过校验", c)
		}
	}
}

// TestNormalizePolicyEndpointClass_与请求类别共用全集 验证两套语义共用同一类别集合。
//
// 说明：
//
//	规则类别与请求类别必须来自同一个全集，
//	否则会出现「配了但永远匹配不上」的规则——
//	规则躺着不生效，且没有任何报错。
func TestNormalizePolicyEndpointClass_与请求类别共用全集(t *testing.T) {
	for _, c := range []string{
		"chat", "embedding", "rerank", "batch",
		"image", "audio", "moderation", "other",
	} {
		// 请求类别：非法值兜底成 other。
		if NormalizeEndpointClass(c) != c {
			t.Fatalf("请求类别 %q 应原样保留", c)
		}
		// 规则类别：合法值通过。
		if got, ok := NormalizePolicyEndpointClass(c); !ok || got != c {
			t.Fatalf("规则类别 %q 应通过: got=%q ok=%v", c, got, ok)
		}
	}
}
