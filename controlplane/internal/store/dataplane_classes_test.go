package store

// 本文件验证「端点类别全集」在控制面与网关两侧的一致性。
//
// 覆盖的核心不变量：
//   - 控制面下发的类别全集包含全部 8 个类别；
//   - 不含重复项（重复会导致预算链被展开两次）；
//   - 每一项都是非空字符串（空项会让预算链出现无名桶）。
//
// 为什么这个测试重要：
//
//	数据面按请求路径判定类别，控制面按该枚举展开预算链。
//	两侧枚举必须严格一致——
//	网关加了新类别而控制面没加时，
//	该类别拿不到预算链，会静默回退到「无限制」。
//	这种失配不会报错，只会让限流悄悄失效，
//	是最难发现的一类配置漂移。

import "testing"

// expectedEndpointClasses 是端点类别的权威全集。
//
// IMPORTANT: 本列表必须与以下两处严格一致：
//   - 网关 gateway/internal/proxy/endpoint_class.go 的类别常量
//   - 迁移 controlplane/migrations/0021_endpoint_class.sql 的 CHECK 约束
//
// 改任何一处都要同步改另外两处，否则会出现静默失配。
var expectedEndpointClasses = []string{
	"chat", "embedding", "rerank", "batch",
	"image", "audio", "moderation", "other",
}

// TestDataplaneClassesCoversAllEndpointClasses 验证下发的类别全集完整且无重复。
//
// 使用示例：
//
//	go test -run TestDataplaneClassesCoversAllEndpointClasses ./internal/store/
func TestDataplaneClassesCoversAllEndpointClasses(t *testing.T) {
	if len(dataplaneClasses) != len(expectedEndpointClasses) {
		t.Fatalf("类别数量不符：期望 %d 个，实际 %d 个（%v）",
			len(expectedEndpointClasses), len(dataplaneClasses), dataplaneClasses)
	}

	// 用集合比对，同时检出「缺失」与「多出」。
	inExpected := make(map[string]bool, len(expectedEndpointClasses))
	for _, c := range expectedEndpointClasses {
		inExpected[c] = true
	}
	seen := make(map[string]bool, len(dataplaneClasses))
	for _, c := range dataplaneClasses {
		if c == "" {
			t.Fatal("类别集合中不得有空字符串")
		}
		if seen[c] {
			t.Fatalf("类别 %q 重复出现，预算链会被展开两次", c)
		}
		seen[c] = true
		if !inExpected[c] {
			t.Fatalf("类别 %q 不在权威全集内，多模态端点会拿到无名预算桶", c)
		}
	}
	for _, c := range expectedEndpointClasses {
		if !seen[c] {
			t.Fatalf("类别 %q 缺失，该端点的请求会绕过预算链（等于无限制）", c)
		}
	}
}
