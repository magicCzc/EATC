package store

// 本文件实现「控制面 → 数据面」的路由规则下发装配层。
//
// 链路职责：
//  1. 查询全部生效的逻辑模型（models.status='active'）；
//  2. 对每个模型取出其生效的部署实例（model_deployments.status='active'）；
//  3. 按 priority 升序、weight 降序装配成「候选链」下发。
//
// 为什么需要这条链路（对应 PRD 缺口 #3 多部署路由与 Fallback）：
//
//	models（逻辑模型）→ model_deployments（部署实例）→ providers（供应商）
//	的三层结构，本就是为了表达「同一个模型可以落在多个后端」而设计的。
//	但在此之前 priority/weight 只停留在控制面的元数据层，
//	没有任何代码把它翻译成数据面可执行的路由决策——
//	改完控制面，网关行为纹丝不动，这是典型的「宣称与交付不符」。
//	本文件补的就是这段翻译。
//
// 语义约定：
//   - priority 越小越优先。网关先在最小 priority 组内做加权选择；
//   - weight 是同优先级组内的相对流量权重（必须 > 0）；
//   - 部署的 provider_slug 是与网关侧 upstream 配置的关联键——
//     网关按它找到自己的上游入口与渠道凭证，凭证不经过控制面下发；
//   - 只下发生效（active）状态的数据，停用的部署不进候选链。

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// RouteDeployment 是模型的一个部署候选。
type RouteDeployment struct {
	// ProviderSlug 是供应商标识。
	//
	// IMPORTANT: 这是与网关侧 upstream 配置的关联键。
	// 网关按它找到本地配置的上游地址与渠道凭证——
	// 凭证永远留在网关侧，不经控制面下发（凭证集中管控的原则）。
	ProviderSlug string `json:"provider_slug"`
	// DeploymentName 是部署名（同一供应商下的实例区分）。
	DeploymentName string `json:"deployment_name"`
	// UpstreamModel 是上游真实模型名。
	//
	// 说明：调用方请求里写的是逻辑模型名（models.slug），
	// 但供应商后端只认自己的模型名（如 gpt-4o-2024-08-06），
	// 网关转发前必须改写请求体里的 model 字段。
	UpstreamModel string `json:"upstream_model"`
	// Priority 是优先级，越小越优先。
	Priority int `json:"priority"`
	// Weight 是同优先级组内的相对流量权重，必须 > 0。
	Weight int `json:"weight"`
	// TenantID 是部署归属租户。
	//
	// 说明：
	//
	//	0 表示全局共享部署——所有租户都能路由到；
	//	非 0 表示租户专属部署——只有该租户能路由到。
	//
	//	网关按调用方所属租户过滤候选链，
	//	其它租户的专属部署不会出现在候选里（路由层租户隔离）。
	TenantID int64 `json:"tenant_id"`
}

// RouteRule 是单个逻辑模型的路由规则。
type RouteRule struct {
	// ModelSlug 是逻辑模型标识，即调用方在请求体 model 字段里写的名字。
	ModelSlug string `json:"model_slug"`
	// Deployments 是按 priority 升序排列的候选部署链。
	//
	// 说明：顺序即降级顺序。网关先在第一组（同 priority）内按 weight
	// 加权选择，选中的后端失败时按顺序降级到下一组。
	Deployments []RouteDeployment `json:"deployments"`
	// Capabilities 是该逻辑模型的能力参数。
	//
	// 说明：
	//
	//	来自 models.capabilities（JSONB）。网关据此决定
	//	「按什么参数名注入输出上限」——
	//	部分推理模型只认 max_completion_tokens，
	//	盲注 max_tokens 会让上游直接返回 400。
	//
	//	空 map 表示能力未知，网关退化为「只裁剪不注入」的保守行为。
	Capabilities map[string]any `json:"capabilities"`
}

// RouteRuleset 是路由规则集响应。
type RouteRuleset struct {
	// GeneratedAt 是规则集生成时刻。
	GeneratedAt time.Time `json:"generated_at"`
	// Revision 是规则版本标识（取部署表最大 updated_at），
	// 供两侧日志对账使用，不参与逻辑判断。
	Revision string `json:"revision"`
	// Routes 是按模型标识索引的路由规则列表。
	Routes []RouteRule `json:"routes"`
}

// BuildRouteRules 装配当前生效的路由规则集。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [*RouteRuleset] 路由规则集
//   - [error] 查询失败时的错误
//
// 说明：
//
//	规则集每次请求实时装配（模型与部署都是小表），不做缓存——
//	控制面改完部署，网关下次轮询就能拉到新规则。
func (d *DB) BuildRouteRules(ctx context.Context) (*RouteRuleset, error) {
	const q = `
SELECT m.slug,
       m.capabilities,
       pr.slug,
       dp.deployment_name,
       dp.upstream_model,
       dp.priority,
       dp.weight,
       COALESCE(dp.tenant_id, 0)
FROM models m
JOIN model_deployments dp ON dp.model_id = m.id
JOIN providers pr ON pr.id = dp.provider_id
WHERE m.status = 'active'
  AND dp.status = 'active'
  AND pr.status = 'active'
ORDER BY m.slug, dp.priority, dp.weight DESC, dp.id`

	rows, err := d.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("查询路由规则失败: %w", err)
	}
	defer rows.Close()

	// 按模型聚合：同一模型的多条部署归到一个候选链里。
	byModel := make(map[string][]RouteDeployment)
	// capsByModel 记录每个模型的能力参数（同一模型的多条部署共享一份）。
	capsByModel := make(map[string]map[string]any)
	// order 记录模型首次出现的顺序，保证下发结果稳定（便于对账与测试断言）。
	order := make([]string, 0, 16)

	for rows.Next() {
		var modelSlug string
		var capsRaw []byte
		var dep RouteDeployment
		if err := rows.Scan(&modelSlug, &capsRaw, &dep.ProviderSlug,
			&dep.DeploymentName, &dep.UpstreamModel, &dep.Priority,
			&dep.Weight, &dep.TenantID); err != nil {
			return nil, fmt.Errorf("扫描路由规则失败: %w", err)
		}
		if _, ok := byModel[modelSlug]; !ok {
			order = append(order, modelSlug)
			capsByModel[modelSlug] = decodeCapabilities(capsRaw)
		}
		byModel[modelSlug] = append(byModel[modelSlug], dep)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历路由规则失败: %w", err)
	}

	ruleset := &RouteRuleset{
		GeneratedAt: time.Now().UTC(),
		Routes:      make([]RouteRule, 0, len(order)),
	}
	for _, slug := range order {
		ruleset.Routes = append(ruleset.Routes, RouteRule{
			ModelSlug:    slug,
			Deployments:  byModel[slug],
			Capabilities: capsByModel[slug],
		})
	}

	// 版本号取部署表最大更新时间：任一部署改动都会让版本变化，
	// 便于两侧日志对账确认「网关拉到的是不是最新规则」。
	revision, err := d.maxDeploymentUpdatedAt(ctx)
	if err != nil {
		return nil, err
	}
	ruleset.Revision = revision

	return ruleset, nil
}

// decodeCapabilities 把 JSONB 能力参数解析成 map。
//
// 参数说明：
//   - raw: [[]byte] JSONB 原始字节
//
// 返回说明：
//   - [map[string]any] 能力参数；空内容返回空 map（不返回 nil）
//
// 说明：
//
//	能力参数是可选的：数据库默认值是 '{}'，
//	解析失败时退化成空 map（表示「能力未知」）而不是报错——
//	能力参数只影响网关的保守程度，不该让整条规则下发挂掉。
func decodeCapabilities(raw []byte) map[string]any {
	caps := map[string]any{}
	if len(raw) == 0 {
		return caps
	}
	if err := json.Unmarshal(raw, &caps); err != nil {
		return map[string]any{}
	}
	if caps == nil {
		return map[string]any{}
	}
	return caps
}

// maxDeploymentUpdatedAt 取部署实例表的最大更新时间作为规则版本号。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [string] RFC3339 格式的时间戳；无数据时返回空串
//   - [error] 查询失败时的错误
func (d *DB) maxDeploymentUpdatedAt(ctx context.Context) (string, error) {
	const q = `
SELECT COALESCE(to_char(max(updated_at) AT TIME ZONE 'UTC',
                       'YYYY-MM-DD"T"HH24:MI:SS"Z"'), '')
FROM model_deployments`

	var rev string
	if err := d.pool.QueryRow(ctx, q).Scan(&rev); err != nil {
		return "", fmt.Errorf("查询部署版本号失败: %w", err)
	}
	return rev, nil
}
