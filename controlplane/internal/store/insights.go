package store

import (
	"context"
	"fmt"
	"time"
)

// UsageSummary 是用量汇总的一行。
type UsageSummary struct {
	// Bucket 是时间桶标签（如 2026-12-21 或 2026-12-21 14:00）。
	Bucket string `json:"bucket"`
	// ModelSlug 是模型标识。
	ModelSlug string `json:"model_slug"`
	// RequestCount 是请求数。
	RequestCount int64 `json:"request_count"`
	// InputTokens 是输入 Token 总量。
	InputTokens int64 `json:"input_tokens"`
	// OutputTokens 是输出 Token 总量。
	OutputTokens int64 `json:"output_tokens"`
	// CachedTokens 是缓存读（命中上游缓存）Token 总量。
	CachedTokens int64 `json:"cached_tokens"`
	// CacheWriteTokens 是缓存写（新建上游缓存）Token 总量。
	//
	// NOTE: 与 CachedTokens 分开统计，因为两者单价不同
	//（读 ≈0.1 倍输入价，写 ≈1.25 倍输入价）。
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	// TotalTokens 是 Token 总量。
	TotalTokens int64 `json:"total_tokens"`
	// ErrorCount 是失败请求数。
	ErrorCount int64 `json:"error_count"`
	// AvgLatencyMs 是平均延迟（毫秒）。
	AvgLatencyMs int64 `json:"avg_latency_ms"`
	// P95LatencyMs 是 P95 延迟（毫秒）。
	P95LatencyMs int64 `json:"p95_latency_ms"`
}

// CostSummary 是成本汇总的一行。
type CostSummary struct {
	// Bucket 是时间桶标签。
	Bucket string `json:"bucket"`
	// ModelSlug 是模型标识。
	ModelSlug string `json:"model_slug"`
	// RequestCount 是产生成本的请求数。
	RequestCount int64 `json:"request_count"`
	// CostAmount 是成本金额，单位「分」。
	CostAmount float64 `json:"cost_amount"`
	// Currency 是币种。
	Currency string `json:"currency"`
}

// UsageFilter 是用量查询过滤条件。
type UsageFilter struct {
	// TenantID 是租户 ID，0 表示不限。
	TenantID int64
	// SubjectType 是主体类型，空表示不限。
	SubjectType string
	// SubjectID 是主体 ID，0 表示不限。
	SubjectID int64
	// ModelSlug 是模型标识，空表示不限。
	ModelSlug string
	// From 是起始时间，零值表示不限。
	From time.Time
	// To 是结束时间，零值表示不限。
	To time.Time
	// Interval 是时间桶粒度：hour / day。
	Interval string
	// Limit 是返回行数上限。
	Limit int
}

// UsageStats 是一次用量查询的结果集。
type UsageStats struct {
	// Summary 是按时间桶与模型聚合的明细。
	Summary []UsageSummary `json:"summary"`
	// TotalRequests 是区间内总请求数。
	TotalRequests int64 `json:"total_requests"`
	// TotalInputTokens 是区间内总输入 Token。
	TotalInputTokens int64 `json:"total_input_tokens"`
	// TotalOutputTokens 是区间内总输出 Token。
	TotalOutputTokens int64 `json:"total_output_tokens"`
	// TotalCostAmount 是区间内总成本，单位「分」。
	TotalCostAmount float64 `json:"total_cost_amount"`
}

// QueryUsage 查询用量统计。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - f: [*UsageFilter] 过滤条件
//
// 返回说明：
//   - [*UsageStats] 用量统计结果
//   - [error] 执行失败时的错误
//
// 说明：
//
//	请求数与错误数来自 request_events（逻辑请求粒度），
//	Token 来自 usage_records（单次尝试粒度），
//	成本来自 cost_records（核算结果快照）。
//	三者按时间桶与模型对齐后合并。
func (d *DB) QueryUsage(
	ctx context.Context,
	f *UsageFilter,
) (*UsageStats, error) {
	interval := f.Interval
	if interval != "hour" && interval != "day" {
		interval = "day"
	}
	limit := f.Limit
	if limit <= 0 || limit > 1000 {
		limit = 200
	}

	// 说明：桶标签用 to_char 格式化，避免时区歧义。
	//   hour 粒度 → 'YYYY-MM-DD HH24:00'
	//   day  粒度 → 'YYYY-MM-DD'
	bucketExpr := `to_char(re.occurred_at, 'YYYY-MM-DD')`
	if interval == "hour" {
		bucketExpr = `to_char(re.occurred_at, 'YYYY-MM-DD HH24:00')`
	}

	const q = `
SELECT %s AS bucket,
       re.model_slug,
       count(*) AS request_count,
       count(*) FILTER (WHERE re.status <> 'success') AS error_count,
       COALESCE(sum(u.input_tokens), 0) AS input_tokens,
       COALESCE(sum(u.output_tokens), 0) AS output_tokens,
       COALESCE(sum(u.cached_tokens), 0) AS cached_tokens,
       COALESCE(sum(u.cache_write_tokens), 0) AS cache_write_tokens,
       COALESCE(round(avg(re.latency_ms)), 0) AS avg_latency_ms,
       COALESCE(round(percentile_cont(0.95)
           WITHIN GROUP (ORDER BY re.latency_ms)), 0) AS p95_latency_ms
FROM request_events re
LEFT JOIN usage_records u ON u.request_id = re.request_id
WHERE ($1 = 0 OR re.tenant_id = $1)
  AND ($2 = '' OR re.subject_type = $2)
  AND ($3 = 0 OR re.subject_id = $3)
  AND ($4 = '' OR re.model_slug = $4)
  AND ($5::timestamptz IS NULL OR re.occurred_at >= $5)
  AND ($6::timestamptz IS NULL OR re.occurred_at < $6)
GROUP BY bucket, re.model_slug
ORDER BY bucket DESC, re.model_slug
LIMIT $7`

	rows, err := d.pool.Query(ctx, fmt.Sprintf(q, bucketExpr),
		f.TenantID, f.SubjectType, f.SubjectID, f.ModelSlug,
		nullTime(f.From), nullTime(f.To), limit)
	if err != nil {
		return nil, fmt.Errorf("查询用量统计失败: %w", err)
	}
	defer rows.Close()

	out := &UsageStats{Summary: make([]UsageSummary, 0, 32)}
	for rows.Next() {
		var u UsageSummary
		if err := rows.Scan(&u.Bucket, &u.ModelSlug, &u.RequestCount,
			&u.ErrorCount, &u.InputTokens, &u.OutputTokens, &u.CachedTokens,
			&u.CacheWriteTokens,
			&u.AvgLatencyMs, &u.P95LatencyMs); err != nil {
			return nil, fmt.Errorf("扫描用量统计失败: %w", err)
		}
		u.TotalTokens = u.InputTokens + u.OutputTokens
		out.TotalRequests += u.RequestCount
		out.TotalInputTokens += u.InputTokens
		out.TotalOutputTokens += u.OutputTokens
		out.Summary = append(out.Summary, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历用量统计失败: %w", err)
	}

	// 成本单独聚合（表结构不同，无法与上面合并）。
	costs, err := d.queryCostSummary(ctx, f)
	if err != nil {
		return nil, err
	}
	out.TotalCostAmount = costs
	return out, nil
}

// queryCostSummary 查询成本汇总。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - f: [*UsageFilter] 过滤条件
//
// 返回说明：
//   - [float64] 总成本金额，单位「分」
//   - [error] 执行失败时的错误
func (d *DB) queryCostSummary(
	ctx context.Context,
	f *UsageFilter,
) (float64, error) {
	const q = `
SELECT COALESCE(sum(cost_amount), 0)
FROM cost_records
WHERE ($1 = 0 OR tenant_id = $1)
  AND ($2 = '' OR subject_type = $2)
  AND ($3 = 0 OR subject_id = $3)
  AND ($4 = '' OR model_slug = $4)
  AND ($5::timestamptz IS NULL OR occurred_at >= $5)
  AND ($6::timestamptz IS NULL OR occurred_at < $6)`

	var total float64
	err := d.pool.QueryRow(ctx, q, f.TenantID, f.SubjectType, f.SubjectID,
		f.ModelSlug, nullTime(f.From), nullTime(f.To)).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("查询成本汇总失败: %w", err)
	}
	return total, nil
}

// ListCostRecords 列出成本明细。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示不限
//   - limit: [int] 返回行数上限
//
// 返回说明：
//   - [[]map[string]any] 成本明细列表
//   - [error] 执行失败时的错误
func (d *DB) ListCostRecords(
	ctx context.Context,
	tenantID int64,
	limit int,
	offset int,
) ([]map[string]any, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	const q = `
SELECT c.id, c.request_id, c.model_slug, c.price_version,
       c.cost_amount, c.currency, c.subject_type, c.subject_id,
       c.occurred_at, COALESCE(c.tenant_id, 0)
FROM cost_records c
WHERE ($1 = 0 OR c.tenant_id = $1)
ORDER BY c.occurred_at DESC, c.id DESC
LIMIT $2 OFFSET $3`
	rows, err := d.pool.Query(ctx, q, tenantID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("查询成本明细失败: %w", err)
	}
	defer rows.Close()

	out := make([]map[string]any, 0, limit)
	for rows.Next() {
		var id, priceVersion, subjectID int64
		var requestID, modelSlug, currency, subjectType string
		var amount float64
		var occurredAt time.Time
		// tenant_id 允许为空（凭证未归属任何企业），扫描时用 COALESCE 转 0。
		var costTenantID int64
		if err := rows.Scan(&id, &requestID, &modelSlug, &priceVersion,
			&amount, &currency, &subjectType, &subjectID,
			&occurredAt, &costTenantID); err != nil {
			return nil, fmt.Errorf("扫描成本明细失败: %w", err)
		}
		out = append(out, map[string]any{
			"id":            id,
			"request_id":    requestID,
			"model_slug":    modelSlug,
			"price_version": priceVersion,
			"cost_amount":   amount,
			"currency":      currency,
			"subject_type":  subjectType,
			"subject_id":    subjectID,
			"occurred_at":   occurredAt,
			// tenant_id 让调用方能核对成本归属的企业。
			"tenant_id": costTenantID,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历成本明细失败: %w", err)
	}
	return out, nil
}

// ListRequestEvents 列出调用事件明细。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示不限
//   - limit: [int] 返回行数上限（>500 按 500，<=0 按 100）
//   - offset: [int] 翻页偏移量，0 表示从头开始
//   - status: [string] 事件状态筛选（如 "ok"/"error"），空表示不限
//   - model: [string] 模型名精确筛选，空表示不限
//
// 返回说明：
//   - [[]map[string]any] 事件列表
//   - [error] 执行失败时的错误
func (d *DB) ListRequestEvents(
	ctx context.Context,
	tenantID int64,
	limit int,
	offset int,
	status string,
	model string,
) ([]map[string]any, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	const q = `
SELECT id, request_id, model_slug, status, http_status,
       latency_ms, ttft_ms, attempt_count, error_code,
       subject_type, subject_id, occurred_at, COALESCE(tenant_id, 0)
FROM request_events
WHERE ($1 = 0 OR tenant_id = $1)
  AND ($3 = '' OR status = $3)
  AND ($4 = '' OR model_slug = $4)
ORDER BY occurred_at DESC, id DESC
LIMIT $2 OFFSET $5`
	rows, err := d.pool.Query(ctx, q, tenantID, limit, status, model, offset)
	if err != nil {
		return nil, fmt.Errorf("查询调用事件失败: %w", err)
	}
	defer rows.Close()

	out := make([]map[string]any, 0, limit)
	for rows.Next() {
		var id, httpStatus, latencyMs, ttftMs, attemptCount, subjectID int64
		var requestID, modelSlug, status, errorCode, subjectType string
		var occurredAt time.Time
		// tenant_id 允许为空（凭证未归属任何企业），
		// 扫描时用 COALESCE 转成 0，避免 NULL 扫进非空指针报错。
		var eventTenantID int64
		if err := rows.Scan(&id, &requestID, &modelSlug, &status, &httpStatus,
			&latencyMs, &ttftMs, &attemptCount, &errorCode,
			&subjectType, &subjectID, &occurredAt, &eventTenantID); err != nil {
			return nil, fmt.Errorf("扫描调用事件失败: %w", err)
		}
		out = append(out, map[string]any{
			"id":            id,
			"request_id":    requestID,
			"model_slug":    modelSlug,
			"status":        status,
			"http_status":   httpStatus,
			"latency_ms":    latencyMs,
			"ttft_ms":       ttftMs,
			"attempt_count": attemptCount,
			"error_code":    errorCode,
			"subject_type":  subjectType,
			"subject_id":    subjectID,
			"occurred_at":   occurredAt,
			// tenant_id 让调用方能核对事件归属的企业。
			"tenant_id": eventTenantID,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历调用事件失败: %w", err)
	}
	return out, nil
}

// AttemptStep 是 Fallback 降级链上的单次尝试明细。
//
// 说明：
//
//	来源是 usage_records（单次尝试粒度，attempt_id 唯一）。
//	同一 request_id 的多行按时间升序排列后，
//	正好构成「第 1 次尝试挂在哪 → 第 2 次换到哪 → 最终结果」的完整链路。
type AttemptStep struct {
	// AttemptID 是单次尝试 ID。
	AttemptID string `json:"attempt_id"`
	// ProviderSlug 是供应商标识。
	ProviderSlug string `json:"provider_slug"`
	// DeploymentName 是部署名。
	DeploymentName string `json:"deployment_name"`
	// HTTPStatus 是本次尝试的 HTTP 状态码，0 表示未到达上游。
	HTTPStatus int `json:"http_status"`
	// ErrorCode 是错误码，空表示本次成功。
	ErrorCode string `json:"error_code"`
	// LatencyMs 是本次尝试耗时。
	LatencyMs int `json:"latency_ms"`
	// InputTokens / OutputTokens / CachedTokens 是本次真实用量。
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	CachedTokens int64 `json:"cached_tokens"`
	// MeasurementType 是测量类型：ACTUAL / ESTIMATED / UNKNOWN。
	MeasurementType string `json:"measurement_type"`
	// OccurredAt 是本次尝试发生时刻。
	OccurredAt time.Time `json:"occurred_at"`
}

// GetRequestAttempts 按 request_id 查询 Fallback 降级链明细。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，>0 时强制过滤（越权防护）
//   - requestID: [string] 逻辑请求 ID
//
// 返回说明：
//   - []*AttemptStep 按发生时间升序的尝试列表
//   - [error] 查询失败时的错误
//
// 说明：
//
//	tenantID 为 0 时返回该 request_id 的全部尝试（管理员视角）；
//	tenantID > 0 时只返回归属该租户的尝试——
//	request_id 是调用方可见的标识，必须防止跨租户探查他人链路。
func (d *DB) GetRequestAttempts(
	ctx context.Context,
	tenantID int64,
	requestID string,
) ([]*AttemptStep, error) {
	const q = `
SELECT attempt_id, provider_slug, deployment_name, http_status, error_code,
       latency_ms, input_tokens, output_tokens, cached_tokens,
       measurement_type, occurred_at
FROM usage_records
WHERE request_id = $1
  AND ($2 = 0 OR tenant_id = $2)
ORDER BY occurred_at ASC, id ASC`
	rows, err := d.pool.Query(ctx, q, requestID, tenantID)
	if err != nil {
		return nil, fmt.Errorf("查询尝试链失败: %w", err)
	}
	defer rows.Close()

	out := make([]*AttemptStep, 0, 4)
	for rows.Next() {
		s := &AttemptStep{}
		if err := rows.Scan(&s.AttemptID, &s.ProviderSlug, &s.DeploymentName,
			&s.HTTPStatus, &s.ErrorCode, &s.LatencyMs,
			&s.InputTokens, &s.OutputTokens, &s.CachedTokens,
			&s.MeasurementType, &s.OccurredAt); err != nil {
			return nil, fmt.Errorf("扫描尝试链失败: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历尝试链失败: %w", err)
	}
	return out, nil
}

// nullTime 把零值时间转为 NULL。
//
// 参数说明：
//   - t: [time.Time] 时间
//
// 返回说明：
//   - [*time.Time] 零值返回 nil，否则返回原值指针
//
// 说明：
//
//	SQL 里用 `$5::timestamptz IS NULL` 判断「不限时间」，
//	零值时间必须传 NULL 而不是零值时刻，
//	否则会被当成 0001-01-01 过滤掉所有数据。
func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// Overview 是控制台首页的概览指标。
type Overview struct {
	// TenantCount 是租户数量。
	TenantCount int64 `json:"tenant_count"`
	// UserCount 是用户数量。
	UserCount int64 `json:"user_count"`
	// PolicyCount 是策略数量。
	PolicyCount int64 `json:"policy_count"`
	// PublishedPolicyCount 是已发布策略数量。
	PublishedPolicyCount int64 `json:"published_policy_count"`
	// BudgetCount 是预算规则数量。
	BudgetCount int64 `json:"budget_count"`
	// ModelCount 是逻辑模型数量。
	ModelCount int64 `json:"model_count"`
	// DeploymentCount 是部署实例数量。
	DeploymentCount int64 `json:"deployment_count"`
	// RequestCount24h 是最近 24 小时请求数。
	RequestCount24h int64 `json:"request_count_24h"`
	// ErrorCount24h 是最近 24 小时失败请求数。
	ErrorCount24h int64 `json:"error_count_24h"`
	// TokenCount24h 是最近 24 小时 Token 总量。
	TokenCount24h int64 `json:"token_count_24h"`
	// CostAmount24h 是最近 24 小时成本，单位「分」。
	CostAmount24h float64 `json:"cost_amount_24h"`
	// AvgLatencyMs24h 是最近 24 小时平均延迟。
	AvgLatencyMs24h int64 `json:"avg_latency_ms_24h"`
}

// GetOverview 读取控制台概览指标。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示全平台
//
// 返回说明：
//   - [*Overview] 概览指标
//   - [error] 执行失败时的错误
//
// 说明：
//
//	所有计数都来自真实表数据，不做任何伪造；
//	区间统计基于 now() - interval '24 hours'。
func (d *DB) GetOverview(
	ctx context.Context,
	tenantID int64,
) (*Overview, error) {
	o := &Overview{}

	// 资源计数。
	const countQ = `
SELECT
  (SELECT count(*) FROM tenants
     WHERE ($1 = 0 OR id = $1)),
  (SELECT count(*) FROM users),
  (SELECT count(*) FROM policies
     WHERE ($1 = 0 OR tenant_id = $1)),
  (SELECT count(*) FROM policies
     WHERE ($1 = 0 OR tenant_id = $1) AND status = 'published'),
  (SELECT count(*) FROM budgets
     WHERE ($1 = 0 OR tenant_id = $1)),
  (SELECT count(*) FROM models),
  (SELECT count(*) FROM model_deployments)`
	if err := d.pool.QueryRow(ctx, countQ, tenantID).Scan(
		&o.TenantCount, &o.UserCount, &o.PolicyCount,
		&o.PublishedPolicyCount, &o.BudgetCount,
		&o.ModelCount, &o.DeploymentCount); err != nil {
		return nil, fmt.Errorf("查询概览计数失败: %w", err)
	}

	// 24 小时流量统计。
	const trafficQ = `
SELECT count(*),
       count(*) FILTER (WHERE re.status <> 'success'),
       COALESCE(sum(u.input_tokens + u.output_tokens), 0),
       COALESCE(round(avg(re.latency_ms)), 0)
FROM request_events re
LEFT JOIN usage_records u ON u.request_id = re.request_id
WHERE ($1 = 0 OR re.tenant_id = $1)
  AND re.occurred_at >= now() - interval '24 hours'`
	if err := d.pool.QueryRow(ctx, trafficQ, tenantID).Scan(
		&o.RequestCount24h, &o.ErrorCount24h,
		&o.TokenCount24h, &o.AvgLatencyMs24h); err != nil {
		return nil, fmt.Errorf("查询 24 小时流量失败: %w", err)
	}

	// 24 小时成本。
	const costQ = `
SELECT COALESCE(sum(cost_amount), 0)
FROM cost_records
WHERE ($1 = 0 OR tenant_id = $1)
  AND occurred_at >= now() - interval '24 hours'`
	if err := d.pool.QueryRow(ctx, costQ, tenantID).
		Scan(&o.CostAmount24h); err != nil {
		return nil, fmt.Errorf("查询 24 小时成本失败: %w", err)
	}

	return o, nil
}
