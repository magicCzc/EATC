// Package store 的模型目录写操作。
//
// 说明：
//   - 本文件提供供应商（providers）、逻辑模型（models）、
//     模型部署实例（model_deployments）的增改删能力。
//   - 存在的意义：Fallback 路由依赖 model_deployments 的
//     priority（越小越优先）与 weight（同优先级流量权重），
//     只有只读接口的话，这两个字段永远调不了。
package store

import (
	"context"
	"encoding/json"
	"fmt"
)

// CreateProvider 新建模型供应商。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - slug: [string] 唯一标识
//   - name: [string] 显示名
//   - providerType: [string] 供应商类型：openai/anthropic/azure/qwen/local
//   - baseURL: [string] 上游地址
//   - description: [string] 描述
//
// 返回说明：
//   - [*Provider] 创建后的供应商
//   - [error] 执行失败时的错误（slug 冲突返回 ErrConflict）
func (d *DB) CreateProvider(
	ctx context.Context,
	slug, name, providerType, baseURL, description string,
) (*Provider, error) {
	const q = `
		INSERT INTO providers (slug, name, provider_type, base_url, description)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id, slug, name, provider_type, base_url, status, description`
	p := &Provider{}
	err := d.pool.QueryRow(ctx, q, slug, name, providerType, baseURL, description).
		Scan(&p.ID, &p.Slug, &p.Name, &p.ProviderType,
			&p.BaseURL, &p.Status, &p.Description)
	if err != nil {
		return nil, wrapWriteError(err, "创建供应商失败")
	}
	return p, nil
}

// UpdateProvider 更新模型供应商。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 供应商 ID
//   - name: [string] 显示名
//   - providerType: [string] 供应商类型
//   - baseURL: [string] 上游地址
//   - status: [string] 状态：active/disabled
//   - description: [string] 描述
//
// 返回说明：
//   - [*Provider] 更新后的供应商
//   - [error] 执行失败时的错误（不存在返回 ErrNotFound）
func (d *DB) UpdateProvider(
	ctx context.Context,
	id int64,
	name, providerType, baseURL, status, description string,
) (*Provider, error) {
	const q = `
		UPDATE providers
		SET name = $2, provider_type = $3, base_url = $4,
		    status = $5, description = $6, updated_at = now()
		WHERE id = $1
		RETURNING id, slug, name, provider_type, base_url, status, description`
	p := &Provider{}
	err := d.pool.QueryRow(ctx, q, id, name, providerType, baseURL,
		status, description).Scan(&p.ID, &p.Slug, &p.Name, &p.ProviderType,
		&p.BaseURL, &p.Status, &p.Description)
	if err != nil {
		return nil, wrapWriteError(err, "更新供应商失败")
	}
	return p, nil
}

// DeleteProvider 删除模型供应商。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 供应商 ID
//
// 返回说明：
//   - [error] 执行失败时的错误
//
// 说明：
//   - model_deployments.provider_id 是 ON DELETE RESTRICT，
//     供应商下还有部署实例时数据库会拒绝删除。
func (d *DB) DeleteProvider(ctx context.Context, id int64) error {
	return d.deleteCatalogRow(ctx, "providers", id, "供应商")
}

// CreateModel 新建逻辑模型。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - slug: [string] 唯一标识，即业务方请求里的模型名
//   - name: [string] 显示名
//   - modelType: [string] 模型类型：chat/embedding/rerank/image/audio/other
//   - description: [string] 描述
//   - capabilities: [map[string]any] 模型能力参数，nil 表示不声明能力
//
// 返回说明：
//   - [*Model] 创建后的模型
//   - [error] 执行失败时的错误（slug 冲突返回 ErrConflict）
func (d *DB) CreateModel(
	ctx context.Context,
	slug, name, modelType, description string,
	capabilities map[string]any,
) (*Model, error) {
	// 能力参数统一存成 JSONB。
	// nil 归一成空对象，避免库里出现 SQL NULL 导致读回时类型不一致。
	caps, err := json.Marshal(capabilities)
	if err != nil {
		return nil, fmt.Errorf("序列化模型能力参数失败: %w", err)
	}
	if len(caps) == 0 || string(caps) == "null" {
		caps = []byte("{}")
	}
	const q = `
		INSERT INTO models (slug, name, model_type, description, capabilities)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id, slug, name, model_type, status, description, capabilities`
	m := &Model{}
	var capsRaw []byte
	err = d.pool.QueryRow(ctx, q, slug, name, modelType, description, caps).Scan(
		&m.ID, &m.Slug, &m.Name, &m.ModelType,
		&m.Status, &m.Description, &capsRaw)
	if err != nil {
		return nil, wrapWriteError(err, "创建模型失败")
	}
	m.Capabilities = map[string]any{}
	if len(capsRaw) > 0 {
		if err := json.Unmarshal(capsRaw, &m.Capabilities); err != nil {
			return nil, fmt.Errorf("解析模型能力参数失败: %w", err)
		}
	}
	return m, nil
}

// UpdateModel 更新逻辑模型。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 模型 ID
//   - name: [string] 显示名
//   - modelType: [string] 模型类型
//   - status: [string] 状态：active/disabled
//   - description: [string] 描述
//   - capabilities: [map[string]any] 模型能力参数，nil 表示清空能力声明
//
// 返回说明：
//   - [*Model] 更新后的模型
//   - [error] 执行失败时的错误
func (d *DB) UpdateModel(
	ctx context.Context,
	id int64,
	name, modelType, status, description string,
	capabilities map[string]any,
) (*Model, error) {
	// 同 CreateModel：nil 归一成空对象，语义是「清空能力声明」。
	caps, err := json.Marshal(capabilities)
	if err != nil {
		return nil, fmt.Errorf("序列化模型能力参数失败: %w", err)
	}
	if len(caps) == 0 || string(caps) == "null" {
		caps = []byte("{}")
	}
	const q = `
		UPDATE models
		SET name = $2, model_type = $3, status = $4,
		    description = $5, capabilities = $6, updated_at = now()
		WHERE id = $1
		RETURNING id, slug, name, model_type, status, description, capabilities`
	m := &Model{}
	var capsRaw []byte
	err = d.pool.QueryRow(ctx, q, id, name, modelType, status, description, caps).
		Scan(&m.ID, &m.Slug, &m.Name, &m.ModelType,
			&m.Status, &m.Description, &capsRaw)
	if err != nil {
		return nil, wrapWriteError(err, "更新模型失败")
	}
	m.Capabilities = map[string]any{}
	if len(capsRaw) > 0 {
		if err := json.Unmarshal(capsRaw, &m.Capabilities); err != nil {
			return nil, fmt.Errorf("解析模型能力参数失败: %w", err)
		}
	}
	return m, nil
}

// DeleteModel 删除逻辑模型。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 模型 ID
//
// 返回说明：
//   - [error] 执行失败时的错误
//
// 说明：
//   - model_deployments.model_id 是 ON DELETE CASCADE，
//     删模型会连带删掉它的部署实例。
func (d *DB) DeleteModel(ctx context.Context, id int64) error {
	return d.deleteCatalogRow(ctx, "models", id, "模型")
}

// CreateModelDeployment 新建模型部署实例。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - modelID: [int64] 逻辑模型 ID
//   - providerID: [int64] 供应商 ID
//   - deploymentName: [string] 部署名
//   - upstreamModel: [string] 上游真实模型名
//   - priority: [int] 优先级，越小越优先
//   - weight: [int] 同优先级下的权重，必须大于 0
//   - tenantID: [int64] 归属租户，0 表示全局共享部署
//
// 返回说明：
//   - [*ModelDeployment] 创建后的部署实例
//   - [error] 执行失败时的错误
func (d *DB) CreateModelDeployment(
	ctx context.Context,
	modelID, providerID int64,
	deploymentName, upstreamModel string,
	priority, weight int,
	tenantID int64,
) (*ModelDeployment, error) {
	// tenantID=0 表示全局共享部署，落库写成 NULL 而非 0，
	// 避免 0 这个非法租户 ID 被后续 JOIN 当成真实租户。
	var tenantArg any
	if tenantID > 0 {
		tenantArg = tenantID
	}
	const q = `
		INSERT INTO model_deployments
		    (model_id, provider_id, deployment_name, upstream_model,
		     priority, weight, tenant_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, model_id, provider_id, deployment_name,
		          upstream_model, priority, weight, status,
		          COALESCE(tenant_id, 0)`
	dp := &ModelDeployment{}
	err := d.pool.QueryRow(ctx, q, modelID, providerID, deploymentName,
		upstreamModel, priority, weight, tenantArg).Scan(&dp.ID, &dp.ModelID,
		&dp.ProviderID, &dp.DeploymentName, &dp.UpstreamModel,
		&dp.Priority, &dp.Weight, &dp.Status, &dp.TenantID)
	if err != nil {
		return nil, wrapWriteError(err, "创建模型部署失败")
	}
	return dp, nil
}

// UpdateModelDeployment 更新模型部署实例。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 部署实例 ID
//   - deploymentName: [string] 部署名
//   - upstreamModel: [string] 上游真实模型名
//   - priority: [int] 优先级，越小越优先
//   - weight: [int] 同优先级下的权重，必须大于 0
//   - status: [string] 状态：active/disabled
//   - tenantID: [int64] 归属租户，0 表示全局共享部署
//
// 返回说明：
//   - [*ModelDeployment] 更新后的部署实例
//   - [error] 执行失败时的错误
func (d *DB) UpdateModelDeployment(
	ctx context.Context,
	id int64,
	deploymentName, upstreamModel string,
	priority, weight int,
	status string,
	tenantID int64,
) (*ModelDeployment, error) {
	// 同 CreateModelDeployment：0 归一成 NULL（全局共享）。
	var tenantArg any
	if tenantID > 0 {
		tenantArg = tenantID
	}
	const q = `
		UPDATE model_deployments
		SET deployment_name = $2, upstream_model = $3, priority = $4,
		    weight = $5, status = $6, tenant_id = $7, updated_at = now()
		WHERE id = $1
		RETURNING id, model_id, provider_id, deployment_name,
		          upstream_model, priority, weight, status,
		          COALESCE(tenant_id, 0)`
	dp := &ModelDeployment{}
	err := d.pool.QueryRow(ctx, q, id, deploymentName, upstreamModel,
		priority, weight, status, tenantArg).Scan(&dp.ID, &dp.ModelID,
		&dp.ProviderID, &dp.DeploymentName, &dp.UpstreamModel,
		&dp.Priority, &dp.Weight, &dp.Status, &dp.TenantID)
	if err != nil {
		return nil, wrapWriteError(err, "更新模型部署失败")
	}
	return dp, nil
}

// DeleteModelDeployment 删除模型部署实例。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 部署实例 ID
//
// 返回说明：
//   - [error] 执行失败时的错误
func (d *DB) DeleteModelDeployment(ctx context.Context, id int64) error {
	return d.deleteCatalogRow(ctx, "model_deployments", id, "模型部署")
}

// deleteCatalogRow 删除模型目录中的一行。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - table: [string] 表名
//   - id: [int64] 主键
//   - label: [string] 资源中文名，用于错误提示
//
// 返回说明：
//   - [error] 执行失败时的错误
//
// 说明：
//   - 影响行数为 0 说明该 ID 不存在，返回 ErrNotFound，
//   - 否则调用方会误以为删除成功了。
func (d *DB) deleteCatalogRow(
	ctx context.Context,
	table string,
	id int64,
	label string,
) error {
	q := fmt.Sprintf(`DELETE FROM %s WHERE id = $1`, table)
	tag, err := d.pool.Exec(ctx, q, id)
	if err != nil {
		return wrapWriteError(err, "删除"+label+"失败")
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
