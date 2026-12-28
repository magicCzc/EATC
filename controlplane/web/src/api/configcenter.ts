/**
 * 配置中心 API 调用。
 *
 * 说明：
 *   - 配置中心管的是「配置版本 → 发布下发 → 变更留痕」这条链路，
 *     与策略额度页（策略规则 CRUD）不同：
 *       - 策略额度页改的是「规则本身」；
 *       - 配置中心管的是「配置的版本与发布过程」，内容不可变、可回滚、可追溯。
 *   - 平台管理员可查看全平台配置（不传 tenant_id），
 *     租户主体只能看自己的（后端按令牌锁定）。
 */

import { apiFetch, queryString } from './client'
import type {
  ConfigChangeLog,
  ConfigDeployment,
  ConfigPublishResult,
  ConfigRevision,
} from './types'

/**
 * 分页列出配置版本。
 *
 * 参数说明：
 *   - params: [object] 过滤与分页参数
 *     - config_key: [string] 配置项路径过滤，空表示不限
 *     - limit: [number] 行数上限（服务端封顶 200）
 *   - tenantId: [number] 租户 ID，0 表示全平台（仅平台管理员可用）
 *
 * 返回说明：
 *   - [Promise<ConfigRevision[]>] 配置版本列表
 */
export function fetchConfigRevisions(
  params: { config_key?: string; limit?: number } = {},
  tenantId?: number,
): Promise<ConfigRevision[]> {
  return apiFetch<ConfigRevision[]>(
    `/api/v1/config/revisions${queryString({
      tenant_id: tenantId,
      config_key: params.config_key,
      limit: params.limit,
    })}`,
  )
}

/**
 * 读取单个配置版本详情（含完整配置内容）。
 *
 * 参数说明：
 *   - revisionId: [number] 配置版本 ID
 *   - tenantId: [number] 租户 ID；undefined 表示不传（同上，勿传 0）
 *
 * 返回说明：
 *   - [Promise<ConfigRevision>] 配置版本详情
 *
 * 异常情况：
 *   - 版本不存在或越权：ApiError（404/403）
 */
export function fetchConfigRevision(
  revisionId: number,
  tenantId?: number,
): Promise<ConfigRevision> {
  return apiFetch<ConfigRevision>(
    `/api/v1/config/revisions/${revisionId}${queryString({
      tenant_id: tenantId,
    })}`,
  )
}

/**
 * 列出配置发布记录。
 *
 * 参数说明：
 *   - params: [object] 过滤与分页参数
 *     - config_key: [string] 配置项路径过滤，空表示不限
 *     - status: [string] 状态过滤：pending/succeeded/failed，空表示不限
 *     - limit: [number] 行数上限（服务端封顶 200）
 *   - tenantId: [number] 租户 ID；undefined 表示不传（平台管理员=全平台视图，
 *     租户主体=按令牌锁定）
 *
 * 返回说明：
 *   - [Promise<ConfigDeployment[]>] 发布记录列表
 *
 * 注意：
 *   - IMPORTANT: tenantId 必须传 undefined 而不是 0——
 *     queryString 会把 0 序列化成 "tenant_id=0"，
 *     后端 P0 约定租户主体带任何 tenant_id（含 0）都判 403。
 */
export function fetchConfigDeployments(
  params: { config_key?: string; status?: string; limit?: number } = {},
  tenantId?: number,
): Promise<ConfigDeployment[]> {
  return apiFetch<ConfigDeployment[]>(
    `/api/v1/config/deployments${queryString({
      tenant_id: tenantId,
      config_key: params.config_key,
      status: params.status,
      limit: params.limit,
    })}`,
  )
}

/**
 * 列出配置变更日志。
 *
 * 参数说明：
 *   - params: [object] 过滤与分页参数
 *     - config_key: [string] 配置项路径过滤，空表示不限
 *     - limit: [number] 行数上限（服务端封顶 200）
 *   - tenantId: [number] 租户 ID；undefined 表示不传（同上，勿传 0）
 *
 * 返回说明：
 *   - [Promise<ConfigChangeLog[]>] 变更日志列表
 */
export function fetchConfigChanges(
  params: { config_key?: string; limit?: number } = {},
  tenantId?: number,
): Promise<ConfigChangeLog[]> {
  return apiFetch<ConfigChangeLog[]>(
    `/api/v1/config/changes${queryString({
      tenant_id: tenantId,
      config_key: params.config_key,
      limit: params.limit,
    })}`,
  )
}

/**
 * 创建配置版本（草稿）。
 *
 * 参数说明：
 *   - params: [object] 请求参数
 *     - config_key: [string] 配置项路径，如 quota.tenants
 *     - content: [object] 配置内容，必须是合法 JSON 对象或数组
 *     - tenant_id: [number] 目标租户，缺省用当前上下文
 *
 * 返回说明：
 *   - [Promise<ConfigRevision>] 新建的配置版本
 *
 * 异常情况：
 *   - content 不是合法 JSON 对象/数组：ApiError（422）
 *   - 无 config:write 权限：ApiError（403）
 */
export function createConfigRevision(params: {
  config_key: string
  content: unknown
  tenant_id?: number
}): Promise<ConfigRevision> {
  return apiFetch<ConfigRevision>('/api/v1/config/revisions', {
    method: 'POST',
    body: JSON.stringify({
      config_key: params.config_key,
      content: params.content,
      tenant_id: params.tenant_id,
    }),
  })
}

/**
 * 发布配置版本（下发到目标）。
 *
 * 参数说明：
 *   - params: [object] 请求参数
 *     - revision_id: [number] 要发布的配置版本 ID
 *     - target: [string] 下发目标标识，缺省按 "all" 处理
 *     - tenant_id: [number] 目标租户，缺省用配置版本自身的归属租户
 *
 * 返回说明：
 *   - [Promise<ConfigPublishResult>] 发布结果（含下发记录与变更日志）
 *
 * 说明：
 *   - 发布是「创建下发记录」的动作：真正的下发由数据面拉取完成，
 *     随后通过 POST /api/v1/config/deployments/{id}/status 回写结果。
 */
export function publishConfigRevision(params: {
  revision_id: number
  target?: string
  tenant_id?: number
}): Promise<ConfigPublishResult> {
  return apiFetch<ConfigPublishResult>('/api/v1/config/deployments', {
    method: 'POST',
    body: JSON.stringify({
      revision_id: params.revision_id,
      target: params.target ?? 'all',
      tenant_id: params.tenant_id,
    }),
  })
}

/**
 * 回写配置下发结果。
 *
 * 参数说明：
 *   - deploymentId: [number] 下发记录 ID
 *   - params: [object] 请求参数
 *     - status: [string] 下发结果：succeeded / failed
 *     - error_detail: [string] 失败原因，成功时可为空
 *
 * 返回说明：
 *   - [Promise<ConfigDeployment>] 更新后的下发记录
 *
 * 异常情况：
 *   - status 不是合法取值：ApiError（422）
 */
export function updateConfigDeploymentStatus(
  deploymentId: number,
  params: { status: string; error_detail?: string },
): Promise<ConfigDeployment> {
  return apiFetch<ConfigDeployment>(
    `/api/v1/config/deployments/${deploymentId}/status`,
    {
      method: 'POST',
      body: JSON.stringify({
        status: params.status,
        error_detail: params.error_detail ?? '',
      }),
    },
  )
}
