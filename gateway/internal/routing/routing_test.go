package routing

// 本文件测试路由规则表的热更新与选择语义。
//
// 覆盖的核心不变量：
//   - Apply 后 Lookup 返回按 priority 升序的候选链；
//   - Select 只在最小 priority 组内做加权选择；
//   - FallbackOrder 把选中的排到最前，其余保持优先级顺序；
//   - 非法权重（<= 0）被兜底为 1，避免加权计算除零。

import "testing"

// TestTableApplyAndLookup 验证规则热更新与候选链排序。
//
// 使用示例：
//
//	>>> table := NewTable()
//	>>> table.Apply(&Ruleset{Routes: []Rule{{ModelSlug: "m"}}})
//	>>> len(table.Lookup("m"))
//	0
func TestTableApplyAndLookup(t *testing.T) {
	table := NewTable()

	// 先构造一份「优先级乱序」的规则，验证 Apply 会按 priority 升序重排。
	table.Apply(&Ruleset{
		Revision: "v1",
		Routes: []Rule{
			{
				ModelSlug: "gpt-4o",
				Deployments: []Deployment{
					{ProviderSlug: "p2", DeploymentName: "d2", Priority: 20, Weight: 1},
					{ProviderSlug: "p1", DeploymentName: "d1", Priority: 10, Weight: 3},
				},
			},
		},
	})

	got := table.Lookup("gpt-4o")
	if len(got) != 2 {
		t.Fatalf("候选数量不对：期望 2，实际 %d", len(got))
	}
	if got[0].Priority != 10 || got[0].DeploymentName != "d1" {
		t.Errorf("候选链未按 priority 升序：%+v", got)
	}
	if table.Revision() != "v1" {
		t.Errorf("版本号不对：期望 v1，实际 %s", table.Revision())
	}

	// 未注册的模型查不到候选。
	if table.Lookup("nonexistent") != nil {
		t.Error("未注册模型不应返回候选")
	}
	if table.Has("nonexistent") {
		t.Error("Has 对未注册模型应返回 false")
	}
}

// TestLookupTenantFiltersByTenant 验证候选链按租户维度过滤。
//
// 说明：
//
//	这是路由层的租户隔离闸门：
//	  - 全局共享部署（TenantID=0）对所有租户可见；
//	  - 租户专属部署（TenantID=N）只对该租户可见；
//	  - 其它租户的专属部署一律不可见。
//
//	越权场景的核心不变量：
//	租户 2 绝不能在自己的候选链里看到租户 1 的专属部署。
func TestLookupTenantFiltersByTenant(t *testing.T) {
	table := NewTable()
	table.Apply(&Ruleset{
		Revision: "v1",
		Routes: []Rule{
			{
				ModelSlug: "shared-model",
				Deployments: []Deployment{
					{ProviderSlug: "p1", DeploymentName: "global", Priority: 10, Weight: 1},
				},
			},
			{
				ModelSlug: "tenant-model",
				Deployments: []Deployment{
					{ProviderSlug: "p1", DeploymentName: "global", Priority: 10, Weight: 1},
					{ProviderSlug: "p2", DeploymentName: "for-tenant-1",
						Priority: 20, Weight: 1, TenantID: 1},
					{ProviderSlug: "p3", DeploymentName: "for-tenant-2",
						Priority: 30, Weight: 1, TenantID: 2},
				},
			},
		},
	})

	// 租户 1：可见全局部署 + 自己的专属部署，看不到租户 2 的。
	got := table.LookupTenant("tenant-model", 1)
	if len(got) != 2 {
		t.Fatalf("租户 1 应看到 2 个候选，实际 %d：%+v", len(got), got)
	}
	for _, d := range got {
		if d.TenantID == 2 {
			t.Errorf("租户 1 不应看到租户 2 的专属部署：%+v", d)
		}
	}

	// 租户 2：可见全局部署 + 自己的专属部署。
	got = table.LookupTenant("tenant-model", 2)
	if len(got) != 2 {
		t.Fatalf("租户 2 应看到 2 个候选，实际 %d：%+v", len(got), got)
	}
	for _, d := range got {
		if d.TenantID == 1 {
			t.Errorf("租户 2 不应看到租户 1 的专属部署：%+v", d)
		}
	}

	// 未识别租户（<= 0）：只给全局共享部署，保守处理。
	got = table.LookupTenant("tenant-model", 0)
	if len(got) != 1 {
		t.Fatalf("未识别租户应只看到 1 个全局候选，实际 %d：%+v", len(got), got)
	}
	if got[0].TenantID != 0 {
		t.Errorf("未识别租户不应看到专属部署：%+v", got[0])
	}

	// 全局共享模型对所有租户可见。
	if len(table.LookupTenant("shared-model", 99)) != 1 {
		t.Errorf("全局共享部署应对所有租户可见")
	}

	// Lookup 是不区分租户的原始视图。
	if len(table.Lookup("tenant-model")) != 3 {
		t.Errorf("Lookup 应返回全部候选，实际 %d", len(table.Lookup("tenant-model")))
	}
}

// TestCapabilitiesAccess 验证能力参数的存取与拷贝语义。
func TestCapabilitiesAccess(t *testing.T) {
	table := NewTable()
	table.Apply(&Ruleset{
		Revision: "v1",
		Routes: []Rule{
			{
				ModelSlug: "o3",
				Deployments: []Deployment{
					{ProviderSlug: "p1", DeploymentName: "d1", Priority: 10, Weight: 1},
				},
				Capabilities: map[string]any{
					"output_token_param": "max_completion_tokens",
					"max_output_tokens":  100000,
				},
			},
			{
				ModelSlug: "gpt-4o",
				Deployments: []Deployment{
					{ProviderSlug: "p1", DeploymentName: "d1", Priority: 10, Weight: 1},
				},
			},
		},
	})

	caps := table.Capabilities("o3")
	if caps["output_token_param"] != "max_completion_tokens" {
		t.Errorf("能力参数读取不对：%+v", caps)
	}

	// 未声明能力的模型返回空 map（不返回 nil）。
	caps = table.Capabilities("gpt-4o")
	if caps == nil {
		t.Fatal("未声明能力时应返回空 map 而非 nil")
	}
	if len(caps) != 0 {
		t.Errorf("未声明能力时应为空 map，实际 %+v", caps)
	}

	// 未注册的模型同样返回空 map。
	if len(table.Capabilities("nonexistent")) != 0 {
		t.Error("未注册模型应返回空能力参数")
	}

	// 返回的是副本，调用方改动不影响内部状态。
	caps = table.Capabilities("o3")
	caps["output_token_param"] = "tampered"
	if table.Capabilities("o3")["output_token_param"] != "max_completion_tokens" {
		t.Error("能力参数应返回副本，调用方改动不应影响内部状态")
	}
}

// TestApplyNilWeightsFallback 验证非法权重被兜底为 1。
func TestApplyNilWeightsFallback(t *testing.T) {
	table := NewTable()
	table.Apply(&Ruleset{
		Routes: []Rule{
			{
				ModelSlug: "m",
				Deployments: []Deployment{
					{ProviderSlug: "p1", DeploymentName: "d1", Priority: 1, Weight: 0},
					{ProviderSlug: "p2", DeploymentName: "d2", Priority: 1, Weight: -5},
				},
			},
		},
	})

	for _, d := range table.Lookup("m") {
		if d.Weight != 1 {
			t.Errorf("非法权重未兜底为 1：%+v", d)
		}
	}
}

// TestSelectRespectsPriorityGroup 验证 Select 只在最小 priority 组内选择。
//
// 说明：
//
//	这是「主备关系」的语义保证——priority=10 的主备实例
//	不应该和 priority=100 的另一组实例抢流量。
func TestSelectRespectsPriorityGroup(t *testing.T) {
	candidates := []Deployment{
		{ProviderSlug: "high", DeploymentName: "high", Priority: 100, Weight: 1000},
		{ProviderSlug: "main", DeploymentName: "main-a", Priority: 10, Weight: 1},
		{ProviderSlug: "main", DeploymentName: "main-b", Priority: 10, Weight: 1},
	}

	// 连跑 200 次，结果必须始终落在 priority=10 的组内。
	for i := 0; i < 200; i++ {
		got := Select(candidates)
		if got.Priority != 10 {
			t.Fatalf("选出了 priority=100 的候选：%+v", got)
		}
	}
}

// TestSelectWeightedDistribution 验证加权选择的分布。
//
// 说明：
//
//	同组内 weight=3 与 weight=1 时，权重 3 的候选被选中的概率约为 3/4。
//	用宽松的区间断言，避免随机波动导致 flaky。
func TestSelectWeightedDistribution(t *testing.T) {
	candidates := []Deployment{
		{ProviderSlug: "a", DeploymentName: "a", Priority: 1, Weight: 3},
		{ProviderSlug: "b", DeploymentName: "b", Priority: 1, Weight: 1},
	}

	counts := map[string]int{}
	const rounds = 2000
	for i := 0; i < rounds; i++ {
		counts[Select(candidates).ProviderSlug]++
	}

	ratio := float64(counts["a"]) / float64(counts["b"])
	if ratio < 2.0 || ratio > 4.5 {
		t.Errorf("加权分布偏差过大：a=%d b=%d 比值 %.2f（期望约 3.0）",
			counts["a"], counts["b"], ratio)
	}
}

// TestSelectEmptyCandidates 验证空候选链返回零值。
func TestSelectEmptyCandidates(t *testing.T) {
	if got := Select(nil); got.ProviderSlug != "" {
		t.Errorf("空候选链应返回零值：%+v", got)
	}
}

// TestFallbackOrder 验证降级顺序：选中的排最前，其余保持优先级顺序。
func TestFallbackOrder(t *testing.T) {
	candidates := []Deployment{
		{ProviderSlug: "p1", DeploymentName: "d1", Priority: 10, Weight: 1},
		{ProviderSlug: "p2", DeploymentName: "d2", Priority: 20, Weight: 1},
		{ProviderSlug: "p3", DeploymentName: "d3", Priority: 30, Weight: 1},
	}
	selected := candidates[1]

	order := FallbackOrder(candidates, selected)
	if len(order) != 3 {
		t.Fatalf("降级链长度不对：期望 3，实际 %d", len(order))
	}
	if order[0].DeploymentName != "d2" {
		t.Errorf("选中的候选未排在最前：%+v", order)
	}
	if order[1].DeploymentName != "d1" || order[2].DeploymentName != "d3" {
		t.Errorf("其余候选未保持优先级顺序：%+v", order)
	}
}

// TestLookupReturnsCopy 验证 Lookup 返回副本，外部修改不影响表内数据。
func TestLookupReturnsCopy(t *testing.T) {
	table := NewTable()
	table.Apply(&Ruleset{
		Routes: []Rule{
			{
				ModelSlug: "m",
				Deployments: []Deployment{
					{ProviderSlug: "p1", DeploymentName: "d1", Priority: 1, Weight: 1},
				},
			},
		},
	})

	got := table.Lookup("m")
	got[0].DeploymentName = "tampered"

	again := table.Lookup("m")
	if again[0].DeploymentName != "d1" {
		t.Errorf("Lookup 返回的不是副本，表内数据被外部修改：%+v", again[0])
	}
}
