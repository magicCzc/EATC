package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Policy 是访问策略的数据模型。
type Policy struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// TenantID 是所属租户。
	TenantID int64 `json:"tenant_id"`
	// Slug 是策略标识，租户内唯一。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// Description 是描述。
	Description string `json:"description"`
	// Status 是状态：draft/published/disabled。
	Status string `json:"status"`
	// Version 是发布版本号，每次发布自增。
	Version int `json:"version"`
	// RuleCount 是关联规则数。
	RuleCount int `json:"rule_count"`
	// CreatedAt 是创建时间。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 是最后修改时间。
	UpdatedAt time.Time `json:"updated_at"`
}

// PolicyRule 是策略规则的数据模型。
type PolicyRule struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// PolicyID 是所属策略。
	PolicyID int64 `json:"policy_id"`
	// SubjectType 是主体类型。
	SubjectType string `json:"subject_type"`
	// SubjectID 是主体 ID。
	SubjectID int64 `json:"subject_id"`
	// Effect 是效果：allow/deny。
	Effect string `json:"effect"`
	// ModelSlug 作用模型，空表示全部。
	ModelSlug string `json:"model_slug"`
	// EndpointClass 作用端点类别，空表示全部类别。
	//
	// 说明：
	//
	//	取值语义与 ModelSlug 完全一致：空 = 通配。
	//	与 request_events.endpoint_class 的区别：
	//	后者是「本次请求属于哪类」（必有值），
	//	本字段是「本规则作用在哪类」（可通配）。
	EndpointClass string `json:"endpoint_class"`
	// RPMLimit 是每分钟请求上限，0 表示不限。
	RPMLimit int `json:"rpm_limit"`
	// TPMLimit 是每分钟 Token 上限，0 表示不限。
	TPMLimit int `json:"tpm_limit"`
	// MaxTokens 是单次请求最大输出 Token，0 表示不限。
	MaxTokens int `json:"max_tokens"`
	// Shadow 是影子模式标记（P6-3）。
	//
	// 说明：
	//
	//	true = 只记录不拦截：规则照常下发与评估计数，
	//	但网关不据此拒绝请求，只记日志与指标，
	//	供运维观察「若强制执行会拦多少」后再决定切强制。
	Shadow bool `json:"shadow"`
	// Description 是描述。
	Description string `json:"description"`
}

// Budget 是预算规则的数据模型。
type Budget struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// TenantID 是所属租户。
	TenantID int64 `json:"tenant_id"`
	// SubjectType 是主体类型。
	SubjectType string `json:"subject_type"`
	// SubjectID 是主体 ID。
	SubjectID int64 `json:"subject_id"`
	// Class 是请求类别。
	Class string `json:"class"`
	// LimitAmount 是加权 Token 上限，0 表示不限额。
	LimitAmount int64 `json:"limit_amount"`
	// InheritParents 是否参与 min(parent, child) 继承。
	InheritParents bool `json:"inherit_parents"`
	// Weights 是计价权重 JSON。
	Weights map[string]any `json:"weights"`
	// Description 是描述。
	Description string `json:"description"`
	// UpdatedAt 是最后修改时间。
	UpdatedAt time.Time `json:"updated_at"`
}

// Provider 是模型供应商的数据模型。
type Provider struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// Slug 是唯一标识。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// ProviderType 是供应商类型。
	ProviderType string `json:"provider_type"`
	// BaseURL 是上游地址。
	BaseURL string `json:"base_url"`
	// Status 是状态。
	Status string `json:"status"`
	// Description 是描述。
	Description string `json:"description"`
}

// Model 是逻辑模型的数据模型。
type Model struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// Slug 是唯一标识（业务方使用的模型名）。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// ModelType 是模型类型。
	ModelType string `json:"model_type"`
	// Status 是状态。
	Status string `json:"status"`
	// Description 是描述。
	Description string `json:"description"`
	// Capabilities 是模型能力参数。
	//
	// 说明：
	//
	//	键为能力名，值为该能力的取值。约定键：
	//	  - max_input_tokens：上下文窗口上限（整数）；
	//	  - max_output_tokens：单次输出上限（整数）；
	//	  - output_token_param：输出上限参数名
	//	    （max_tokens / max_completion_tokens / max_output_tokens）；
	//	  - supports_tools：是否支持工具调用（布尔）；
	//	  - supports_streaming：是否支持流式（布尔）。
	//
	//	网关据此决定「按什么参数名注入输出上限」——
	//	部分推理模型只认 max_completion_tokens，
	//	盲注 max_tokens 会让上游直接返回 400。
	//
	// 说明：空 map 表示能力未知，网关退化为「只裁剪不注入」的保守行为。
	Capabilities map[string]any `json:"capabilities"`
	// DeploymentCount 是部署实例数。
	DeploymentCount int `json:"deployment_count"`
}

// ModelDeployment 是模型部署实例的数据模型。
type ModelDeployment struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// ModelID 是所属逻辑模型。
	ModelID int64 `json:"model_id"`
	// ModelSlug 是逻辑模型标识。
	ModelSlug string `json:"model_slug"`
	// ProviderID 是供应商 ID。
	ProviderID int64 `json:"provider_id"`
	// ProviderSlug 是供应商标识。
	ProviderSlug string `json:"provider_slug"`
	// DeploymentName 是部署名。
	DeploymentName string `json:"deployment_name"`
	// UpstreamModel 是上游真实模型名。
	UpstreamModel string `json:"upstream_model"`
	// Priority 是优先级，越小越优先。
	Priority int `json:"priority"`
	// Weight 是同优先级下的权重。
	Weight int `json:"weight"`
	// Status 是状态。
	Status string `json:"status"`
	// TenantID 是部署归属租户。
	//
	// 说明：
	//
	//	0 表示全局共享部署——所有租户都能路由到该部署；
	//	非 0 表示租户专属部署——只有该租户能路由到。
	//
	//	这构成路由层的租户隔离：
	//	网关按调用方所属租户过滤候选链，
	//	其它租户的专属部署不会出现在候选里。
	TenantID int64 `json:"tenant_id"`
}

// ListPolicies 列出策略。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示不限
//
// 返回说明：
//   - [[]Policy] 策略列表
//   - [error] 执行失败时的错误
func (d *DB) ListPolicies(
	ctx context.Context,
	tenantID int64,
) ([]Policy, error) {
	const q = `
SELECT p.id, p.tenant_id, p.slug, p.name, p.description,
       p.status, p.version,
       (SELECT count(*) FROM policy_rules r WHERE r.policy_id = p.id),
       p.created_at, p.updated_at
FROM policies p
WHERE ($1 = 0 OR p.tenant_id = $1)
ORDER BY p.id`
	rows, err := d.pool.Query(ctx, q, tenantID)
	if err != nil {
		return nil, fmt.Errorf("查询策略列表失败: %w", err)
	}
	defer rows.Close()

	out := make([]Policy, 0, 16)
	for rows.Next() {
		var p Policy
		if err := rows.Scan(&p.ID, &p.TenantID, &p.Slug, &p.Name,
			&p.Description, &p.Status, &p.Version, &p.RuleCount,
			&p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, fmt.Errorf("扫描策略记录失败: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历策略记录失败: %w", err)
	}
	return out, nil
}

// GetPolicy 按 ID 查策略。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 策略 ID
//
// 返回说明：
//   - [*Policy] 策略
//   - [error] 不存在返回 ErrNotFound
func (d *DB) GetPolicy(ctx context.Context, id int64) (*Policy, error) {
	const q = `
SELECT id, tenant_id, slug, name, description, status, version,
       (SELECT count(*) FROM policy_rules r WHERE r.policy_id = policies.id),
       created_at, updated_at
FROM policies WHERE id = $1`
	p := &Policy{}
	err := d.pool.QueryRow(ctx, q, id).Scan(&p.ID, &p.TenantID, &p.Slug,
		&p.Name, &p.Description, &p.Status, &p.Version, &p.RuleCount,
		&p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询策略失败: %w", err)
	}
	return p, nil
}

// CreatePolicy 创建策略。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID
//   - slug: [string] 策略标识
//   - name: [string] 显示名
//   - description: [string] 描述
//
// 返回说明：
//   - [*Policy] 新建的策略
//   - [error] slug 冲突返回 ErrConflict
func (d *DB) CreatePolicy(
	ctx context.Context,
	tenantID int64,
	slug, name, description string,
) (*Policy, error) {
	const q = `
INSERT INTO policies (tenant_id, slug, name, description)
VALUES ($1, $2, $3, $4)
RETURNING id, tenant_id, slug, name, description, status, version,
          0, created_at, updated_at`
	p := &Policy{}
	err := d.pool.QueryRow(ctx, q, tenantID, slug, name, description).Scan(
		&p.ID, &p.TenantID, &p.Slug, &p.Name, &p.Description,
		&p.Status, &p.Version, &p.RuleCount, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, wrapWriteError(err, "创建策略失败")
	}
	return p, nil
}

// PublishPolicy 发布策略（版本号自增）。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 策略 ID
//
// 返回说明：
//   - [*Policy] 发布后的策略
//   - [error] 不存在返回 ErrNotFound
func (d *DB) PublishPolicy(ctx context.Context, id int64) (*Policy, error) {
	const q = `
UPDATE policies
SET status = 'published', version = version + 1, published_at = now()
WHERE id = $1
RETURNING id, tenant_id, slug, name, description, status, version,
          (SELECT count(*) FROM policy_rules r WHERE r.policy_id = policies.id),
          created_at, updated_at`
	p := &Policy{}
	err := d.pool.QueryRow(ctx, q, id).Scan(&p.ID, &p.TenantID, &p.Slug,
		&p.Name, &p.Description, &p.Status, &p.Version, &p.RuleCount,
		&p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("发布策略失败: %w", err)
	}
	return p, nil
}

// ListPolicyRules 列出策略规则。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - policyID: [int64] 策略 ID
//
// 返回说明：
//   - [[]PolicyRule] 规则列表
//   - [error] 执行失败时的错误
func (d *DB) ListPolicyRules(
	ctx context.Context,
	policyID int64,
) ([]PolicyRule, error) {
	const q = `
SELECT id, policy_id, subject_type, subject_id, effect, model_slug,
       endpoint_class, rpm_limit, tpm_limit, max_tokens, shadow, description
FROM policy_rules
WHERE policy_id = $1
ORDER BY id`
	rows, err := d.pool.Query(ctx, q, policyID)
	if err != nil {
		return nil, fmt.Errorf("查询策略规则失败: %w", err)
	}
	defer rows.Close()

	out := make([]PolicyRule, 0, 16)
	for rows.Next() {
		var r PolicyRule
		if err := rows.Scan(&r.ID, &r.PolicyID, &r.SubjectType, &r.SubjectID,
			&r.Effect, &r.ModelSlug, &r.EndpointClass, &r.RPMLimit,
			&r.TPMLimit, &r.MaxTokens, &r.Shadow, &r.Description); err != nil {
			return nil, fmt.Errorf("扫描策略规则失败: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历策略规则失败: %w", err)
	}
	return out, nil
}

// CreatePolicyRule 创建策略规则。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - policyID: [int64] 策略 ID
//   - subjectType: [string] 主体类型
//   - subjectID: [int64] 主体 ID
//   - effect: [string] allow/deny
//   - modelSlug: [string] 模型标识，空表示全部
//   - endpointClass: [string] 端点类别，空表示全部类别
//   - rpmLimit: [int] RPM 上限
//   - tpmLimit: [int] TPM 上限
//   - maxTokens: [int] 单请求最大输出 Token
//   - shadow: [bool] 影子模式（true=只记录不拦截，P6-3）
//   - description: [string] 描述
//
// 返回说明：
//   - [*PolicyRule] 新建的规则
//   - [error] 执行失败时的错误
func (d *DB) CreatePolicyRule(
	ctx context.Context,
	policyID int64,
	subjectType string,
	subjectID int64,
	effect, modelSlug, endpointClass string,
	rpmLimit, tpmLimit, maxTokens int,
	shadow bool,
	description string,
) (*PolicyRule, error) {
	const q = `
INSERT INTO policy_rules (policy_id, subject_type, subject_id, effect,
                           model_slug, endpoint_class, rpm_limit, tpm_limit,
                           max_tokens, shadow, description)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING id, policy_id, subject_type, subject_id, effect, model_slug,
          endpoint_class, rpm_limit, tpm_limit, max_tokens, shadow, description`
	r := &PolicyRule{}
	err := d.pool.QueryRow(ctx, q, policyID, subjectType, subjectID, effect,
		modelSlug, endpointClass, rpmLimit, tpmLimit, maxTokens, shadow,
		description).Scan(
		&r.ID, &r.PolicyID, &r.SubjectType, &r.SubjectID, &r.Effect,
		&r.ModelSlug, &r.EndpointClass, &r.RPMLimit, &r.TPMLimit,
		&r.MaxTokens, &r.Shadow, &r.Description)
	if err != nil {
		return nil, wrapWriteError(err, "创建策略规则失败")
	}
	return r, nil
}

// ListBudgets 列出预算规则。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示不限
//
// 返回说明：
//   - [[]Budget] 预算列表
//   - [error] 执行失败时的错误
func (d *DB) ListBudgets(
	ctx context.Context,
	tenantID int64,
) ([]Budget, error) {
	const q = `
SELECT id, tenant_id, subject_type, subject_id, class, limit_amount,
       inherit_parents, weights, description, updated_at
FROM budgets
WHERE ($1 = 0 OR tenant_id = $1)
ORDER BY subject_type, subject_id, class`
	rows, err := d.pool.Query(ctx, q, tenantID)
	if err != nil {
		return nil, fmt.Errorf("查询预算列表失败: %w", err)
	}
	defer rows.Close()

	out := make([]Budget, 0, 32)
	for rows.Next() {
		var b Budget
		if err := rows.Scan(&b.ID, &b.TenantID, &b.SubjectType, &b.SubjectID,
			&b.Class, &b.LimitAmount, &b.InheritParents, &b.Weights,
			&b.Description, &b.UpdatedAt); err != nil {
			return nil, fmt.Errorf("扫描预算记录失败: %w", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历预算记录失败: %w", err)
	}
	return out, nil
}

// UpsertBudget 设置预算规则（同主体同类别覆盖）。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID
//   - subjectType: [string] 主体类型
//   - subjectID: [int64] 主体 ID
//   - class: [string] 请求类别
//   - limitAmount: [int64] 加权 Token 上限
//   - inheritParents: [bool] 是否参与继承
//   - description: [string] 描述
//
// 返回说明：
//   - [*Budget] 设置后的预算
//   - [error] 执行失败时的错误
func (d *DB) UpsertBudget(
	ctx context.Context,
	tenantID int64,
	subjectType string,
	subjectID int64,
	class string,
	limitAmount int64,
	inheritParents bool,
	description string,
) (*Budget, error) {
	const q = `
INSERT INTO budgets (tenant_id, subject_type, subject_id, class,
                     limit_amount, inherit_parents, description)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (tenant_id, subject_type, subject_id, class)
DO UPDATE SET limit_amount = EXCLUDED.limit_amount,
              inherit_parents = EXCLUDED.inherit_parents,
              description = EXCLUDED.description,
              updated_at = now()
RETURNING id, tenant_id, subject_type, subject_id, class, limit_amount,
          inherit_parents, weights, description, updated_at`
	b := &Budget{}
	err := d.pool.QueryRow(ctx, q, tenantID, subjectType, subjectID, class,
		limitAmount, inheritParents, description).Scan(
		&b.ID, &b.TenantID, &b.SubjectType, &b.SubjectID, &b.Class,
		&b.LimitAmount, &b.InheritParents, &b.Weights,
		&b.Description, &b.UpdatedAt)
	if err != nil {
		return nil, wrapWriteError(err, "设置预算失败")
	}
	return b, nil
}

// ListProviders 列出模型供应商。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [[]Provider] 供应商列表
//   - [error] 执行失败时的错误
func (d *DB) ListProviders(ctx context.Context) ([]Provider, error) {
	const q = `
SELECT id, slug, name, provider_type, base_url, status, description
FROM providers ORDER BY id`
	rows, err := d.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("查询供应商列表失败: %w", err)
	}
	defer rows.Close()

	out := make([]Provider, 0, 8)
	for rows.Next() {
		var p Provider
		if err := rows.Scan(&p.ID, &p.Slug, &p.Name, &p.ProviderType,
			&p.BaseURL, &p.Status, &p.Description); err != nil {
			return nil, fmt.Errorf("扫描供应商记录失败: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历供应商记录失败: %w", err)
	}
	return out, nil
}

// ListModels 列出逻辑模型。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [[]Model] 模型列表
//   - [error] 执行失败时的错误
func (d *DB) ListModels(ctx context.Context) ([]Model, error) {
	const q = `
SELECT m.id, m.slug, m.name, m.model_type, m.status, m.description,
       m.capabilities,
       (SELECT count(*) FROM model_deployments dp WHERE dp.model_id = m.id)
FROM models m ORDER BY m.id`
	rows, err := d.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("查询模型列表失败: %w", err)
	}
	defer rows.Close()

	out := make([]Model, 0, 16)
	for rows.Next() {
		var m Model
		var caps []byte
		if err := rows.Scan(&m.ID, &m.Slug, &m.Name, &m.ModelType,
			&m.Status, &m.Description, &caps, &m.DeploymentCount); err != nil {
			return nil, fmt.Errorf("扫描模型记录失败: %w", err)
		}
		// 能力参数是 JSONB：空对象也要归一成非 nil 空 map，
		// 让 API 层序列化出去是 {} 而不是 null。
		m.Capabilities = map[string]any{}
		if len(caps) > 0 {
			if err := json.Unmarshal(caps, &m.Capabilities); err != nil {
				return nil, fmt.Errorf("解析模型能力参数失败: %w", err)
			}
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历模型记录失败: %w", err)
	}
	return out, nil
}

// ListModelDeployments 列出模型部署实例。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - modelID: [int64] 模型 ID，0 表示全部
//
// 返回说明：
//   - [[]ModelDeployment] 部署列表
//   - [error] 执行失败时的错误
func (d *DB) ListModelDeployments(
	ctx context.Context,
	modelID int64,
) ([]ModelDeployment, error) {
	const q = `
SELECT dp.id, dp.model_id, m.slug, dp.provider_id, pr.slug,
       dp.deployment_name, dp.upstream_model, dp.priority, dp.weight,
       dp.status, COALESCE(dp.tenant_id, 0)
FROM model_deployments dp
JOIN models m ON m.id = dp.model_id
JOIN providers pr ON pr.id = dp.provider_id
WHERE ($1 = 0 OR dp.model_id = $1)
ORDER BY dp.model_id, dp.priority, dp.id`
	rows, err := d.pool.Query(ctx, q, modelID)
	if err != nil {
		return nil, fmt.Errorf("查询模型部署失败: %w", err)
	}
	defer rows.Close()

	out := make([]ModelDeployment, 0, 16)
	for rows.Next() {
		var dp ModelDeployment
		if err := rows.Scan(&dp.ID, &dp.ModelID, &dp.ModelSlug, &dp.ProviderID,
			&dp.ProviderSlug, &dp.DeploymentName, &dp.UpstreamModel,
			&dp.Priority, &dp.Weight, &dp.Status, &dp.TenantID); err != nil {
			return nil, fmt.Errorf("扫描模型部署失败: %w", err)
		}
		out = append(out, dp)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历模型部署失败: %w", err)
	}
	return out, nil
}

// ListAuditLogs 列出审计日志。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示不限
//   - limit: [int] 返回行数上限（>500 按 500，<=0 按 100）
//   - offset: [int] 翻页偏移量，0 表示从头开始
//
// 返回说明：
//   - [[]map[string]any] 审计日志列表
//   - [error] 执行失败时的错误
func (d *DB) ListAuditLogs(
	ctx context.Context,
	tenantID int64,
	limit int,
	offset int,
) ([]map[string]any, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	const q = `
SELECT id, actor, actor_name, action, resource_type, resource_id,
       detail, created_at
FROM audit_logs
WHERE ($1 = 0 OR tenant_id = $1)
ORDER BY created_at DESC, id DESC
LIMIT $2 OFFSET $3`
	rows, err := d.pool.Query(ctx, q, tenantID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("查询审计日志失败: %w", err)
	}
	defer rows.Close()

	out := make([]map[string]any, 0, limit)
	for rows.Next() {
		var id int64
		var actor *int64
		var actorName, action, resourceType, resourceID string
		var detail []byte
		var createdAt time.Time
		if err := rows.Scan(&id, &actor, &actorName, &action, &resourceType,
			&resourceID, &detail, &createdAt); err != nil {
			return nil, fmt.Errorf("扫描审计日志失败: %w", err)
		}
		var actorID int64
		if actor != nil {
			actorID = *actor
		}
		out = append(out, map[string]any{
			"id":            id,
			"actor_id":      actorID,
			"actor_name":    actorName,
			"action":        action,
			"resource_type": resourceType,
			"resource_id":   resourceID,
			"detail":        string(detail),
			"created_at":    createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历审计日志失败: %w", err)
	}
	return out, nil
}

// WriteAuditLog 写入一条审计日志。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID
//   - actorID: [int64] 操作者 ID
//   - actorName: [string] 操作者名
//   - action: [string] 操作动作
//   - resourceType: [string] 资源类型
//   - resourceID: [string] 资源 ID
//   - detail: [string] 详情 JSON
//
// 返回说明：
//   - [error] 执行失败时的错误
//
// 说明：
//
//	审计写入失败不能阻断主业务——调用方应记录日志后继续。
//
// 说明：
//
//	detail 列是 jsonb 类型，入库前必须保证是合法 JSON。
//	调用方传的可能是纯文本描述（如 "价格从 1 调到 2"），
//	直接塞进 jsonb 会报 "invalid input syntax for type json"。
//	这里统一处理：空值写 {}，合法 JSON 原样写，其余包装成 JSON 字符串。
func (d *DB) WriteAuditLog(
	ctx context.Context,
	tenantID, actorID int64,
	actorName, action, resourceType, resourceID string,
	detail string,
) error {
	detail = normalizeAuditDetail(detail)
	const q = `
INSERT INTO audit_logs (tenant_id, actor, actor_name, action,
                         resource_type, resource_id, detail)
VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb)`
	if _, err := d.pool.Exec(ctx, q, tenantID, actorID, actorName, action,
		resourceType, resourceID, detail); err != nil {
		return fmt.Errorf("写入审计日志失败: %w", err)
	}
	return nil
}

// normalizeAuditDetail 把审计详情规整为合法 JSON 文本。
//
// 参数说明：
//   - detail: [string] 原始详情
//
// 返回说明：
//   - [string] 可直接写入 jsonb 列的 JSON 文本
func normalizeAuditDetail(detail string) string {
	trimmed := strings.TrimSpace(detail)
	if trimmed == "" {
		return "{}"
	}
	// 合法 JSON 原样保留，避免把已有结构二次编码。
	if json.Valid([]byte(trimmed)) {
		return trimmed
	}
	// 非 JSON 文本包装成 JSON 字符串，保证能落库且信息不丢。
	encoded, err := json.Marshal(trimmed)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}
