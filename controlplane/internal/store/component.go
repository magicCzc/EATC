// Package store 的组件实例管理。
//
// 说明：
//   - component_instances 登记网关自身依赖的开源组件
//     （New API / LiteLLM / PostgreSQL / Redis 等）的部署信息与版本。
//   - PRD 原则 14 要求所有组件固定版本，因此 version 不允许 latest；
//   - PRD 最终验收项 #6 要求「能管理三个开源组件」。
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ComponentInstance 是一个开源组件实例的登记记录。
type ComponentInstance struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// Slug 是唯一标识。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// ComponentType 是组件类型：gateway/newapi/litellm/postgres/redis。
	ComponentType string `json:"component_type"`
	// Version 是固定版本号，不允许 latest。
	Version string `json:"version"`
	// BaseURL 是管理入口地址。
	BaseURL string `json:"base_url"`
	// Status 是运行状态：running/stopped/degraded/unknown。
	Status string `json:"status"`
	// HealthDetail 是最近一次健康检查的原始 JSON。
	HealthDetail json.RawMessage `json:"health_detail"`
	// LastCheckedAt 是最近一次健康检查时间。
	LastCheckedAt *time.Time `json:"last_checked_at"`
	// Description 是描述。
	Description string `json:"description"`
	// CreatedAt 是创建时间。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 是更新时间。
	UpdatedAt time.Time `json:"updated_at"`
}

// 组件类型白名单。
var allowedComponentTypes = map[string]bool{
	"gateway":  true,
	"newapi":   true,
	"litellm":  true,
	"postgres": true,
	"redis":    true,
}

// 组件状态白名单。
var allowedComponentStatus = map[string]bool{
	"running":  true,
	"stopped":  true,
	"degraded": true,
	"unknown":  true,
}

// ListComponentInstances 查询组件实例列表。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - componentType: [string] 按类型过滤，空字符串表示不过滤
//
// 返回说明：
//   - [[]ComponentInstance] 组件实例列表
//   - [error] 执行失败时的错误
func (d *DB) ListComponentInstances(
	ctx context.Context,
	componentType string,
) ([]ComponentInstance, error) {
	const q = `
		SELECT id, slug, name, component_type, version, base_url, status,
		       health_detail, last_checked_at, description, created_at, updated_at
		FROM component_instances
		WHERE ($1 = '' OR component_type = $1)
		ORDER BY component_type, slug`
	rows, err := d.pool.Query(ctx, q, componentType)
	if err != nil {
		return nil, fmt.Errorf("查询组件实例失败: %w", err)
	}
	defer rows.Close()

	out := []ComponentInstance{}
	for rows.Next() {
		var c ComponentInstance
		if err := rows.Scan(&c.ID, &c.Slug, &c.Name, &c.ComponentType,
			&c.Version, &c.BaseURL, &c.Status, &c.HealthDetail,
			&c.LastCheckedAt, &c.Description, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, fmt.Errorf("扫描组件实例失败: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历组件实例失败: %w", err)
	}
	return out, nil
}

// GetComponentInstance 按 ID 查询单个组件实例。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 组件实例 ID
//
// 返回说明：
//   - [*ComponentInstance] 组件实例
//   - [error] 执行失败时的错误（不存在返回 ErrNotFound）
func (d *DB) GetComponentInstance(
	ctx context.Context,
	id int64,
) (*ComponentInstance, error) {
	const q = `
		SELECT id, slug, name, component_type, version, base_url, status,
		       health_detail, last_checked_at, description, created_at, updated_at
		FROM component_instances
		WHERE id = $1`
	var c ComponentInstance
	err := d.pool.QueryRow(ctx, q, id).Scan(&c.ID, &c.Slug, &c.Name,
		&c.ComponentType, &c.Version, &c.BaseURL, &c.Status, &c.HealthDetail,
		&c.LastCheckedAt, &c.Description, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("查询组件实例失败: %w", err)
	}
	return &c, nil
}

// CreateComponentInstance 登记一个组件实例。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - slug: [string] 唯一标识
//   - name: [string] 显示名
//   - componentType: [string] 组件类型
//   - version: [string] 固定版本号
//   - baseURL: [string] 管理入口地址
//   - status: [string] 运行状态
//   - description: [string] 描述
//
// 返回说明：
//   - [*ComponentInstance] 创建后的组件实例
//   - [error] 执行失败时的错误（slug 冲突返回 ErrConflict）
func (d *DB) CreateComponentInstance(
	ctx context.Context,
	slug, name, componentType, version, baseURL, status, description string,
) (*ComponentInstance, error) {
	const q = `
		INSERT INTO component_instances
		    (slug, name, component_type, version, base_url, status, description)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, slug, name, component_type, version, base_url, status,
		          health_detail, last_checked_at, description, created_at, updated_at`
	c := &ComponentInstance{}
	err := d.pool.QueryRow(ctx, q, slug, name, componentType, version,
		baseURL, status, description).Scan(&c.ID, &c.Slug, &c.Name,
		&c.ComponentType, &c.Version, &c.BaseURL, &c.Status, &c.HealthDetail,
		&c.LastCheckedAt, &c.Description, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return nil, wrapWriteError(err, "登记组件实例失败")
	}
	return c, nil
}

// UpdateComponentInstance 更新组件实例。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 组件实例 ID
//   - name: [string] 显示名
//   - version: [string] 固定版本号
//   - baseURL: [string] 管理入口地址
//   - status: [string] 运行状态
//   - description: [string] 描述
//
// 返回说明：
//   - [*ComponentInstance] 更新后的组件实例
//   - [error] 执行失败时的错误
func (d *DB) UpdateComponentInstance(
	ctx context.Context,
	id int64,
	name, version, baseURL, status, description string,
) (*ComponentInstance, error) {
	const q = `
		UPDATE component_instances
		SET name = $2, version = $3, base_url = $4, status = $5,
		    description = $6, updated_at = now()
		WHERE id = $1
		RETURNING id, slug, name, component_type, version, base_url, status,
		          health_detail, last_checked_at, description, created_at, updated_at`
	c := &ComponentInstance{}
	err := d.pool.QueryRow(ctx, q, id, name, version, baseURL, status,
		description).Scan(&c.ID, &c.Slug, &c.Name, &c.ComponentType,
		&c.Version, &c.BaseURL, &c.Status, &c.HealthDetail,
		&c.LastCheckedAt, &c.Description, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, wrapWriteError(err, "更新组件实例失败")
	}
	return c, nil
}

// UpdateComponentHealth 更新组件实例的健康检查结果。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 组件实例 ID
//   - status: [string] 检查得出的状态
//   - detail: [json.RawMessage] 健康检查返回的原始 JSON
//
// 返回说明：
//   - [error] 执行失败时的错误
//
// 说明：
//   - 这是健康巡检写入的路径，
//   - 与用户手工改状态分开，避免把「巡检失败」误当成「人工停机」。
func (d *DB) UpdateComponentHealth(
	ctx context.Context,
	id int64,
	status string,
	detail json.RawMessage,
) error {
	if len(detail) == 0 {
		detail = json.RawMessage(`{}`)
	}
	const q = `
		UPDATE component_instances
		SET status = $2, health_detail = $3, last_checked_at = now(),
		    updated_at = now()
		WHERE id = $1`
	tag, err := d.pool.Exec(ctx, q, id, status, detail)
	if err != nil {
		return fmt.Errorf("更新组件健康状态失败: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteComponentInstance 删除组件实例。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 组件实例 ID
//
// 返回说明：
//   - [error] 执行失败时的错误
func (d *DB) DeleteComponentInstance(ctx context.Context, id int64) error {
	const q = `DELETE FROM component_instances WHERE id = $1`
	tag, err := d.pool.Exec(ctx, q, id)
	if err != nil {
		return wrapWriteError(err, "删除组件实例失败")
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
