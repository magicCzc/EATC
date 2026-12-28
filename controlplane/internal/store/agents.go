package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// 本文件承载「智能体治理」的存储层实现（控制面侧起步）。
//
// 设计口径：
//   - 治理锚点从「审批一个服务」转向「标识每一个运行中的智能体」
//     （信通院《智能体治理研究报告(2026)》），
//     所以 agents 表是「登记表」而不是「审批表」：
//     它标识智能体是谁、归属谁、声明了什么权限范围。
//   - 事后完整行为审计落在 agent_audit_logs，
//     与网关 request_id 关联，形成「智能体 → 动作 → 请求」的链路。
//   - 声明不等于授权：declared_scopes 只是智能体的自述，
//     真正的放行仍由策略（policy_rules）与网关裁决。
//   - 租户隔离：所有跨表查询都用「($1 = 0 OR 别名.tenant_id = $1)」
//     形式，0 表示不限租户（平台管理员视角）。

// Agent 是智能体的数据模型。
type Agent struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// TenantID 是所属租户。
	TenantID int64 `json:"tenant_id"`
	// Slug 是租户内唯一的智能体标识（非人身份的载体）。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// Description 是描述。
	Description string `json:"description"`
	// OwnerUserID 是归属人用户 ID，0 表示暂未指定。
	OwnerUserID int64 `json:"owner_user_id"`
	// Status 是状态：active/disabled。
	Status string `json:"status"`
	// AgentType 是类型：chat/planner/tool_use。
	AgentType string `json:"agent_type"`
	// DeclaredScopes 是声明的权限范围。
	DeclaredScopes []string `json:"declared_scopes"`
	// ModelSlug 是使用的模型标识，空表示未指定。
	ModelSlug string `json:"model_slug"`
	// CreatedAt 是创建时间。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 是最后修改时间。
	UpdatedAt time.Time `json:"updated_at"`
}

// AgentAuditLog 是智能体行为审计流水的数据模型。
type AgentAuditLog struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// TenantID 是所属租户。
	TenantID int64 `json:"tenant_id"`
	// AgentID 是所属智能体。
	AgentID int64 `json:"agent_id"`
	// RequestID 是关联网关的请求 ID。
	RequestID string `json:"request_id"`
	// Action 是动作名。
	Action string `json:"action"`
	// Resource 是操作对象标识。
	Resource string `json:"resource"`
	// Result 是执行结果：success/failed/denied。
	Result string `json:"result"`
	// Detail 是动作详情。
	Detail map[string]any `json:"detail"`
	// LatencyMs 是动作耗时（毫秒）。
	LatencyMs int `json:"latency_ms"`
	// CreatedAt 是发生时间。
	CreatedAt time.Time `json:"created_at"`
}

// AgentAuditStats 是智能体行为统计结果。
type AgentAuditStats struct {
	// Total 是动作总数。
	Total int `json:"total"`
	// Success 是成功次数。
	Success int `json:"success"`
	// Failed 是失败次数。
	Failed int `json:"failed"`
	// Denied 是被拒次数。
	Denied int `json:"denied"`
	// SuccessRate 是成功率（0-100 的百分数）。
	SuccessRate float64 `json:"success_rate"`
	// AvgLatencyMs 是平均延迟（毫秒）。
	AvgLatencyMs float64 `json:"avg_latency_ms"`
}

// AgentUpdate 是智能体更新入参。
//
// 说明：
//
//	指针字段用于区分「没传这个字段」（保持原值）
//	与「显式传了空值」（清空该字段）。
type AgentUpdate struct {
	// Name 是新名称，nil 表示不修改。
	Name *string
	// Description 是新描述，nil 表示不修改。
	Description *string
	// Status 是新状态，nil 表示不修改。
	Status *string
	// DeclaredScopes 是新的声明权限范围，nil 表示不修改。
	DeclaredScopes *[]string
}

// agentColumns 是 Agent 查询列的统一顺序。
//
// 说明：
//
//	带 "a." 别名，用于 SELECT ... FROM agents a 这类带表别名的语句。
const agentColumns = `
a.id, a.tenant_id, a.slug, a.name, a.description,
COALESCE(a.owner_user_id, 0), a.status, a.agent_type, a.declared_scopes,
a.model_slug, a.created_at, a.updated_at`

// agentReturningColumns 是 INSERT/UPDATE ... RETURNING 用的列清单。
//
// IMPORTANT: 不能复用 agentColumns。
//
//	带表别名的列名（"a.id"）在 RETURNING 子句里无法解析——
//	RETURNING 子句没有 FROM 子句，别名不存在，
//	PostgreSQL 会报 "missing FROM-clause entry for table a"。
const agentReturningColumns = `
id, tenant_id, slug, name, description,
COALESCE(owner_user_id, 0), status, agent_type, declared_scopes,
model_slug, created_at, updated_at`

// scanAgent 把一行扫描进 Agent。
//
// 参数说明：
//   - row: [pgx.Row] 单行结果（列顺序须与 agentColumns 一致）
//
// 返回说明：
//   - [*Agent] 智能体
//   - [error] 扫描失败时的错误
func scanAgent(row pgx.Row) (*Agent, error) {
	a := &Agent{}
	var rawScopes []byte
	err := row.Scan(&a.ID, &a.TenantID, &a.Slug, &a.Name, &a.Description,
		&a.OwnerUserID, &a.Status, &a.AgentType, &rawScopes, &a.ModelSlug,
		&a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return nil, err
	}
	// declared_scopes 是 JSONB 字符串数组；解析失败不致命，回退为空数组，
	// 避免一条脏数据让整页列表查不出来。
	a.DeclaredScopes = []string{}
	if len(rawScopes) > 0 {
		if err := json.Unmarshal(rawScopes, &a.DeclaredScopes); err != nil {
			a.DeclaredScopes = []string{}
		}
	}
	return a, nil
}

// CreateAgent 注册智能体。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 所属租户 ID
//   - slug: [string] 租户内唯一的智能体标识
//   - name: [string] 显示名
//   - description: [string] 描述
//   - ownerUserID: [int64] 归属人用户 ID，0 表示暂未指定
//   - agentType: [string] 类型：chat/planner/tool_use
//   - declaredScopes: [[]string] 声明的权限范围
//   - modelSlug: [string] 使用的模型标识
//
// 返回说明：
//   - [*Agent] 新建的智能体
//   - [error] slug 冲突返回 ErrConflict
//
// 异常情况：
//   - 同一租户内 slug 重复：唯一约束冲突，包装为 ErrConflict。
func (d *DB) CreateAgent(
	ctx context.Context,
	tenantID int64,
	slug, name, description string,
	ownerUserID int64,
	agentType string,
	declaredScopes []string,
	modelSlug string,
) (*Agent, error) {
	if agentType == "" {
		agentType = "chat"
	}
	// declaredScopes 统一序列化成 JSONB 数组写入，
	// 空值写成 [] 而不是 null，前端拿到的结构保持稳定。
	scopesJSON, err := json.Marshal(normalizeScopes(declaredScopes))
	if err != nil {
		return nil, fmt.Errorf("序列化声明权限范围失败: %w", err)
	}

	const q = `
INSERT INTO agents (tenant_id, slug, name, description, owner_user_id,
                     agent_type, declared_scopes, model_slug)
VALUES ($1, $2, $3, $4, NULLIF($5, 0), $6, $7::jsonb, $8)
RETURNING ` + agentReturningColumns
	out, err := scanAgent(d.pool.QueryRow(ctx, q, tenantID, slug, name,
		description, ownerUserID, agentType, string(scopesJSON), modelSlug))
	if err != nil {
		return nil, wrapWriteError(err, "注册智能体失败")
	}
	return out, nil
}

// ListAgents 分页列出智能体。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示不限（平台管理员视角）
//   - status: [string] 状态过滤，空表示全部
//   - limit: [int] 页大小（<=0 按 50，>200 按 200）
//   - offset: [int] 偏移量
//
// 返回说明：
//   - [[]Agent] 智能体列表
//   - [int] 满足条件的总条数
//   - [error] 执行失败时的错误
//
// 说明：
//
//	租户过滤走「($1 = 0 OR a.tenant_id = $1)」：
//	表有别名 a 时必须带别名写 tenant_id，
//	否则 JOIN 场景下会出现「列引用不明确」错误。
func (d *DB) ListAgents(
	ctx context.Context,
	tenantID int64,
	status string,
	limit, offset int,
) ([]Agent, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}

	var total int
	if err := d.pool.QueryRow(ctx, `
SELECT count(*)
FROM agents a
WHERE ($1 = 0 OR a.tenant_id = $1)
  AND ($2 = '' OR a.status = $2)`, tenantID, status).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("统计智能体数量失败: %w", err)
	}

	const q = `
SELECT ` + agentColumns + `
FROM agents a
WHERE ($1 = 0 OR a.tenant_id = $1)
  AND ($2 = '' OR a.status = $2)
ORDER BY a.id
LIMIT $3 OFFSET $4`
	rows, err := d.pool.Query(ctx, q, tenantID, status, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("查询智能体列表失败: %w", err)
	}
	defer rows.Close()

	out := make([]Agent, 0, limit)
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("扫描智能体记录失败: %w", err)
		}
		out = append(out, *a)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("遍历智能体记录失败: %w", err)
	}
	return out, total, nil
}

// GetAgent 按 ID 查智能体。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 智能体 ID
//
// 返回说明：
//   - [*Agent] 智能体
//   - [error] 不存在返回 ErrNotFound
func (d *DB) GetAgent(ctx context.Context, id int64) (*Agent, error) {
	const q = `
SELECT ` + agentColumns + `
FROM agents a
WHERE a.id = $1`
	out, err := scanAgent(d.pool.QueryRow(ctx, q, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询智能体失败: %w", err)
	}
	return out, nil
}

// UpdateAgent 更新智能体（改名 / 改状态 / 改声明权限范围）。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 智能体 ID
//   - update: [*AgentUpdate] 待更新字段，nil 字段保持原值
//
// 返回说明：
//   - [*Agent] 更新后的智能体
//   - [error] 不存在返回 ErrNotFound
//
// 说明：
//
//	使用 COALESCE 语义：只有显式传入的字段才会被覆盖，
//	未传入的字段保持原值（PATCH 语义）。
func (d *DB) UpdateAgent(
	ctx context.Context,
	id int64,
	update *AgentUpdate,
) (*Agent, error) {
	var (
		name        *string
		description *string
		status      *string
		scopes      *string
	)
	if update != nil {
		name = update.Name
		description = update.Description
		status = update.Status
		if update.DeclaredScopes != nil {
			scopesJSON, err := json.Marshal(normalizeScopes(*update.DeclaredScopes))
			if err != nil {
				return nil, fmt.Errorf("序列化声明权限范围失败: %w", err)
			}
			scopesText := string(scopesJSON)
			scopes = &scopesText
		}
	}

	const q = `
UPDATE agents a
SET name = COALESCE($2, a.name),
    description = COALESCE($3, a.description),
    status = COALESCE($4, a.status),
    declared_scopes = COALESCE($5::jsonb, a.declared_scopes),
    updated_at = now()
WHERE a.id = $1
RETURNING ` + agentColumns
	out, err := scanAgent(d.pool.QueryRow(ctx, q, id, name, description,
		status, scopes))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, wrapWriteError(err, "更新智能体失败")
	}
	return out, nil
}

// DisableAgent 禁用智能体。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 智能体 ID
//
// 返回说明：
//   - [*Agent] 禁用后的智能体
//   - [error] 不存在返回 ErrNotFound
//
// 说明：
//
//	禁用是「熔断后的人工干预」落点：
//	只改状态不删数据，历史审计流水必须完整保留。
func (d *DB) DisableAgent(ctx context.Context, id int64) (*Agent, error) {
	const q = `
UPDATE agents a
SET status = 'disabled', updated_at = now()
WHERE a.id = $1
RETURNING ` + agentColumns
	out, err := scanAgent(d.pool.QueryRow(ctx, q, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("禁用智能体失败: %w", err)
	}
	return out, nil
}

// WriteAgentAuditLog 写入一条智能体行为审计流水。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - entry: [*AgentAuditLog] 审计条目
//
// 返回说明：
//   - [error] 执行失败时的错误
//
// 说明：
//
//	detail 统一序列化成 JSONB 对象；
//	非法 JSON（理论上不会出现）时回退为空对象，保证落库不失败。
func (d *DB) WriteAgentAuditLog(
	ctx context.Context,
	entry *AgentAuditLog,
) error {
	detail := entry.Detail
	if detail == nil {
		detail = map[string]any{}
	}
	detailJSON, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("序列化审计详情失败: %w", err)
	}
	result := entry.Result
	if result == "" {
		result = "success"
	}

	const q = `
INSERT INTO agent_audit_logs (tenant_id, agent_id, request_id, action,
                               resource, result, detail, latency_ms)
VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8)`
	if _, err := d.pool.Exec(ctx, q, entry.TenantID, entry.AgentID,
		entry.RequestID, entry.Action, entry.Resource, result,
		string(detailJSON), entry.LatencyMs); err != nil {
		return fmt.Errorf("写入智能体审计日志失败: %w", err)
	}
	return nil
}

// ListAgentAuditLogs 分页查询某个智能体的行为审计流水。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - agentID: [int64] 智能体 ID
//   - from: [time.Time] 起始时间（含），零值表示不限
//   - to: [time.Time] 结束时间（不含），零值表示不限
//   - limit: [int] 页大小（<=0 按 50，>200 按 200）
//   - offset: [int] 偏移量
//
// 返回说明：
//   - [[]AgentAuditLog] 审计流水列表（按时间倒序）
//   - [int] 满足条件的总条数
//   - [error] 执行失败时的错误
func (d *DB) ListAgentAuditLogs(
	ctx context.Context,
	agentID int64,
	from, to time.Time,
	limit, offset int,
) ([]AgentAuditLog, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}

	// 时间范围用「零值 → 不限」的表达：
	// from 为零值时传 NULL，走 IS NULL 判断而非时间比较。
	var total int
	if err := d.pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_audit_logs l
WHERE l.agent_id = $1
  AND ($2::timestamptz IS NULL OR l.created_at >= $2)
  AND ($3::timestamptz IS NULL OR l.created_at < $3)`,
		agentID, nullTime(from), nullTime(to)).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("统计智能体审计日志失败: %w", err)
	}

	const q = `
SELECT l.id, l.tenant_id, l.agent_id, l.request_id, l.action, l.resource,
       l.result, l.detail, l.latency_ms, l.created_at
FROM agent_audit_logs l
WHERE l.agent_id = $1
  AND ($2::timestamptz IS NULL OR l.created_at >= $2)
  AND ($3::timestamptz IS NULL OR l.created_at < $3)
ORDER BY l.created_at DESC, l.id DESC
LIMIT $4 OFFSET $5`
	rows, err := d.pool.Query(ctx, q, agentID, nullTime(from), nullTime(to),
		limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("查询智能体审计日志失败: %w", err)
	}
	defer rows.Close()

	out := make([]AgentAuditLog, 0, limit)
	for rows.Next() {
		var (
			entry   AgentAuditLog
			rawJSON []byte
		)
		if err := rows.Scan(&entry.ID, &entry.TenantID, &entry.AgentID,
			&entry.RequestID, &entry.Action, &entry.Resource, &entry.Result,
			&rawJSON, &entry.LatencyMs, &entry.CreatedAt); err != nil {
			return nil, 0, fmt.Errorf("扫描智能体审计日志失败: %w", err)
		}
		// detail 是 JSONB，空对象时保持空 map，前端拿到稳定结构。
		entry.Detail = map[string]any{}
		if len(rawJSON) > 0 {
			if err := json.Unmarshal(rawJSON, &entry.Detail); err != nil {
				entry.Detail = map[string]any{}
			}
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("遍历智能体审计日志失败: %w", err)
	}
	return out, total, nil
}

// GetAgentAuditStats 统计某个智能体的行为指标（成功率、平均延迟）。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - agentID: [int64] 智能体 ID
//   - from: [time.Time] 起始时间（含），零值表示不限
//   - to: [time.Time] 结束时间（不含），零值表示不限
//
// 返回说明：
//   - [*AgentAuditStats] 统计结果
//   - [error] 执行失败时的错误
//
// 说明：
//
//	成功率口径 = success / total × 100；
//	无任何记录时返回全 0（不是除零错误）。
func (d *DB) GetAgentAuditStats(
	ctx context.Context,
	agentID int64,
	from, to time.Time,
) (*AgentAuditStats, error) {
	const q = `
SELECT count(*),
       count(*) FILTER (WHERE l.result = 'success'),
       count(*) FILTER (WHERE l.result = 'failed'),
       count(*) FILTER (WHERE l.result = 'denied'),
       COALESCE(AVG(l.latency_ms), 0)
FROM agent_audit_logs l
WHERE l.agent_id = $1
  AND ($2::timestamptz IS NULL OR l.created_at >= $2)
  AND ($3::timestamptz IS NULL OR l.created_at < $3)`

	stats := &AgentAuditStats{}
	var avgLatency float64
	err := d.pool.QueryRow(ctx, q, agentID, nullTime(from), nullTime(to)).
		Scan(&stats.Total, &stats.Success, &stats.Failed, &stats.Denied,
			&avgLatency)
	if err != nil {
		return nil, fmt.Errorf("统计智能体行为指标失败: %w", err)
	}
	stats.AvgLatencyMs = avgLatency
	// 成功率按百分比输出；无记录时保持 0，避免除零。
	if stats.Total > 0 {
		stats.SuccessRate = float64(stats.Success) /
			float64(stats.Total) * 100
	}
	return stats, nil
}

// normalizeScopes 规整声明权限范围：nil 视为空数组，并剔除空串。
//
// 参数说明：
//   - scopes: [[]string] 原始声明范围
//
// 返回说明：
//   - [[]string] 规整后的声明范围（不会为 nil）
func normalizeScopes(scopes []string) []string {
	out := make([]string, 0, len(scopes))
	for _, s := range scopes {
		if s == "" {
			continue
		}
		out = append(out, s)
	}
	return out
}

// NOTE: nullTime 已在 insights.go 中定义，此处复用，避免重复实现。
