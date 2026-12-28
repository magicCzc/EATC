package store

import (
	"context"
	"strconv"
	"testing"
	"time"
)

// TestComputeHealthScore 验证健康度评分算法。
//
// 覆盖内容：
//   - 零失败率 + 低延迟 → 满分
//   - 失败率线性扣分
//   - P95 超过基线后按秒扣分
//   - 扣分不会越界（下限 0、上限 100）
func TestComputeHealthScore(t *testing.T) {
	cases := []struct {
		name       string
		errorRate  float64
		p95Latency int64
		want       float64
	}{
		{
			name:       "完美状态得满分",
			errorRate:  0,
			p95Latency: 1000,
			want:       100,
		},
		{
			name:       "百分之一失败率扣零点六分",
			errorRate:  0.01,
			p95Latency: 1000,
			want:       99.4,
		},
		{
			name:       "延迟未超基线不扣分",
			errorRate:  0,
			p95Latency: 5000,
			want:       100,
		},
		{
			name:       "延迟超基线每秒扣四分",
			errorRate:  0,
			p95Latency: 7000,
			want:       92,
		},
		{
			name:       "失败率与延迟叠加扣分",
			errorRate:  0.1,
			p95Latency: 6000,
			want:       90,
		},
		{
			name:       "全失败不越界下界",
			errorRate:  1,
			p95Latency: 60000,
			want:       0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := computeHealthScore(tc.errorRate, tc.p95Latency)
			if got != tc.want {
				t.Errorf("健康度评分 = %v，期望 %v", got, tc.want)
			}
		})
	}
}

// TestQueryAnalytics 验证分析聚合查询。
//
// 覆盖内容：
//   - 写入含缓存命中、失败、重试的事件后，各项聚合指标正确
//   - 缓存命中请求数按 request_id 去重（一个请求多次尝试不重复计数）
//   - 错误码分布只统计失败事件
//   - 按租户过滤生效（另一个企业的数据不计入）
//   - 模型健康度按请求数倒序
func TestQueryAnalytics(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	tenant, err := db.CreateTenant(ctx, "analytics-"+suffix,
		"分析测试企业", "用于分析聚合查询测试")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	other, err := db.CreateTenant(ctx, "analytics-other-"+suffix,
		"对照企业", "用于验证租户过滤")
	if err != nil {
		t.Fatalf("创建对照企业失败: %v", err)
	}

	now := time.Now().Add(-time.Hour)

	// 事件 1：成功 + 缓存命中（deployment_name = 'cache'）。
	if _, err := db.pool.Exec(ctx, `
INSERT INTO request_events
  (request_id, tenant_id, model_slug, attempt_count, status,
   http_status, latency_ms, occurred_at)
VALUES ($1, $2, 'm-cache', 1, 'success', 200, 50, $3)`,
		"req-analytics-hit-"+suffix, tenant.ID, now); err != nil {
		t.Fatalf("写入缓存命中事件失败: %v", err)
	}
	if _, err := db.pool.Exec(ctx, `
INSERT INTO usage_records
  (request_id, attempt_id, tenant_id, model_slug, deployment_name,
   measurement_type, input_tokens, output_tokens, cached_tokens, occurred_at)
VALUES ($1, $2, $3, 'm-cache', 'cache', 'ESTIMATED', 100, 20, 100, $4)`,
		"req-analytics-hit-"+suffix, "att-analytics-hit-"+suffix,
		tenant.ID, now); err != nil {
		t.Fatalf("写入缓存命中用量失败: %v", err)
	}

	// 事件 2：成功但走真实上游（无缓存命中）。
	if _, err := db.pool.Exec(ctx, `
INSERT INTO request_events
  (request_id, tenant_id, model_slug, attempt_count, status,
   http_status, latency_ms, occurred_at)
VALUES ($1, $2, 'm-normal', 1, 'success', 200, 300, $3)`,
		"req-analytics-ok-"+suffix, tenant.ID, now); err != nil {
		t.Fatalf("写入成功事件失败: %v", err)
	}
	if _, err := db.pool.Exec(ctx, `
INSERT INTO usage_records
  (request_id, attempt_id, tenant_id, model_slug, deployment_name,
   measurement_type, input_tokens, output_tokens, cached_tokens, occurred_at)
VALUES ($1, $2, $3, 'm-normal', 'upstream-a', 'ACTUAL', 200, 40, 0, $4)`,
		"req-analytics-ok-"+suffix, "att-analytics-ok-"+suffix,
		tenant.ID, now); err != nil {
		t.Fatalf("写入成功用量失败: %v", err)
	}

	// 事件 3：失败 + 发生过重试（attempt_count = 2）。
	if _, err := db.pool.Exec(ctx, `
INSERT INTO request_events
  (request_id, tenant_id, model_slug, attempt_count, status,
   http_status, latency_ms, error_code, occurred_at)
VALUES ($1, $2, 'm-normal', 2, 'failed', 500, 900, 'upstream_error', $3)`,
		"req-analytics-fail-"+suffix, tenant.ID, now); err != nil {
		t.Fatalf("写入失败事件失败: %v", err)
	}

	// 事件 4：对照企业的数据，验证租户过滤不会把它算进来。
	if _, err := db.pool.Exec(ctx, `
INSERT INTO request_events
  (request_id, tenant_id, model_slug, attempt_count, status,
   http_status, latency_ms, error_code, occurred_at)
VALUES ($1, $2, 'm-other', 1, 'failed', 500, 100, 'other_tenant_error', $3)`,
		"req-analytics-other-"+suffix, other.ID, now); err != nil {
		t.Fatalf("写入对照企业事件失败: %v", err)
	}

	result, err := db.QueryAnalytics(ctx, &AnalyticsFilter{
		TenantID: tenant.ID,
		Interval: "day",
	})
	if err != nil {
		t.Fatalf("查询分析失败: %v", err)
	}

	// 总览：本企业 3 个请求（不含对照企业）。
	if result.Summary.TotalRequests != 3 {
		t.Errorf("总请求数 = %d，期望 3", result.Summary.TotalRequests)
	}
	if result.Summary.SuccessRequests != 2 {
		t.Errorf("成功请求数 = %d，期望 2", result.Summary.SuccessRequests)
	}
	if result.Summary.FailedRequests != 1 {
		t.Errorf("失败请求数 = %d，期望 1", result.Summary.FailedRequests)
	}
	if result.Summary.CacheHitRequests != 1 {
		t.Errorf("缓存命中请求数 = %d，期望 1", result.Summary.CacheHitRequests)
	}
	if result.Summary.FallbackRequests != 1 {
		t.Errorf("重试请求数 = %d，期望 1", result.Summary.FallbackRequests)
	}
	// Token 构成：命中缓存 100/20，其余 200/40。
	if result.Summary.TotalInputTokens != 300 {
		t.Errorf("输入 Token = %d，期望 300", result.Summary.TotalInputTokens)
	}
	if result.Summary.TotalOutputTokens != 60 {
		t.Errorf("输出 Token = %d，期望 60", result.Summary.TotalOutputTokens)
	}

	// 错误码分布：只含本企业失败事件的错误码。
	if len(result.ErrorDistribution) != 1 {
		t.Fatalf("错误码分布条数 = %d，期望 1", len(result.ErrorDistribution))
	}
	if result.ErrorDistribution[0].ErrorCode != "upstream_error" {
		t.Errorf("错误码 = %q，期望 upstream_error",
			result.ErrorDistribution[0].ErrorCode)
	}
	if result.ErrorDistribution[0].Ratio != 1 {
		t.Errorf("错误码占比 = %v，期望 1", result.ErrorDistribution[0].Ratio)
	}

	// 模型健康度：两个模型，按请求数倒序（m-normal 有 2 个，m-cache 有 1 个）。
	if len(result.ModelHealth) != 2 {
		t.Fatalf("模型健康度条数 = %d，期望 2", len(result.ModelHealth))
	}
	if result.ModelHealth[0].ModelSlug != "m-normal" {
		t.Errorf("首个模型 = %q，期望 m-normal",
			result.ModelHealth[0].ModelSlug)
	}
	if result.ModelHealth[0].Requests != 2 {
		t.Errorf("m-normal 请求数 = %d，期望 2",
			result.ModelHealth[0].Requests)
	}
	if result.ModelHealth[0].ErrorRate != 0.5 {
		t.Errorf("m-normal 失败率 = %v，期望 0.5",
			result.ModelHealth[0].ErrorRate)
	}
	if result.ModelHealth[1].CacheHitRate != 1 {
		t.Errorf("m-cache 缓存命中率 = %v，期望 1",
			result.ModelHealth[1].CacheHitRate)
	}

	// 趋势：按天分桶，今天一个桶，3 个请求。
	if len(result.Trend) != 1 {
		t.Fatalf("趋势桶数 = %d，期望 1", len(result.Trend))
	}
	if result.Trend[0].Requests != 3 {
		t.Errorf("趋势桶请求数 = %d，期望 3", result.Trend[0].Requests)
	}
	if result.Trend[0].CacheHits != 1 {
		t.Errorf("趋势桶缓存命中 = %d，期望 1", result.Trend[0].CacheHits)
	}
}

// TestQueryAnalyticsMultiAttemptNotInflated 验证多尝试请求不会放大请求数。
//
// 说明：
//
//	一个逻辑请求因 Fallback 产生两条 usage_records 时，
//	请求数必须仍是 1，缓存命中数也必须是 1。
//	这是分析接口最容易踩的 JOIN 陷阱，必须有回归测试守住。
func TestQueryAnalyticsMultiAttemptNotInflated(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	tenant, err := db.CreateTenant(ctx, "analytics-multi-"+suffix,
		"多尝试测试企业", "用于验证 JOIN 不放大计数")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	now := time.Now().Add(-time.Hour)

	// 一个逻辑请求，两次尝试（第一条命中缓存，第二条走上游）。
	if _, err := db.pool.Exec(ctx, `
INSERT INTO request_events
  (request_id, tenant_id, model_slug, attempt_count, status,
   http_status, latency_ms, occurred_at)
VALUES ($1, $2, 'm-multi', 2, 'success', 200, 120, $3)`,
		"req-multi-"+suffix, tenant.ID, now); err != nil {
		t.Fatalf("写入事件失败: %v", err)
	}
	for _, att := range []string{"att-multi-1-" + suffix, "att-multi-2-" + suffix} {
		deployment := "upstream-a"
		if att == "att-multi-1-"+suffix {
			deployment = "cache"
		}
		if _, err := db.pool.Exec(ctx, `
INSERT INTO usage_records
  (request_id, attempt_id, tenant_id, model_slug, deployment_name,
   measurement_type, input_tokens, output_tokens, cached_tokens, occurred_at)
VALUES ($1, $2, $3, 'm-multi', $4, 'ACTUAL', 50, 10, 0, $5)`,
			"req-multi-"+suffix, att, tenant.ID, deployment, now); err != nil {
			t.Fatalf("写入用量失败: %v", err)
		}
	}

	result, err := db.QueryAnalytics(ctx, &AnalyticsFilter{
		TenantID: tenant.ID,
		Interval: "hour",
	})
	if err != nil {
		t.Fatalf("查询分析失败: %v", err)
	}

	if result.Summary.TotalRequests != 1 {
		t.Errorf("总请求数 = %d，期望 1（不得被尝试次数放大）",
			result.Summary.TotalRequests)
	}
	if result.Summary.CacheHitRequests != 1 {
		t.Errorf("缓存命中请求数 = %d，期望 1（不得被尝试次数放大）",
			result.Summary.CacheHitRequests)
	}
	if len(result.Trend) != 1 || result.Trend[0].Requests != 1 {
		t.Errorf("趋势桶请求数应恒为 1，实际 %+v", result.Trend)
	}
}
