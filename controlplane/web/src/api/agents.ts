/**
 * 智能体治理 API 调用层。
 *
 * 说明：
 *   - 管的是「智能体注册表 → 行为审计流水 → 行为统计」这条治理链路；
 *   - 熔断下发（控制面 → 网关的禁用名单）走的是数据面通道
 *     /api/v1/dataplane/agent-blocklist，不在本文件里，
 *     因为那是给网关拉取用的，不是给人操作用的。
 *   - IMPORTANT: 租户主体查询时不能带任何 tenant_id 参数
 *     （后端 P0 约定：出现任何 tenant_id 含 0 都判 403）。
 *     平台管理员的「全平台」必须靠「不传该参数」实现，
 *     不能传 0 —— queryString 会把 0 序列化成 "tenant_id=0"。
 */

import { apiFetch, queryString } from './client'
import type {
  Agent,
  AgentAuditStats,
  AgentListResponse,
  AgentAuditListResponse,
} from './types'

/**
 * 查询智能体列表。
 *
 * 参数说明：
 *   - params: [object] 查询条件
 *     - status: [string] 可选状态过滤：active / disabled
 *     - limit: [number] 可选分页上限
 *     - offset: [number] 可选分页偏移
 *   - tenantId: [number] 可选租户 ID；不传由后端按登录令牌锁定，
 *     仅平台管理员可显式指定
 *
 * 返回说明：
 *   - [Promise<AgentListResponse>] 智能体列表
 */
export function fetchAgents(
  params: {
    status?: string
    limit?: number
    offset?: number
  } = {},
  tenantId?: number,
): Promise<AgentListResponse> {
  return apiFetch<AgentListResponse>(
    `/api/v1/agents${queryString({
      tenant_id: tenantId,
      status: params.status,
      limit: params.limit,
      offset: params.offset,
    })}`,
  )
}

/**
 * 查询单个智能体详情。
 *
 * 参数说明：
 *   - agentId: [number] 智能体 ID
 *
 * 返回说明：
 *   - [Promise<Agent>] 智能体详情
 */
export function fetchAgent(agentId: number): Promise<Agent> {
  return apiFetch<Agent>(`/api/v1/agents/${agentId}`)
}

/**
 * 查询智能体的行为审计流水。
 *
 * 参数说明：
 *   - agentId: [number] 智能体 ID
 *   - params: [object] 查询条件
 *     - from / to: [string] 可选时间区间（RFC3339）
 *     - limit / offset: [number] 可选分页参数
 *
 * 返回说明：
 *   - [Promise<AgentAuditListResponse>] 审计流水列表
 */
export function fetchAgentAuditLogs(
  agentId: number,
  params: {
    from?: string
    to?: string
    limit?: number
    offset?: number
  } = {},
): Promise<AgentAuditListResponse> {
  return apiFetch<AgentAuditListResponse>(
    `/api/v1/agents/${agentId}/audit${queryString({
      from: params.from,
      to: params.to,
      limit: params.limit,
      offset: params.offset,
    })}`,
  )
}

/**
 * 查询智能体的行为统计。
 *
 * 参数说明：
 *   - agentId: [number] 智能体 ID
 *   - params: [object] 查询条件
 *     - from / to: [string] 可选时间区间（RFC3339）
 *
 * 返回说明：
 *   - [Promise<AgentAuditStats>] 行为统计
 */
export function fetchAgentAuditStats(
  agentId: number,
  params: { from?: string; to?: string } = {},
): Promise<AgentAuditStats> {
  return apiFetch<AgentAuditStats>(
    `/api/v1/agents/${agentId}/stats${queryString({
      from: params.from,
      to: params.to,
    })}`,
  )
}

/**
 * 注册智能体。
 *
 * 参数说明：
 *   - params: [object] 注册信息
 *     - slug: [string] 租户内唯一的智能体标识（必填）
 *     - name: [string] 显示名；不传时后端回退成 slug
 *     - description: [string] 描述
 *     - agent_type: [string] 类型：chat / planner / tool_use
 *     - declared_scopes: [string[]] 声明的权限范围
 *     - model_slug: [string] 使用的模型标识
 *     - tenant_id: [number] 归属租户；租户主体不用传，
 *       平台管理员必须传（否则后端报「缺少 tenant_id」）
 *
 * 返回说明：
 *   - [Promise<Agent>] 注册后的智能体
 */
export function createAgent(params: {
  slug: string
  name?: string
  description?: string
  agent_type?: string
  declared_scopes?: string[]
  model_slug?: string
  tenant_id?: number
}): Promise<Agent> {
  return apiFetch<Agent>('/api/v1/agents', {
    method: 'POST',
    body: JSON.stringify(params),
  })
}

/**
 * 更新智能体信息。
 *
 * 参数说明：
 *   - agentId: [number] 智能体 ID
 *   - params: [object] 待更新字段；未传的字段保持不变
 *
 * 返回说明：
 *   - [Promise<Agent>] 更新后的智能体
 */
export function updateAgent(
  agentId: number,
  params: {
    name?: string
    description?: string
    status?: string
    declared_scopes?: string[]
  },
): Promise<Agent> {
  return apiFetch<Agent>(`/api/v1/agents/${agentId}`, {
    method: 'PATCH',
    body: JSON.stringify(params),
  })
}

/**
 * 禁用智能体。
 *
 * 说明：
 *   - 禁用后该智能体会进入控制面下发给网关的熔断名单，
 *     网关在下一个轮询周期（默认 5 秒）内停止放行它的调用；
 *   - NOTE: 禁用不可逆——后端只提供 disable，没有 enable 端点。
 *     重新启用走 PATCH status=active。
 *
 * 参数说明：
 *   - agentId: [number] 智能体 ID
 *
 * 返回说明：
 *   - [Promise<Agent>] 禁用后的智能体
 */
export function disableAgent(agentId: number): Promise<Agent> {
  return apiFetch<Agent>(`/api/v1/agents/${agentId}/disable`, {
    method: 'POST',
  })
}
