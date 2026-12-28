package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// AlertRule 是告警规则的数据模型。
//
// 说明：
//
//	规则绑定主体沿用 budgets 的多态口径（tenant/department/project/application），
//	本期实现 metric = budget_usage（预算用量百分比预警）。
type AlertRule struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// TenantID 是所属租户。
	TenantID int64 `json:"tenant_id"`
	// SubjectType 是主体类型。
	SubjectType string `json:"subject_type"`
	// SubjectID 是主体 ID。
	SubjectID int64 `json:"subject_id"`
	// Metric 是监控指标类型，本期固定 budget_usage。
	Metric string `json:"metric"`
	// ThresholdPct 是触发阈值百分比（80 = 用量达限额 80%）。
	ThresholdPct int `json:"threshold_pct"`
	// Severity 是告警级别：info/warning/critical。
	Severity string `json:"severity"`
	// Enabled 是是否参与评估。
	Enabled bool `json:"enabled"`
	// Description 是描述。
	Description string `json:"description"`
	// LastFiredAt 是最近一次触发时刻，未触发过为空。
	LastFiredAt *time.Time `json:"last_fired_at"`
	// CreatedAt 是创建时间。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 是最后修改时间。
	UpdatedAt time.Time `json:"updated_at"`
}

// AlertEvent 是告警事件的数据模型（落 0004 的 alerts 表）。
type AlertEvent struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// TenantID 是所属租户。
	TenantID int64 `json:"tenant_id"`
	// AlertType 是告警类型（规则触发为 budget_usage）。
	AlertType string `json:"alert_type"`
	// Title 是告警标题（alerts.title NOT NULL）。
	Title string `json:"title"`
	// Severity 是告警级别：info/warning/critical。
	Severity string `json:"severity"`
	// Detail 是告警详情（用量、限额、占比等）。
	Detail map[string]any `json:"detail"`
	// Status 是处理状态：open/resolved。
	Status string `json:"status"`
	// RuleID 是触发规则 ID，手动创建的告警为 0。
	RuleID int64 `json:"rule_id"`
	// DayKey 是触发日 YYYYMMDD（同规则同日去重键）。
	DayKey string `json:"day_key"`
	// CreatedAt 是触发时间。
	CreatedAt time.Time `json:"created_at"`
	// ResolvedAt 是解决时间，未解决为空。
	ResolvedAt *time.Time `json:"resolved_at"`
}

// BudgetEvalRow 是预算预警评估的单行输入。
//
// 说明：
//
//	一条启用的 budget_usage 规则聚合成一行：
//	  - LimitSum 是该主体全部类别预算限额之和（预警用合并口径）
//	  - Weights 是计价权重，优先取 class='chat' 行的权重，
//	    无预算行时回退默认 {"input":1,"output":1,"cached":0}
type BudgetEvalRow struct {
	// RuleID 是告警规则 ID。
	RuleID int64
	// TenantID 是所属租户。
	TenantID int64
	// SubjectType 是主体类型。
	SubjectType string
	// SubjectID 是主体 ID。
	SubjectID int64
	// ThresholdPct 是触发阈值百分比。
	ThresholdPct int
	// Severity 是告警级别。
	Severity string
	// LimitSum 是预算限额合并值。
	LimitSum int64
	// Weights 是计价权重（input/output/cached）。
	Weights map[string]any
}

// UsageTotals 是当日原始 Token 用量合计。
type UsageTotals struct {
	// InputTokens 是输入 Token 合计。
	InputTokens int64
	// OutputTokens 是输出 Token 合计。
	OutputTokens int64
	// CachedTokens 是缓存命中 Token 合计。
	CachedTokens int64
}

// alertRuleColumns 是 AlertRule 查询列的统一顺序。
const alertRuleColumns = `
id, tenant_id, subject_type, subject_id, metric, threshold_pct,
severity, enabled, description, last_fired_at, created_at, updated_at`

// scanAlertRule 把一行扫描进 AlertRule。
//
// 参数说明：
//   - row: [pgx.Row] 单行结果（列顺序须与 alertRuleColumns 一致）
//
// 返回说明：
//   - [*AlertRule] 规则
//   - [error] 扫描失败时的错误
func scanAlertRule(row pgx.Row) (*AlertRule, error) {
	r := &AlertRule{}
	err := row.Scan(&r.ID, &r.TenantID, &r.SubjectType, &r.SubjectID,
		&r.Metric, &r.ThresholdPct, &r.Severity, &r.Enabled,
		&r.Description, &r.LastFiredAt, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// ListAlertRules 列出告警规则。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示不限（平台管理员视角）
//
// 返回说明：
//   - [[]AlertRule] 规则列表
//   - [error] 执行失败时的错误
func (d *DB) ListAlertRules(
	ctx context.Context,
	tenantID int64,
) ([]AlertRule, error) {
	const q = `
SELECT ` + alertRuleColumns + `
FROM alert_rules
WHERE ($1 = 0 OR tenant_id = $1)
ORDER BY tenant_id, subject_type, subject_id`
	rows, err := d.pool.Query(ctx, q, tenantID)
	if err != nil {
		return nil, fmt.Errorf("查询告警规则失败: %w", err)
	}
	defer rows.Close()

	out := make([]AlertRule, 0, 16)
	for rows.Next() {
		r := &AlertRule{}
		if err := rows.Scan(&r.ID, &r.TenantID, &r.SubjectType, &r.SubjectID,
			&r.Metric, &r.ThresholdPct, &r.Severity, &r.Enabled,
			&r.Description, &r.LastFiredAt, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, fmt.Errorf("扫描告警规则失败: %w", err)
		}
		out = append(out, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历告警规则失败: %w", err)
	}
	return out, nil
}

// UpsertAlertRule 创建或更新告警规则。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - r: [*AlertRule] 规则；ID=0 表示新建，其余字段以传入值为准
//
// 返回说明：
//   - [*AlertRule] 保存后的规则
//   - [error] 主体无对应预算行返回 ErrNotFound
//
// 说明：
//
//	告警必须挂在已配置预算的主体上才有评估意义，
//	因此新建时校验 budgets 存在同主体行，避免「空转规则」。
//	梯度告警（P6-1）：唯一键含 threshold_pct，同主体同指标可配
//	多条不同阈值的规则（如 80 预警 + 100 红线）各自独立评估与去重；
//	同主体同指标同阈值已存在时覆盖更新（对齐 budgets 的 upsert 语义），
//	调用方（如启停开关）无需先查询 ID 再提交。
func (d *DB) UpsertAlertRule(ctx context.Context, r *AlertRule) (*AlertRule, error) {
	if r.Metric == "" {
		r.Metric = "budget_usage"
	}
	if r.ID == 0 {
		// 新建：先确认同主体已配置预算，再插入规则。
		var exists bool
		if err := d.pool.QueryRow(ctx, `
SELECT EXISTS (
    SELECT 1 FROM budgets
    WHERE tenant_id = $1 AND subject_type = $2 AND subject_id = $3
)`, r.TenantID, r.SubjectType, r.SubjectID).Scan(&exists); err != nil {
			return nil, fmt.Errorf("校验预算主体失败: %w", err)
		}
		if !exists {
			return nil, ErrNotFound
		}
		const q = `
INSERT INTO alert_rules (tenant_id, subject_type, subject_id, metric,
                         threshold_pct, severity, enabled, description)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (tenant_id, subject_type, subject_id, metric, threshold_pct)
DO UPDATE SET severity = EXCLUDED.severity,
              enabled = EXCLUDED.enabled,
              description = EXCLUDED.description,
              updated_at = now()
RETURNING ` + alertRuleColumns
		row := d.pool.QueryRow(ctx, q, r.TenantID, r.SubjectType, r.SubjectID,
			r.Metric, r.ThresholdPct, r.Severity, r.Enabled, r.Description)
		out, err := scanAlertRule(row)
		if err != nil {
			return nil, wrapWriteError(err, "创建告警规则失败")
		}
		return out, nil
	}

	// 更新：按 ID 覆盖可编辑字段。
	const q = `
UPDATE alert_rules
SET threshold_pct = $2, severity = $3, enabled = $4, description = $5
WHERE id = $1
RETURNING ` + alertRuleColumns
	out, err := scanAlertRule(d.pool.QueryRow(ctx, q,
		r.ID, r.ThresholdPct, r.Severity, r.Enabled, r.Description))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, wrapWriteError(err, "更新告警规则失败")
	}
	return out, nil
}

// GetAlertRule 按 ID 查告警规则。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 规则 ID
//
// 返回说明：
//   - [*AlertRule] 规则
//   - [error] 不存在返回 ErrNotFound
func (d *DB) GetAlertRule(ctx context.Context, id int64) (*AlertRule, error) {
	out, err := scanAlertRule(d.pool.QueryRow(ctx, `
SELECT `+alertRuleColumns+`
FROM alert_rules WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询告警规则失败: %w", err)
	}
	return out, nil
}

// DeleteAlertRule 删除告警规则。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 规则 ID
//
// 返回说明：
//   - [error] 不存在返回 ErrNotFound
//
// 说明：
//
//	alerts.rule_id 是 ON DELETE SET NULL，
//	删除规则后历史事件保留但脱钩，不阻塞删除。
func (d *DB) DeleteAlertRule(ctx context.Context, id int64) error {
	ct, err := d.pool.Exec(ctx, `DELETE FROM alert_rules WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("删除告警规则失败: %w", err)
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListAlertEvents 分页列出告警事件。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示不限
//   - status: [string] 处理状态过滤，空表示全部
//   - limit: [int] 页大小
//   - offset: [int] 偏移量
//
// 返回说明：
//   - [[]AlertEvent] 事件列表
//   - [int] 总条数
//   - [error] 执行失败时的错误
func (d *DB) ListAlertEvents(
	ctx context.Context,
	tenantID int64,
	status string,
	limit, offset int,
) ([]AlertEvent, int, error) {
	var total int
	if err := d.pool.QueryRow(ctx, `
SELECT count(*)
FROM alerts
WHERE ($1 = 0 OR tenant_id = $1)
  AND ($2 = '' OR status = $2)`, tenantID, status).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("统计告警事件失败: %w", err)
	}

	const q = `
SELECT id, tenant_id, alert_type, title, severity, detail, status,
       COALESCE(rule_id, 0), day_key, created_at, resolved_at
FROM alerts
WHERE ($1 = 0 OR tenant_id = $1)
  AND ($2 = '' OR status = $2)
ORDER BY created_at DESC, id DESC
LIMIT $3 OFFSET $4`
	rows, err := d.pool.Query(ctx, q, tenantID, status, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("查询告警事件失败: %w", err)
	}
	defer rows.Close()

	out := make([]AlertEvent, 0, limit)
	for rows.Next() {
		var (
			e       AlertEvent
			rawJSON []byte
		)
		if err := rows.Scan(&e.ID, &e.TenantID, &e.AlertType, &e.Title,
			&e.Severity, &rawJSON, &e.Status, &e.RuleID, &e.DayKey,
			&e.CreatedAt, &e.ResolvedAt); err != nil {
			return nil, 0, fmt.Errorf("扫描告警事件失败: %w", err)
		}
		// detail 是 JSONB，空对象时保持空 map，前端拿到稳定结构。
		e.Detail = map[string]any{}
		if len(rawJSON) > 0 {
			if err := json.Unmarshal(rawJSON, &e.Detail); err != nil {
				return nil, 0, fmt.Errorf("解析告警详情失败: %w", err)
			}
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("遍历告警事件失败: %w", err)
	}
	return out, total, nil
}

// ResolveAlertEventInTenant 将告警事件标记为已解决（限定租户边界）。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 事件 ID
//   - tenantID: [int64] 租户边界；0 表示不限（平台管理员）
//
// 返回说明：
//   - [bool] 是否成功更新（false = 事件不存在、跨租户或已非 open）
//
// 说明：
//
//	把租户过滤放进 UPDATE 的 WHERE，
//	跨租户的 event_id 命中 0 行，天然不泄露存在性。
func (d *DB) ResolveAlertEventInTenant(
	ctx context.Context, id, tenantID int64,
) (bool, error) {
	ct, err := d.pool.Exec(ctx, `
UPDATE alerts SET status = 'resolved', resolved_at = now()
WHERE id = $1 AND status = 'open' AND ($2 = 0 OR tenant_id = $2)`, id, tenantID)
	if err != nil {
		return false, fmt.Errorf("处理告警事件失败: %w", err)
	}
	return ct.RowsAffected() > 0, nil
}

// LoadBudgetEvalRows 加载启用的预算预警规则及聚合限额。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [[]BudgetEvalRow] 评估输入行（每条启用规则一行）
//   - [error] 执行失败时的错误
//
// 说明：
//
//	预算表按 class 分行存储限额，预警用合并口径：
//	  - LimitSum = 同主体全部 class 的 limit_amount 之和
//	  - Weights 优先取 class='chat' 行，缺失时用默认权重
//	与数据面 per-class 精确硬限不同，这里是提前量预警。
func (d *DB) LoadBudgetEvalRows(ctx context.Context) ([]BudgetEvalRow, error) {
	const q = `
SELECT ar.id, ar.tenant_id, ar.subject_type, ar.subject_id,
       ar.threshold_pct, ar.severity,
       COALESCE(SUM(b.limit_amount), 0),
       COALESCE(
           (SELECT b2.weights FROM budgets b2
            WHERE b2.tenant_id = ar.tenant_id
              AND b2.subject_type = ar.subject_type
              AND b2.subject_id = ar.subject_id
              AND b2.class = 'chat'
            LIMIT 1),
           '{"input":1,"output":1,"cached":0}'::jsonb)
FROM alert_rules ar
LEFT JOIN budgets b
    ON b.tenant_id = ar.tenant_id
   AND b.subject_type = ar.subject_type
   AND b.subject_id = ar.subject_id
WHERE ar.enabled = TRUE AND ar.metric = 'budget_usage'
GROUP BY ar.id, ar.tenant_id, ar.subject_type, ar.subject_id,
         ar.threshold_pct, ar.severity
ORDER BY ar.id`
	rows, err := d.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("加载预算预警规则失败: %w", err)
	}
	defer rows.Close()

	out := make([]BudgetEvalRow, 0, 16)
	for rows.Next() {
		var (
			row        BudgetEvalRow
			rawWeights []byte
		)
		if err := rows.Scan(&row.RuleID, &row.TenantID, &row.SubjectType,
			&row.SubjectID, &row.ThresholdPct, &row.Severity,
			&row.LimitSum, &rawWeights); err != nil {
			return nil, fmt.Errorf("扫描预算预警规则失败: %w", err)
		}
		// 权重 JSONB 解析失败不致命：回退默认权重并继续。
		row.Weights = map[string]any{"input": 1, "output": 1, "cached": 0}
		if len(rawWeights) > 0 {
			_ = json.Unmarshal(rawWeights, &row.Weights)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历预算预警规则失败: %w", err)
	}
	return out, nil
}

// LoadDayUsage 查询主体当日原始 Token 用量合计。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID
//   - subjectType: [string] 主体类型
//   - subjectID: [int64] 主体 ID
//
// 返回说明：
//   - [*UsageTotals] 当日用量合计
//   - [error] 执行失败时的错误
//
// 说明：
//
//	usage_records 是「单次尝试」粒度且无主体维度，
//	主体归属在 request_events（request_id 唯一），
//	JOIN 后对 usage 行求和不会重复计数。
//	tenant 级主体直接聚合 usage_records，无需 JOIN。
func (d *DB) LoadDayUsage(
	ctx context.Context,
	tenantID int64,
	subjectType string,
	subjectID int64,
) (*UsageTotals, error) {
	t := &UsageTotals{}
	var err error
	if subjectType == "tenant" {
		err = d.pool.QueryRow(ctx, `
SELECT COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
       COALESCE(SUM(cached_tokens), 0)
FROM usage_records
WHERE tenant_id = $1
  AND occurred_at >= date_trunc('day', now())`,
			tenantID).Scan(&t.InputTokens, &t.OutputTokens, &t.CachedTokens)
	} else {
		err = d.pool.QueryRow(ctx, `
SELECT COALESCE(SUM(ur.input_tokens), 0), COALESCE(SUM(ur.output_tokens), 0),
       COALESCE(SUM(ur.cached_tokens), 0)
FROM usage_records ur
JOIN request_events re
    ON re.request_id = ur.request_id AND re.tenant_id = ur.tenant_id
WHERE ur.tenant_id = $1
  AND re.subject_type = $2 AND re.subject_id = $3
  AND ur.occurred_at >= date_trunc('day', now())`,
			tenantID, subjectType, subjectID).
			Scan(&t.InputTokens, &t.OutputTokens, &t.CachedTokens)
	}
	if err != nil {
		return nil, fmt.Errorf("查询当日用量失败: %w", err)
	}
	return t, nil
}

// RecordAlertEvent 写入规则触发的告警事件（同规则同日去重）。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - ruleID: [int64] 触发规则 ID
//   - tenantID: [int64] 租户 ID
//   - title: [string] 告警标题
//   - severity: [string] 告警级别
//   - detail: [map[string]any] 告警详情
//   - dayKey: [string] 触发日 YYYYMMDD
//
// 返回说明：
//   - [bool] 是否新写入了事件（false 表示当天已报过，被唯一索引去重）
//   - [error] 执行失败时的错误
//
// 说明：
//
//	uq_alerts_rule_day 部分唯一索引兜底去重，
//	评估器重复触发不会刷屏；写入成功时同步刷新规则 last_fired_at。
func (d *DB) RecordAlertEvent(
	ctx context.Context,
	ruleID, tenantID int64,
	title, severity string,
	detail map[string]any,
	dayKey string,
) (bool, error) {
	detailJSON, err := json.Marshal(detail)
	if err != nil {
		return false, fmt.Errorf("序列化告警详情失败: %w", err)
	}
	// ON CONFLICT 目标须匹配部分唯一索引的谓词才能命中去重。
	ct, err := d.pool.Exec(ctx, `
INSERT INTO alerts (tenant_id, alert_type, severity, title, detail, status,
                    rule_id, day_key)
VALUES ($1, 'budget_usage', $2, $3, $4::jsonb, 'open', $5, $6)
ON CONFLICT (rule_id, day_key) WHERE rule_id IS NOT NULL DO NOTHING`,
		tenantID, severity, title, string(detailJSON), ruleID, dayKey)
	if err != nil {
		return false, fmt.Errorf("写入告警事件失败: %w", err)
	}
	inserted := ct.RowsAffected() > 0
	if inserted {
		if _, err := d.pool.Exec(ctx, `
UPDATE alert_rules SET last_fired_at = now() WHERE id = $1`, ruleID); err != nil {
			return true, fmt.Errorf("刷新规则触发时间失败: %w", err)
		}
	}
	return inserted, nil
}
