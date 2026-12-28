// analytics.go 提供「分析洞察」的聚合查询。
//
// 职责边界：
//   - 把已落库的原始事件（request_events / usage_records）聚合成可直接上图的指标
//   - 全部指标只读既有表，不新增表结构、不改写任何事实数据
//
// 设计要点：
//
//  1. 所有查询都以 request_events 为主表（逻辑请求粒度），
//     Token 类指标通过子查询单独聚合 usage_records（尝试粒度），
//     避免直接 JOIN 造成「一个请求多次尝试 → 请求数被放大」的经典错误。
//  2. 缓存命中率用 deployment_name = 'cache' 判定——
//     那是网关回放缓存响应时写入的部署名，语义明确且不与业务部署名冲突。
//  3. 错误码分布只统计非成功事件的 error_code，
//     空错误码归入 'unknown'，避免空值在图上消失。
package store

import (
	"context"
	"fmt"
	"time"
)

// AnalyticsFilter 是分析查询的过滤条件。
type AnalyticsFilter struct {
	// TenantID 是租户 ID，0 表示不限（平台管理员全平台视图）。
	TenantID int64
	// ModelSlug 是模型标识，空表示不限。
	ModelSlug string
	// From 是起始时间，零值表示不限。
	From time.Time
	// To 是结束时间，零值表示不限。
	To time.Time
	// Interval 是时间桶粒度：hour / day。
	Interval string
}

// AnalyticsSummary 是分析总览的一组指标。
type AnalyticsSummary struct {
	// TotalRequests 是区间内逻辑请求总数。
	TotalRequests int64 `json:"total_requests"`
	// SuccessRequests 是成功请求数。
	SuccessRequests int64 `json:"success_requests"`
	// FailedRequests 是失败请求数。
	FailedRequests int64 `json:"failed_requests"`
	// RejectedRequests 是被网关拒绝的请求数（限流/额度不足）。
	RejectedRequests int64 `json:"rejected_requests"`
	// CacheHitRequests 是缓存命中请求数。
	CacheHitRequests int64 `json:"cache_hit_requests"`
	// CacheHitRate 是缓存命中率（0-1）。
	CacheHitRate float64 `json:"cache_hit_rate"`
	// FallbackRequests 是发生过重试的请求数（attempt_count > 1）。
	FallbackRequests int64 `json:"fallback_requests"`
	// FallbackRate 是重试请求占比（0-1）。
	FallbackRate float64 `json:"fallback_rate"`
	// AvgLatencyMs 是平均延迟（毫秒）。
	AvgLatencyMs int64 `json:"avg_latency_ms"`
	// P95LatencyMs 是 P95 延迟（毫秒）。
	P95LatencyMs int64 `json:"p95_latency_ms"`
	// TotalInputTokens 是输入 Token 总量。
	TotalInputTokens int64 `json:"total_input_tokens"`
	// TotalOutputTokens 是输出 Token 总量。
	TotalOutputTokens int64 `json:"total_output_tokens"`
	// TotalCachedTokens 是缓存命中 Token 总量。
	TotalCachedTokens int64 `json:"total_cached_tokens"`
	// TotalCostAmount 是总成本，单位「分」。
	TotalCostAmount float64 `json:"total_cost_amount"`
}

// AnalyticsBucket 是按时间桶聚合的一行。
type AnalyticsBucket struct {
	// Bucket 是时间桶标签。
	Bucket string `json:"bucket"`
	// Requests 是该桶的请求数。
	Requests int64 `json:"requests"`
	// Errors 是该桶的失败请求数。
	Errors int64 `json:"errors"`
	// FallbackRequests 是该桶发生过重试的请求数。
	FallbackRequests int64 `json:"fallback_requests"`
	// CacheHits 是该桶的缓存命中请求数。
	CacheHits int64 `json:"cache_hits"`
	// InputTokens 是该桶的输入 Token。
	InputTokens int64 `json:"input_tokens"`
	// OutputTokens 是该桶的输出 Token。
	OutputTokens int64 `json:"output_tokens"`
	// CachedTokens 是该桶的缓存 Token。
	CachedTokens int64 `json:"cached_tokens"`
	// AvgLatencyMs 是该桶的平均延迟。
	AvgLatencyMs int64 `json:"avg_latency_ms"`
	// P95LatencyMs 是该桶的 P95 延迟。
	P95LatencyMs int64 `json:"p95_latency_ms"`
}

// ErrorDistribution 是错误码分布的一行。
type ErrorDistribution struct {
	// ErrorCode 是错误码，空值归入 'unknown'。
	ErrorCode string `json:"error_code"`
	// Count 是出现次数。
	Count int64 `json:"count"`
	// Ratio 是占失败请求的比例（0-1）。
	Ratio float64 `json:"ratio"`
}

// ModelHealth 是单个模型的健康度指标。
type ModelHealth struct {
	// ModelSlug 是模型标识。
	ModelSlug string `json:"model_slug"`
	// Requests 是请求数。
	Requests int64 `json:"requests"`
	// Errors 是失败请求数。
	Errors int64 `json:"errors"`
	// ErrorRate 是失败率（0-1）。
	ErrorRate float64 `json:"error_rate"`
	// AvgLatencyMs 是平均延迟。
	AvgLatencyMs int64 `json:"avg_latency_ms"`
	// P95LatencyMs 是 P95 延迟。
	P95LatencyMs int64 `json:"p95_latency_ms"`
	// CacheHitRate 是缓存命中率（0-1）。
	CacheHitRate float64 `json:"cache_hit_rate"`
	// CacheHitRequests 是缓存命中请求数。
	CacheHitRequests int64 `json:"cache_hit_requests"`
	// CostAmount 是成本金额，单位「分」。
	CostAmount float64 `json:"cost_amount"`
	// HealthScore 是健康度评分（0-100）。
	//
	// 说明：
	//
	//	由失败率与延迟两项加权得出——
	//	失败率占 60 分（每 1% 失败率扣 0.6 分），
	//	延迟占 40 分（P95 超过 5 秒开始扣分，每超出 1 秒扣 4 分）。
	//	评分只做相对排序用，不作为 SLA 承诺。
	HealthScore float64 `json:"health_score"`
}

// AnalyticsResult 是一次分析查询的完整结果。
type AnalyticsResult struct {
	// Summary 是总览指标。
	Summary AnalyticsSummary `json:"summary"`
	// Trend 是按时间桶的指标序列。
	Trend []AnalyticsBucket `json:"trend"`
	// ErrorDistribution 是错误码分布（按次数倒序）。
	ErrorDistribution []ErrorDistribution `json:"error_distribution"`
	// ModelHealth 是各模型的健康度（按请求数倒序）。
	ModelHealth []ModelHealth `json:"model_health"`
}

// QueryAnalytics 执行分析聚合查询。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - f: [*AnalyticsFilter] 过滤条件
//
// 返回说明：
//   - [*AnalyticsResult] 分析结果
//   - [error] 执行失败时的错误
//
// 说明：
//
//	四段查询分别取数，互不依赖：
//	总览、趋势、错误分布、模型健康度。
//	每段都带相同的租户/模型/时间过滤，保证同一口径。
func (d *DB) QueryAnalytics(
	ctx context.Context,
	f *AnalyticsFilter,
) (*AnalyticsResult, error) {
	interval := f.Interval
	if interval != "hour" && interval != "day" {
		interval = "day"
	}

	summary, err := d.queryAnalyticsSummary(ctx, f)
	if err != nil {
		return nil, err
	}
	trend, err := d.queryAnalyticsTrend(ctx, f, interval)
	if err != nil {
		return nil, err
	}
	errs, err := d.queryErrorDistribution(ctx, f)
	if err != nil {
		return nil, err
	}
	models, err := d.queryModelHealth(ctx, f)
	if err != nil {
		return nil, err
	}
	return &AnalyticsResult{
		Summary:           *summary,
		Trend:             trend,
		ErrorDistribution: errs,
		ModelHealth:       models,
	}, nil
}

// analyticsWhereSuffix 生成分析查询共用的过滤片段。
//
// 参数说明：
//   - alias: [string] 主表别名
//
// 返回说明：
//   - [string] SQL 片段
//
// 说明:
//
//	时间过滤用 `$3::timestamptz IS NULL` 判空——
//	零值时间必须传 NULL，否则会被当成 0001-01-01 过滤掉所有数据。
//	参数顺序固定为：租户 ID、模型标识、起始时间、结束时间。
//
//	IMPORTANT: 租户过滤必须写成 `$1 = 0 OR alias.tenant_id = $1`——
//	不能写成 `alias = 0`，因为别名在 SQL 里代表整行记录，
//	与整数比较会报「operator does not exist: 表名 = integer」。
func analyticsWhereSuffix(alias string) string {
	return fmt.Sprintf(`($1 = 0 OR %s.tenant_id = $1)
	  AND ($2 = '' OR %s.model_slug = $2)
	  AND ($3::timestamptz IS NULL OR %s.occurred_at >= $3)
	  AND ($4::timestamptz IS NULL OR %s.occurred_at < $4)`,
		alias, alias, alias, alias)
}

// queryAnalyticsSummary 查询总览指标。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - f: [*AnalyticsFilter] 过滤条件
//
// 返回说明：
//   - [*AnalyticsSummary] 总览指标
//   - [error] 执行失败时的错误
//
// 说明：
//
//	缓存命中数来自 usage_records 中 deployment_name = 'cache' 的行——
//	那是网关回放缓存响应时写入的部署名（见 gateway/internal/proxy/cache_guard.go）。
//	一个请求可能有多条 usage_records（Fallback 多次尝试），
//	因此用 count(DISTINCT request_id) 去重，保证命中数不超过请求总数。
func (d *DB) queryAnalyticsSummary(
	ctx context.Context,
	f *AnalyticsFilter,
) (*AnalyticsSummary, error) {
	q := fmt.Sprintf(`
SELECT count(*),
       count(*) FILTER (WHERE re.status = 'success'),
       count(*) FILTER (WHERE re.status = 'failed'),
       count(*) FILTER (WHERE re.status = 'rejected'),
       count(*) FILTER (WHERE re.attempt_count > 1),
       COALESCE(round(avg(re.latency_ms)), 0),
       COALESCE(round(percentile_cont(0.95)
           WITHIN GROUP (ORDER BY re.latency_ms)), 0)
FROM request_events re
WHERE %s`, analyticsWhereSuffix("re"))

	var s AnalyticsSummary
	if err := d.pool.QueryRow(ctx, q, f.TenantID, f.ModelSlug,
		nullTime(f.From), nullTime(f.To)).Scan(
		&s.TotalRequests, &s.SuccessRequests, &s.FailedRequests,
		&s.RejectedRequests, &s.FallbackRequests,
		&s.AvgLatencyMs, &s.P95LatencyMs); err != nil {
		return nil, fmt.Errorf("查询分析总览失败: %w", err)
	}

	if s.TotalRequests > 0 {
		s.FallbackRate = float64(s.FallbackRequests) / float64(s.TotalRequests)
	}

	// 缓存命中数与 Token 构成：单独聚合 usage_records（尝试粒度）。
	//
	// IMPORTANT: 缓存命中数用 FILTER 子句单独统计，
	// 不能把 deployment_name = 'cache' 放到 WHERE 里——
	// 那会把 Token 合计也限制成「只有缓存命中的那些」，
	// 导致真实调用消耗的 Token 从总量里消失。
	tokenQ := fmt.Sprintf(`
SELECT count(DISTINCT u.request_id) FILTER
         (WHERE u.deployment_name = 'cache'),
       COALESCE(sum(u.input_tokens), 0),
       COALESCE(sum(u.output_tokens), 0),
       COALESCE(sum(u.cached_tokens), 0)
FROM usage_records u
WHERE %s`, analyticsWhereSuffix("u"))

	if err := d.pool.QueryRow(ctx, tokenQ, f.TenantID, f.ModelSlug,
		nullTime(f.From), nullTime(f.To)).Scan(
		&s.CacheHitRequests, &s.TotalInputTokens,
		&s.TotalOutputTokens, &s.TotalCachedTokens); err != nil {
		return nil, fmt.Errorf("查询缓存与 Token 指标失败: %w", err)
	}
	if s.TotalRequests > 0 {
		s.CacheHitRate = float64(s.CacheHitRequests) / float64(s.TotalRequests)
	}

	// 成本：来自核算结果快照。
	costQ := fmt.Sprintf(`
SELECT COALESCE(sum(cost_amount), 0)
FROM cost_records
WHERE (%s)`, analyticsWhereSuffix("cost_records"))
	if err := d.pool.QueryRow(ctx, costQ, f.TenantID, f.ModelSlug,
		nullTime(f.From), nullTime(f.To)).Scan(&s.TotalCostAmount); err != nil {
		return nil, fmt.Errorf("查询分析成本失败: %w", err)
	}

	return &s, nil
}

// queryAnalyticsTrend 查询按时间桶的趋势。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - f: [*AnalyticsFilter] 过滤条件
//   - interval: [string] 时间桶粒度 hour / day
//
// 返回说明：
//   - [[]AnalyticsBucket] 趋势序列（按桶升序）
//   - [error] 执行失败时的错误
func (d *DB) queryAnalyticsTrend(
	ctx context.Context,
	f *AnalyticsFilter,
	interval string,
) ([]AnalyticsBucket, error) {
	bucketExpr := `to_char(re.occurred_at, 'YYYY-MM-DD')`
	if interval == "hour" {
		bucketExpr = `to_char(re.occurred_at, 'YYYY-MM-DD HH24:00')`
	}

	// NOTE: Token 与缓存命中来自 usage_records（尝试粒度），
	// 用 LEFT JOIN LATERAL 子查询按 request_id 关联，
	// 保证「一个请求多次尝试」不会放大请求数。
	q := fmt.Sprintf(`
SELECT %s AS bucket,
       count(*) AS requests,
       count(*) FILTER (WHERE re.status <> 'success') AS errors,
       count(*) FILTER (WHERE re.attempt_count > 1) AS fallbacks,
       COALESCE(sum(agg.input_tokens), 0),
       COALESCE(sum(agg.output_tokens), 0),
       COALESCE(sum(agg.cached_tokens), 0),
       COALESCE(sum(agg.cache_hits), 0),
       COALESCE(round(avg(re.latency_ms)), 0),
       COALESCE(round(percentile_cont(0.95)
           WITHIN GROUP (ORDER BY re.latency_ms)), 0)
FROM request_events re
LEFT JOIN LATERAL (
    SELECT sum(u.input_tokens) AS input_tokens,
           sum(u.output_tokens) AS output_tokens,
           sum(u.cached_tokens) AS cached_tokens,
           count(*) FILTER (WHERE u.deployment_name = 'cache') AS cache_hits
    FROM usage_records u
    WHERE u.request_id = re.request_id
) agg ON TRUE
WHERE %s
GROUP BY bucket
ORDER BY bucket ASC
LIMIT 400`, bucketExpr, analyticsWhereSuffix("re"))

	rows, err := d.pool.Query(ctx, q,
		f.TenantID, f.ModelSlug, nullTime(f.From), nullTime(f.To))
	if err != nil {
		return nil, fmt.Errorf("查询分析趋势失败: %w", err)
	}
	defer rows.Close()

	out := make([]AnalyticsBucket, 0, 64)
	for rows.Next() {
		var b AnalyticsBucket
		if err := rows.Scan(&b.Bucket, &b.Requests, &b.Errors,
			&b.FallbackRequests, &b.InputTokens, &b.OutputTokens,
			&b.CachedTokens, &b.CacheHits,
			&b.AvgLatencyMs, &b.P95LatencyMs); err != nil {
			return nil, fmt.Errorf("扫描分析趋势失败: %w", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历分析趋势失败: %w", err)
	}
	return out, nil
}

// queryErrorDistribution 查询错误码分布。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - f: [*AnalyticsFilter] 过滤条件
//
// 返回说明：
//   - [[]ErrorDistribution] 错误码分布（按次数倒序）
//   - [error] 执行失败时的错误
func (d *DB) queryErrorDistribution(
	ctx context.Context,
	f *AnalyticsFilter,
) ([]ErrorDistribution, error) {
	q := fmt.Sprintf(`
SELECT COALESCE(NULLIF(re.error_code, ''), 'unknown') AS code,
       count(*) AS cnt
FROM request_events re
WHERE re.status <> 'success'
  AND %s
GROUP BY code
ORDER BY cnt DESC
LIMIT 10`, analyticsWhereSuffix("re"))

	rows, err := d.pool.Query(ctx, q, f.TenantID, f.ModelSlug,
		nullTime(f.From), nullTime(f.To))
	if err != nil {
		return nil, fmt.Errorf("查询错误码分布失败: %w", err)
	}
	defer rows.Close()

	out := make([]ErrorDistribution, 0, 10)
	var total int64
	for rows.Next() {
		var e ErrorDistribution
		if err := rows.Scan(&e.ErrorCode, &e.Count); err != nil {
			return nil, fmt.Errorf("扫描错误码分布失败: %w", err)
		}
		total += e.Count
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历错误码分布失败: %w", err)
	}
	if total > 0 {
		for i := range out {
			out[i].Ratio = float64(out[i].Count) / float64(total)
		}
	}
	return out, nil
}

// queryModelHealth 查询各模型的健康度。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - f: [*AnalyticsFilter] 过滤条件
//
// 返回说明：
//   - [[]ModelHealth] 模型健康度列表（按请求数倒序）
//   - [error] 执行失败时的错误
func (d *DB) queryModelHealth(
	ctx context.Context,
	f *AnalyticsFilter,
) ([]ModelHealth, error) {
	// NOTE: 同样用 LATERAL 子查询取 Token 与缓存命中，
	// 避免一个请求多次尝试时请求数被放大。
	q := fmt.Sprintf(`
SELECT COALESCE(NULLIF(re.model_slug, ''), '(未指定)') AS slug,
       count(*) AS requests,
       count(*) FILTER (WHERE re.status <> 'success') AS errors,
       COALESCE(round(avg(re.latency_ms)), 0),
       COALESCE(round(percentile_cont(0.95)
           WITHIN GROUP (ORDER BY re.latency_ms)), 0),
       COALESCE(sum(agg.cache_hits), 0),
       COALESCE(sum(agg.cost_amount), 0)
FROM request_events re
LEFT JOIN LATERAL (
    SELECT count(*) FILTER (WHERE u.deployment_name = 'cache') AS cache_hits,
           COALESCE(sum(c.cost_amount), 0) AS cost_amount
    FROM usage_records u
    LEFT JOIN cost_records c ON c.usage_id = u.id
    WHERE u.request_id = re.request_id
) agg ON TRUE
WHERE %s
GROUP BY slug
ORDER BY requests DESC
LIMIT 20`, analyticsWhereSuffix("re"))

	rows, err := d.pool.Query(ctx, q, f.TenantID, f.ModelSlug,
		nullTime(f.From), nullTime(f.To))
	if err != nil {
		return nil, fmt.Errorf("查询模型健康度失败: %w", err)
	}
	defer rows.Close()

	out := make([]ModelHealth, 0, 20)
	for rows.Next() {
		var m ModelHealth
		if err := rows.Scan(&m.ModelSlug, &m.Requests, &m.Errors,
			&m.AvgLatencyMs, &m.P95LatencyMs,
			&m.CacheHitRequests, &m.CostAmount); err != nil {
			return nil, fmt.Errorf("扫描模型健康度失败: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历模型健康度失败: %w", err)
	}

	for i := range out {
		m := &out[i]
		if m.Requests > 0 {
			m.ErrorRate = float64(m.Errors) / float64(m.Requests)
			m.CacheHitRate = float64(m.CacheHitRequests) / float64(m.Requests)
		}
		m.HealthScore = computeHealthScore(m.ErrorRate, m.P95LatencyMs)
	}
	return out, nil
}

// computeHealthScore 计算模型健康度评分。
//
// 参数说明：
//   - errorRate: [float64] 失败率（0-1）
//   - p95LatencyMs: [int64] P95 延迟（毫秒）
//
// 返回说明：
//   - [float64] 评分（0-100）
//
// 说明:
//
//	失败率占 60 分：每 1% 失败率扣 0.6 分；
//	延迟占 40 分：P95 超过 5 秒开始扣分，每超出 1 秒扣 4 分。
//
//	这是「相对排序」用的参考分，不是 SLA 承诺——
//	不同业务的延迟基线差异很大，跨业务比分数没有意义。
func computeHealthScore(errorRate float64, p95LatencyMs int64) float64 {
	score := 100.0

	// 失败率扣分：1% 失败率扣 0.6 分。
	score -= errorRate * 100 * 0.6

	// 延迟扣分：超过 5 秒起算，每秒扣 4 分。
	const latencyBaselineMs = 5000
	if p95LatencyMs > latencyBaselineMs {
		over := float64(p95LatencyMs-latencyBaselineMs) / 1000
		score -= over * 4
	}

	if score < 0 {
		return 0
	}
	if score > 100 {
		return 100
	}
	return score
}
