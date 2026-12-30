package store

import (
	"context"
	"strconv"
	"testing"
	"time"
)

// TestInsightsQueryAndAggregations 验证用量/成本/概览聚合查询。
//
// 覆盖内容：
//   - 写入 request_events / usage_records / cost_records 后的聚合结果正确
//   - 按租户过滤生效
//   - 时间桶粒度（day/hour）切换生效
//   - 概览指标与实际写入量一致
//   - 策略/预算/模型/审计的写入与读取闭环
func TestInsightsQueryAndAggregations(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// 用时间戳做标识，保证多次运行不互相干扰。
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	// 准备一个企业作为统计维度。
	tenant, err := db.CreateTenant(ctx, "insights-"+suffix,
		"Insights 统计企业", "用于聚合查询测试")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	tenantID := tenant.ID

	// 写入一条成功事件与一条失败事件。
	// 说明：occurred_at 落在过去 48 小时内，确保能被 24 小时和区间查询覆盖。
	// request_events.request_id 有唯一约束，两条事件必须用不同的 ID。
	occurredAt := time.Now().Add(-time.Hour)
	reqID := "req-insights-" + suffix
	failReqID := "req-insights-fail-" + suffix

	if _, err := db.pool.Exec(ctx, `
INSERT INTO request_events (request_id, tenant_id, subject_type, subject_id,
                            model_slug, status, http_status, latency_ms,
                            attempt_count, occurred_at)
VALUES ($1, $2, 'tenant', $2, 'gpt-test', 'success', 200, 120, 1, $3),
       ($4, $2, 'tenant', $2, 'gpt-test', 'failed', 500, 800, 2, $3)`,
		reqID, tenantID, occurredAt, failReqID); err != nil {
		t.Fatalf("写入调用事件失败: %v", err)
	}

	// 写入用量记录（input 100 / output 50）。
	// 说明：usage_records 是「单次尝试」粒度，没有 subject_type/subject_id，
	// 主体维度在 request_events 上；attempt_id 唯一约束防重复上报。
	var usageID int64
	if err := db.pool.QueryRow(ctx, `
INSERT INTO usage_records (request_id, attempt_id, tenant_id, model_slug,
                           measurement_type, input_tokens, output_tokens,
                           cached_tokens, occurred_at)
VALUES ($1, $2, $3, 'gpt-test', 'ACTUAL', 100, 50, 10, $4)
RETURNING id`,
		reqID, reqID+"-a1", tenantID, occurredAt).Scan(&usageID); err != nil {
		t.Fatalf("写入用量记录失败: %v", err)
	}

	// 写入成本记录（单位「分」，123.45）。
	if _, err := db.pool.Exec(ctx, `
INSERT INTO cost_records (usage_id, request_id, tenant_id, subject_type,
                          subject_id, model_slug, price_version, cost_amount,
                          currency, occurred_at)
VALUES ($1, $2, $3, 'tenant', $3, 'gpt-test', 1, 123.45, 'CNY', $4)`,
		usageID, reqID, tenantID, occurredAt); err != nil {
		t.Fatalf("写入成本记录失败: %v", err)
	}

	// 用例 1：按天聚合的用量统计。
	stats, err := db.QueryUsage(ctx, &UsageFilter{
		TenantID: tenantID,
		Interval: "day",
	})
	if err != nil {
		t.Fatalf("查询用量统计失败: %v", err)
	}
	if len(stats.Summary) != 1 {
		t.Fatalf("期望 1 条聚合记录，实际 %d 条", len(stats.Summary))
	}
	row := stats.Summary[0]
	if row.RequestCount != 2 {
		t.Errorf("期望请求数 2，实际 %d", row.RequestCount)
	}
	if row.ErrorCount != 1 {
		t.Errorf("期望失败数 1，实际 %d", row.ErrorCount)
	}
	if row.InputTokens != 100 {
		t.Errorf("期望输入 Token 100，实际 %d", row.InputTokens)
	}
	if row.OutputTokens != 50 {
		t.Errorf("期望输出 Token 50，实际 %d", row.OutputTokens)
	}
	if row.TotalTokens != 150 {
		t.Errorf("期望 Token 总量 150，实际 %d", row.TotalTokens)
	}
	if row.CachedTokens != 10 {
		t.Errorf("期望缓存 Token 10，实际 %d", row.CachedTokens)
	}
	if stats.TotalCostAmount < 123 {
		t.Errorf("期望总成本至少 123，实际 %f", stats.TotalCostAmount)
	}

	// 用例 2：按小时粒度也应有数据。
	hourStats, err := db.QueryUsage(ctx, &UsageFilter{
		TenantID: tenantID,
		Interval: "hour",
	})
	if err != nil {
		t.Fatalf("查询小时粒度用量失败: %v", err)
	}
	if len(hourStats.Summary) != 1 {
		t.Fatalf("期望小时粒度 1 条记录，实际 %d 条", len(hourStats.Summary))
	}
	if hourStats.Summary[0].Bucket == row.Bucket {
		t.Errorf("小时粒度桶标签应与天粒度不同，两者都是 %s", row.Bucket)
	}

	// 用例 3：按模型过滤。
	modelStats, err := db.QueryUsage(ctx, &UsageFilter{
		TenantID:  tenantID,
		ModelSlug: "gpt-test",
	})
	if err != nil {
		t.Fatalf("按模型过滤失败: %v", err)
	}
	if modelStats.TotalRequests != 2 {
		t.Errorf("期望过滤后请求数 2，实际 %d", modelStats.TotalRequests)
	}

	// 用例 4：不存在的模型过滤应返回空结果，而不是报错。
	emptyStats, err := db.QueryUsage(ctx, &UsageFilter{
		TenantID:  tenantID,
		ModelSlug: "no-such-model",
	})
	if err != nil {
		t.Fatalf("过滤不存在模型应成功，实际报错: %v", err)
	}
	if emptyStats.TotalRequests != 0 {
		t.Errorf("期望空结果 0 请求，实际 %d", emptyStats.TotalRequests)
	}

	// 用例 5：事件与成本明细列表。
	events, err := db.ListRequestEvents(ctx, tenantID, 10, 0, "", "")
	if err != nil {
		t.Fatalf("查询调用事件失败: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("期望 2 条调用事件，实际 %d 条", len(events))
	}

	// 筛选：只看 ok 状态 / 只看指定模型 / offset 翻页。
	okEvents, err := db.ListRequestEvents(ctx, tenantID, 10, 0, "ok", "")
	if err != nil {
		t.Fatalf("按状态筛选事件失败: %v", err)
	}
	for _, ev := range okEvents {
		if ev["status"] != "ok" {
			t.Fatalf("筛选后仍出现非 ok 事件: %v", ev["status"])
		}
	}
	paged, err := db.ListRequestEvents(ctx, tenantID, 1, 1, "", "")
	if err != nil {
		t.Fatalf("offset 翻页查询失败: %v", err)
	}
	if len(paged) != 1 || paged[0]["request_id"] == events[0]["request_id"] {
		t.Fatalf("offset=1 应跳过第一条: %v", paged)
	}

	costs, err := db.ListCostRecords(ctx, tenantID, 10, 0)
	if err != nil {
		t.Fatalf("查询成本明细失败: %v", err)
	}
	if len(costs) != 1 {
		t.Fatalf("期望 1 条成本记录，实际 %d 条", len(costs))
	}
	if costs[0]["request_id"] != reqID {
		t.Errorf("成本记录 request_id 期望 %s，实际 %v", reqID, costs[0]["request_id"])
	}

	// 用例 6：概览指标。
	overview, err := db.GetOverview(ctx, tenantID)
	if err != nil {
		t.Fatalf("查询概览指标失败: %v", err)
	}
	if overview.RequestCount24h != 2 {
		t.Errorf("概览 24 小时请求数期望 2，实际 %d", overview.RequestCount24h)
	}
	if overview.ErrorCount24h != 1 {
		t.Errorf("概览 24 小时失败数期望 1，实际 %d", overview.ErrorCount24h)
	}
	if overview.TokenCount24h != 150 {
		t.Errorf("概览 24 小时 Token 期望 150，实际 %d", overview.TokenCount24h)
	}
	if overview.CostAmount24h < 123 {
		t.Errorf("概览 24 小时成本期望至少 123，实际 %f", overview.CostAmount24h)
	}
	if overview.TenantCount != 1 {
		t.Errorf("概览按租户过滤时企业数期望 1，实际 %d", overview.TenantCount)
	}
}

// TestPolicyBudgetModelLifecycle 验证策略/预算/模型资源的写入读取闭环。
//
// 覆盖内容：
//   - 策略创建 → 规则添加 → 发布（版本自增）
//   - 预算 upsert 幂等（覆盖而非新增）
//   - 供应商/模型/部署查询
//   - 审计日志写入与查询
func TestPolicyBudgetModelLifecycle(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	tenant, err := db.CreateTenant(ctx, "policy-"+suffix,
		"Policy 测试企业", "用于策略生命周期测试")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}

	// 策略创建。
	policy, err := db.CreatePolicy(ctx, tenant.ID, "p-"+suffix, "测试策略", "描述")
	if err != nil {
		t.Fatalf("创建策略失败: %v", err)
	}
	if policy.Status != "draft" {
		t.Errorf("新策略状态期望 draft，实际 %s", policy.Status)
	}
	if policy.Version != 1 {
		t.Errorf("新策略版本期望 1，实际 %d", policy.Version)
	}

	// 规则添加（shadow=false = 强制模式）。
	//
	// 参数说明：
	//   - endpointClass 传空串表示通配全部类别。
	rule, err := db.CreatePolicyRule(ctx, policy.ID, "tenant", tenant.ID,
		"allow", "gpt-test", "", 60, 12000, 4096, false, "规则描述")
	if err != nil {
		t.Fatalf("创建策略规则失败: %v", err)
	}
	if rule.RPMLimit != 60 || rule.TPMLimit != 12000 {
		t.Errorf("规则限流值保存错误: rpm=%d tpm=%d", rule.RPMLimit, rule.TPMLimit)
	}
	if rule.EndpointClass != "" {
		t.Errorf("未指定类别时应保存空串，实际 %q", rule.EndpointClass)
	}

	// 规则列表应统计到策略上。
	rules, err := db.ListPolicyRules(ctx, policy.ID)
	if err != nil {
		t.Fatalf("查询策略规则失败: %v", err)
	}
	if len(rules) != 1 {
		t.Fatalf("期望 1 条规则，实际 %d 条", len(rules))
	}

	reloaded, err := db.GetPolicy(ctx, policy.ID)
	if err != nil {
		t.Fatalf("重新读取策略失败: %v", err)
	}
	if reloaded.RuleCount != 1 {
		t.Errorf("策略规则计数期望 1，实际 %d", reloaded.RuleCount)
	}

	// 发布后版本号自增。
	published, err := db.PublishPolicy(ctx, policy.ID)
	if err != nil {
		t.Fatalf("发布策略失败: %v", err)
	}
	if published.Status != "published" {
		t.Errorf("发布后状态期望 published，实际 %s", published.Status)
	}
	if published.Version != 2 {
		t.Errorf("发布后版本期望 2，实际 %d", published.Version)
	}

	// 策略列表按租户过滤。
	list, err := db.ListPolicies(ctx, tenant.ID)
	if err != nil {
		t.Fatalf("查询策略列表失败: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("期望该企业 1 条策略，实际 %d 条", len(list))
	}

	// 预算 upsert：首次创建，再次调用应覆盖。
	budget, err := db.UpsertBudget(ctx, tenant.ID, "tenant", tenant.ID,
		"chat", 100000, true, "预算描述")
	if err != nil {
		t.Fatalf("设置预算失败: %v", err)
	}
	if budget.LimitAmount != 100000 {
		t.Errorf("预算上限期望 100000，实际 %d", budget.LimitAmount)
	}

	budget2, err := db.UpsertBudget(ctx, tenant.ID, "tenant", tenant.ID,
		"chat", 200000, false, "预算描述")
	if err != nil {
		t.Fatalf("重复设置预算失败: %v", err)
	}
	if budget2.ID != budget.ID {
		t.Errorf("重复设置应覆盖同一条记录，ID 期望 %d，实际 %d",
			budget.ID, budget2.ID)
	}
	if budget2.LimitAmount != 200000 {
		t.Errorf("覆盖后上限期望 200000，实际 %d", budget2.LimitAmount)
	}

	budgets, err := db.ListBudgets(ctx, tenant.ID)
	if err != nil {
		t.Fatalf("查询预算列表失败: %v", err)
	}
	if len(budgets) != 1 {
		t.Fatalf("期望 1 条预算，实际 %d 条", len(budgets))
	}

	// 供应商与模型查询（可能为空，只验证不报错）。
	if _, err := db.ListProviders(ctx); err != nil {
		t.Fatalf("查询供应商失败: %v", err)
	}
	if _, err := db.ListModels(ctx); err != nil {
		t.Fatalf("查询模型失败: %v", err)
	}
	if _, err := db.ListModelDeployments(ctx, 0); err != nil {
		t.Fatalf("查询模型部署失败: %v", err)
	}

	// 审计日志写入与查询。
	if err := db.WriteAuditLog(ctx, tenant.ID, 1, "tester",
		"policy.publish", "policy", strconv.FormatInt(policy.ID, 10),
		`{"version":2}`); err != nil {
		t.Fatalf("写入审计日志失败: %v", err)
	}
	logs, err := db.ListAuditLogs(ctx, tenant.ID, 10, 0)
	if err != nil {
		t.Fatalf("查询审计日志失败: %v", err)
	}
	if len(logs) != 1 {
		t.Fatalf("期望 1 条审计日志，实际 %d 条", len(logs))
	}
	if logs[0]["action"] != "policy.publish" {
		t.Errorf("审计动作期望 policy.publish，实际 %v", logs[0]["action"])
	}
	if logs[0]["actor_name"] != "tester" {
		t.Errorf("审计操作者期望 tester，实际 %v", logs[0]["actor_name"])
	}
}
