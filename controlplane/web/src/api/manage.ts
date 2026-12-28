/**
 * 管理端查询类 API 调用。
 */

import { apiFetch, queryString } from './client'
import type {
  AlertEventPage,
  AlertRule,
  Application,
  AttemptStep,
  AuditLog,
  Budget,
  ComponentInstance,
  CostRecord,
  Credential,
  Department,
  IssueCredentialResult,
  Membership,
  Model,
  ModelDeployment,
  ModelPrice,
  Overview,
  Policy,
  PolicyRule,
  Project,
  Provider,
  RequestEvent,
  SubjectRef,
  Tenant,
  UsageStats,
} from './types'

/**
 * 读取概览指标。
 *
 * 参数说明：
 *   - tenantId: [number] 可选租户 ID；不传由后端按登录令牌锁定，
 *     仅平台管理员可显式指定（P0 安全约定：租户主体传参会被拒绝）
 *
 * 返回说明：
 *   - [Promise<Overview>] 概览指标
 */
export function fetchOverview(tenantId?: number): Promise<Overview> {
  return apiFetch<Overview>(`/api/v1/overview${queryString({ tenant_id: tenantId })}`)
}

/**
 * 查询用量统计。
 *
 * 参数说明：
 *   - params: [object] 查询条件
 *
 * 返回说明：
 *   - [Promise<UsageStats>] 用量统计
 */
export function fetchUsageStats(params: {
  tenant_id?: number
  subject_type?: string
  subject_id?: number
  model?: string
  from?: string
  to?: string
  interval?: 'hour' | 'day'
}): Promise<UsageStats> {
  return apiFetch<UsageStats>(
    `/api/v1/usage/stats${queryString({
      tenant_id: params.tenant_id,
      subject_type: params.subject_type,
      subject_id: params.subject_id,
      model: params.model,
      from: params.from,
      to: params.to,
      interval: params.interval,
    })}`,
  )
}

/**
 * 查询调用事件明细。
 *
 * 参数说明：
 *   - tenantId: [number] 租户 ID
 *   - limit: [number] 行数上限
 *
 * 返回说明：
 *   - [Promise<RequestEvent[]>] 事件列表
 */
export function fetchRequestEvents(params: {
  tenant_id?: number
  limit?: number
  offset?: number
  status?: string
  model?: string
}): Promise<RequestEvent[]> {
  return apiFetch<RequestEvent[]>(
    `/api/v1/usage/events${queryString({
      tenant_id: params.tenant_id,
      limit: params.limit,
      offset: params.offset,
      status: params.status,
      model: params.model,
    })}`,
  )
}

/**
 * 查询一次请求的 Fallback 降级链明细。
 *
 * 参数说明：
 *   - requestId: [string] 逻辑请求 ID
 *   - tenantId: [number] 租户 ID（越权防护，与调用流水查询同源）
 *
 * 返回说明：
 *   - [Promise<AttemptStep[]>] 按时间升序的尝试列表
 */
export function fetchRequestAttempts(
  requestId: string,
  tenantId?: number,
): Promise<AttemptStep[]> {
  return apiFetch<AttemptStep[]>(
    `/api/v1/usage/events/${encodeURIComponent(requestId)}/attempts${queryString({
      tenant_id: tenantId,
    })}`,
  )
}

/**
 * 查询成本明细。
 *
 * 参数说明：
 *   - tenantId: [number] 租户 ID
 *   - limit: [number] 行数上限
 *
 * 返回说明：
 *   - [Promise<CostRecord[]>] 成本列表
 */
export function fetchCostRecords(params: {
  tenant_id?: number
  limit?: number
  offset?: number
}): Promise<CostRecord[]> {
  return apiFetch<CostRecord[]>(
    `/api/v1/cost/records${queryString({
      tenant_id: params.tenant_id,
      limit: params.limit,
      offset: params.offset,
    })}`,
  )
}

/**
 * 列出企业。
 *
 * 返回说明：
 *   - [Promise<Tenant[]>] 企业列表
 */
export function fetchTenants(): Promise<Tenant[]> {
  return apiFetch<Tenant[]>('/api/v1/tenants')
}

/**
 * createTenant 创建企业。
 *
 * 参数说明：
 *   - slug: [string] 企业唯一短名
 *   - name: [string] 企业显示名
 *
 * 返回说明：
 *   - [Promise<Tenant>] 创建后的企业对象
 */
export function createTenant(slug: string, name: string): Promise<Tenant> {
  return apiFetch<Tenant>('/api/v1/tenants', {
    method: 'POST',
    body: JSON.stringify({ slug, name }),
  })
}

/**
 * 列出企业成员。
 *
 * 参数说明：
 *   - tenantId: [number] 租户 ID
 *
 * 返回说明：
 *   - [Promise<Membership[]>] 成员列表
 */
export function fetchTenantMembers(tenantId: number): Promise<Membership[]> {
  return apiFetch<Membership[]>(`/api/v1/tenants/${tenantId}/members`)
}

/**
 * 添加企业成员（用户不存在则自动创建）。
 *
 * 参数说明：
 *   - tenantId: [number] 租户 ID
 *   - payload: [object] 成员信息
 *
 * 返回说明：
 *   - [Promise<Membership>] 新建的成员关系
 */
export function addTenantMember(
  tenantId: number,
  payload: {
    username: string
    password?: string
    role: string
    display_name?: string
    email?: string
  },
): Promise<Membership> {
  return apiFetch<Membership>(`/api/v1/tenants/${tenantId}/members`, {
    method: 'POST',
    body: JSON.stringify(payload),
  })
}

/**
 * 移除企业成员。
 *
 * 参数说明：
 *   - tenantId: [number] 租户 ID
 *   - userId: [number] 用户 ID
 *   - role: [string] 角色短名
 *
 * 返回说明：
 *   - [Promise<{removed: boolean}>] 操作结果
 */
export function removeTenantMember(
  tenantId: number,
  userId: number,
  role: string,
): Promise<{ removed: boolean }> {
  return apiFetch<{ removed: boolean }>(
    `/api/v1/tenants/${tenantId}/members${queryString({
      user_id: userId,
      role,
    })}`,
    { method: 'DELETE' },
  )
}

/**
 * 列出策略。
 *
 * 参数说明：
 *   - tenantId: [number] 目标租户 ID；undefined 表示不显式传，
 *     由后端按登录令牌锁定租户（P0 安全约定：租户主体的查询串
 *     出现任何 tenant_id 值都会被 403 拒绝，包括 0）。
 *
 * 返回说明：
 *   - [Promise<Policy[]>] 策略列表
 */
export function fetchPolicies(tenantId?: number): Promise<Policy[]> {
  return apiFetch<Policy[]>(`/api/v1/policies${queryString({ tenant_id: tenantId })}`)
}

/**
 * 创建策略。
 *
 * 参数说明：
 *   - payload: [object] 策略信息
 *
 * 返回说明：
 *   - [Promise<Policy>] 新建的策略
 */
export function createPolicy(payload: {
  slug: string
  name: string
  description?: string
  tenant_id?: number
}): Promise<Policy> {
  return apiFetch<Policy>('/api/v1/policies', {
    method: 'POST',
    body: JSON.stringify(payload),
  })
}

/**
 * 发布策略。
 *
 * 参数说明：
 *   - policyId: [number] 策略 ID
 *
 * 返回说明：
 *   - [Promise<Policy>] 发布后的策略
 */
export function publishPolicy(policyId: number): Promise<Policy> {
  return apiFetch<Policy>(`/api/v1/policies/${policyId}/publish`, {
    method: 'POST',
  })
}

/**
 * 列出策略规则。
 *
 * 参数说明：
 *   - policyId: [number] 策略 ID
 *
 * 返回说明：
 *   - [Promise<PolicyRule[]>] 规则列表
 */
export function fetchPolicyRules(policyId: number): Promise<PolicyRule[]> {
  return apiFetch<PolicyRule[]>(`/api/v1/policies/${policyId}/rules`)
}

/**
 * 创建策略规则。
 *
 * 参数说明：
 *   - policyId: [number] 策略 ID
 *   - payload: [object] 规则内容
 *
 * 返回说明：
 *   - [Promise<PolicyRule>] 新建的规则
 */
export function createPolicyRule(
  policyId: number,
  payload: {
    subject_type: string
    subject_id: number
    effect?: string
    model_slug?: string
    rpm_limit?: number
    tpm_limit?: number
    max_tokens?: number
    description?: string
  },
): Promise<PolicyRule> {
  return apiFetch<PolicyRule>(`/api/v1/policies/${policyId}/rules`, {
    method: 'POST',
    body: JSON.stringify(payload),
  })
}

/**
 * 列出预算规则。
 *
 * 参数说明：
 *   - tenantId: [number] 目标租户 ID；undefined 表示不显式传（P0 约定同上）。
 *
 * 返回说明：
 *   - [Promise<Budget[]>] 预算列表
 */
export function fetchBudgets(tenantId?: number): Promise<Budget[]> {
  return apiFetch<Budget[]>(`/api/v1/budgets${queryString({ tenant_id: tenantId })}`)
}

/**
 * 设置预算规则。
 *
 * 参数说明：
 *   - payload: [object] 预算内容
 *
 * 返回说明：
 *   - [Promise<Budget>] 设置后的预算
 */
export function upsertBudget(payload: {
  subject_type: string
  subject_id: number
  class?: string
  limit_amount: number
  inherit_parents?: boolean
  description?: string
  tenant_id?: number
}): Promise<Budget> {
  return apiFetch<Budget>('/api/v1/budgets', {
    method: 'POST',
    body: JSON.stringify(payload),
  })
}

/**
 * 列出告警规则。
 *
 * 参数说明：
 *   - tenantId: [number] 目标租户 ID；undefined 表示不显式传（P0 约定）。
 *
 * 返回说明：
 *   - [Promise<AlertRule[]>] 告警规则列表
 */
export function fetchAlertRules(tenantId?: number): Promise<AlertRule[]> {
  return apiFetch<AlertRule[]>(`/api/v1/alert/rules${queryString({ tenant_id: tenantId })}`)
}

/**
 * 创建或更新告警规则。
 *
 * 参数说明：
 *   - payload: [object] 规则内容；id=0 表示新建
 *
 * 返回说明：
 *   - [Promise<AlertRule>] 保存后的规则
 *
 * 异常情况：
 *   - 主体未配置预算时后端返回 404，调用方需提示先配置预算
 */
export function upsertAlertRule(payload: {
  id?: number
  subject_type: string
  subject_id: number
  threshold_pct: number
  severity?: string
  enabled?: boolean
  description?: string
  tenant_id?: number
}): Promise<AlertRule> {
  return apiFetch<AlertRule>('/api/v1/alert/rules', {
    method: 'POST',
    body: JSON.stringify(payload),
  })
}

/**
 * 删除告警规则。
 *
 * 参数说明：
 *   - ruleId: [number] 规则 ID
 *
 * 返回说明：
 *   - [Promise<null>] 成功返回空
 */
export function deleteAlertRule(ruleId: number): Promise<null> {
  return apiFetch<null>(`/api/v1/alert/rules/${ruleId}`, {
    method: 'DELETE',
  })
}

/**
 * 分页列出告警事件。
 *
 * 参数说明：
 *   - params: [object] 查询条件；status 空表示全部
 *
 * 返回说明：
 *   - [Promise<AlertEventPage>] 分页结果
 */
export function fetchAlertEvents(params: {
  tenant_id?: number
  status?: string
  limit?: number
  offset?: number
}): Promise<AlertEventPage> {
  return apiFetch<AlertEventPage>(
    `/api/v1/alert/events${queryString({
      tenant_id: params.tenant_id,
      status: params.status,
      limit: params.limit,
      offset: params.offset,
    })}`,
  )
}

/**
 * 处理（解决）告警事件。
 *
 * 参数说明：
 *   - eventId: [number] 事件 ID
 *
 * 返回说明：
 *   - [Promise<null>] 成功返回空
 */
export function resolveAlertEvent(eventId: number): Promise<null> {
  return apiFetch<null>(`/api/v1/alert/events/${eventId}/resolve`, {
    method: 'POST',
  })
}

/**
 * 列出供应商。
 *
 * 返回说明：
 *   - [Promise<Provider[]>] 供应商列表
 */
export function fetchProviders(): Promise<Provider[]> {
  return apiFetch<Provider[]>('/api/v1/providers')
}

/**
 * 列出模型。
 *
 * 返回说明：
 *   - [Promise<Model[]>] 模型列表
 */
export function fetchModels(): Promise<Model[]> {
  return apiFetch<Model[]>('/api/v1/models')
}

/**
 * 列出模型部署实例。
 *
 * 参数说明：
 *   - modelId: [number] 模型 ID，0 表示全部
 *
 * 返回说明：
 *   - [Promise<ModelDeployment[]>] 部署列表
 */
export function fetchDeployments(modelId = 0): Promise<ModelDeployment[]> {
  return apiFetch<ModelDeployment[]>(
    `/api/v1/models/${modelId}/deployments`,
  )
}

/**
 * 新建模型供应商。
 *
 * 参数说明：
 *   - payload: [object] 供应商字段
 *
 * 返回说明：
 *   - [Promise<Provider>] 创建后的供应商
 */
export function createProvider(payload: {
  slug: string
  name: string
  provider_type?: string
  base_url?: string
  description?: string
}): Promise<Provider> {
  return apiFetch<Provider>('/api/v1/providers', {
    method: 'POST',
    body: JSON.stringify(payload),
  })
}

/**
 * 更新模型供应商。
 *
 * 参数说明：
 *   - providerId: [number] 供应商 ID
 *   - payload: [object] 待更新字段
 *
 * 返回说明：
 *   - [Promise<Provider>] 更新后的供应商
 */
export function updateProvider(
  providerId: number,
  payload: {
    name: string
    provider_type?: string
    base_url?: string
    status?: string
    description?: string
  },
): Promise<Provider> {
  return apiFetch<Provider>(`/api/v1/providers/${providerId}`, {
    method: 'PUT',
    body: JSON.stringify(payload),
  })
}

/**
 * 删除模型供应商。
 *
 * 参数说明：
 *   - providerId: [number] 供应商 ID
 *
 * 返回说明：
 *   - [Promise<null>] 操作结果
 */
export function deleteProvider(providerId: number): Promise<null> {
  return apiFetch<null>(`/api/v1/providers/${providerId}`, {
    method: 'DELETE',
  })
}

/**
 * 新建逻辑模型。
 *
 * 参数说明：
 *   - payload: [object] 模型字段
 *
 * 返回说明：
 *   - [Promise<Model>] 创建后的模型
 */
export function createModel(payload: {
  slug: string
  name: string
  model_type?: string
  description?: string
}): Promise<Model> {
  return apiFetch<Model>('/api/v1/models', {
    method: 'POST',
    body: JSON.stringify(payload),
  })
}

/**
 * 更新逻辑模型。
 *
 * 参数说明：
 *   - modelId: [number] 模型 ID
 *   - payload: [object] 待更新字段
 *
 * 返回说明：
 *   - [Promise<Model>] 更新后的模型
 */
export function updateModel(
  modelId: number,
  payload: {
    name: string
    model_type?: string
    status?: string
    description?: string
  },
): Promise<Model> {
  return apiFetch<Model>(`/api/v1/models/${modelId}`, {
    method: 'PUT',
    body: JSON.stringify(payload),
  })
}

/**
 * 删除逻辑模型。
 *
 * 参数说明：
 *   - modelId: [number] 模型 ID
 *
 * 返回说明：
 *   - [Promise<null>] 操作结果
 */
export function deleteModel(modelId: number): Promise<null> {
  return apiFetch<null>(`/api/v1/models/${modelId}`, {
    method: 'DELETE',
  })
}

/**
 * 新建模型部署实例。
 *
 * 参数说明：
 *   - modelId: [number] 逻辑模型 ID
 *   - payload: [object] 部署字段
 *
 * 返回说明：
 *   - [Promise<ModelDeployment>] 创建后的部署实例
 */
export function createDeployment(
  modelId: number,
  payload: {
    provider_id: number
    deployment_name: string
    upstream_model?: string
    priority?: number
    weight?: number
  },
): Promise<ModelDeployment> {
  return apiFetch<ModelDeployment>(`/api/v1/models/${modelId}/deployments`, {
    method: 'POST',
    body: JSON.stringify(payload),
  })
}

/**
 * 更新模型部署实例。
 *
 * 参数说明：
 *   - deploymentId: [number] 部署实例 ID
 *   - payload: [object] 待更新字段，priority 越小越优先
 *
 * 返回说明：
 *   - [Promise<ModelDeployment>] 更新后的部署实例
 */
export function updateDeployment(
  deploymentId: number,
  payload: {
    deployment_name: string
    upstream_model?: string
    priority?: number
    weight?: number
    status?: string
  },
): Promise<ModelDeployment> {
  return apiFetch<ModelDeployment>(`/api/v1/deployments/${deploymentId}`, {
    method: 'PUT',
    body: JSON.stringify(payload),
  })
}

/**
 * 删除模型部署实例。
 *
 * 参数说明：
 *   - deploymentId: [number] 部署实例 ID
 *
 * 返回说明：
 *   - [Promise<null>] 操作结果
 */
export function deleteDeployment(deploymentId: number): Promise<null> {
  return apiFetch<null>(`/api/v1/deployments/${deploymentId}`, {
    method: 'DELETE',
  })
}

/**
 * 列出组件实例。
 *
 * 参数说明：
 *   - componentType: [string] 按类型过滤，空字符串表示全部
 *
 * 返回说明：
 *   - [Promise<ComponentInstance[]>] 组件实例列表
 */
export function fetchComponents(
  componentType = '',
): Promise<ComponentInstance[]> {
  const query = componentType ? `?type=${componentType}` : ''
  return apiFetch<ComponentInstance[]>(`/api/v1/components${query}`)
}

/**
 * 登记组件实例。
 *
 * 参数说明：
 *   - payload: [object] 组件字段
 *
 * 返回说明：
 *   - [Promise<ComponentInstance>] 创建后的组件实例
 */
export function createComponent(payload: {
  name: string
  component_type: string
  version: string
  base_url?: string
  status?: string
  description?: string
}): Promise<ComponentInstance> {
  return apiFetch<ComponentInstance>('/api/v1/components', {
    method: 'POST',
    body: JSON.stringify(payload),
  })
}

/**
 * 更新组件实例。
 *
 * 参数说明：
 *   - componentId: [number] 组件实例 ID
 *   - payload: [object] 待更新字段
 *
 * 返回说明：
 *   - [Promise<ComponentInstance>] 更新后的组件实例
 */
export function updateComponent(
  componentId: number,
  payload: {
    name: string
    version: string
    base_url?: string
    status?: string
    description?: string
  },
): Promise<ComponentInstance> {
  return apiFetch<ComponentInstance>(`/api/v1/components/${componentId}`, {
    method: 'PUT',
    body: JSON.stringify(payload),
  })
}

/**
 * 删除组件实例。
 *
 * 参数说明：
 *   - componentId: [number] 组件实例 ID
 *
 * 返回说明：
 *   - [Promise<null>] 操作结果
 */
export function deleteComponent(componentId: number): Promise<null> {
  return apiFetch<null>(`/api/v1/components/${componentId}`, {
    method: 'DELETE',
  })
}

/**
 * 列出审计日志。
 *
 * 参数说明：
 *   - tenantId: [number] 租户 ID
 *   - limit: [number] 行数上限
 *
 * 返回说明：
 *   - [Promise<AuditLog[]>] 审计日志列表
 */
export function fetchAuditLogs(params: {
  tenant_id?: number
  limit?: number
  offset?: number
}): Promise<AuditLog[]> {
  return apiFetch<AuditLog[]>(
    `/api/v1/audit-logs${queryString({
      tenant_id: params.tenant_id,
      limit: params.limit,
      offset: params.offset,
    })}`,
  )
}

/**
 * 列出企业下的应用。
 *
 * 参数说明：
 *   - tenantId: [number] 企业 ID
 *
 * 返回说明：
 *   - [Promise<Application[]>] 应用列表
 */
export function fetchApplications(tenantId: number): Promise<Application[]> {
  return apiFetch<Application[]>(`/api/v1/tenants/${tenantId}/applications`)
}

/**
 * 列出企业下的部门。
 *
 * 参数说明：
 *   - tenantId: [number] 企业 ID
 *
 * 返回说明：
 *   - [Promise<Department[]>] 部门列表（含 path 与 depth）
 */
export function fetchDepartments(tenantId: number): Promise<Department[]> {
  return apiFetch<Department[]>(`/api/v1/tenants/${tenantId}/departments`)
}

/**
 * 列出企业下的项目。
 *
 * 参数说明：
 *   - tenantId: [number] 企业 ID
 *
 * 返回说明：
 *   - [Promise<Project[]>] 项目列表
 */
export function fetchProjects(tenantId: number): Promise<Project[]> {
  return apiFetch<Project[]>(`/api/v1/tenants/${tenantId}/projects`)
}

/**
 * 新建部门。
 *
 * 参数说明：
 *   - tenantId: [number] 企业 ID
 *   - payload: [object] 部门参数
 *
 * 返回说明：
 *   - [Promise<Department>] 新建的部门
 */
export function createDepartment(
  tenantId: number,
  payload: { slug: string; name: string; parent_id?: number },
): Promise<Department> {
  return apiFetch<Department>(
    `/api/v1/tenants/${tenantId}/departments`,
    { method: 'POST', body: JSON.stringify(payload) },
  )
}

/**
 * 新建项目。
 *
 * 参数说明：
 *   - tenantId: [number] 企业 ID
 *   - payload: [object] 项目参数
 *
 * 返回说明：
 *   - [Promise<Project>] 新建的项目
 */
export function createProject(
  tenantId: number,
  payload: { slug: string; name: string; department_id?: number; description?: string },
): Promise<Project> {
  return apiFetch<Project>(
    `/api/v1/tenants/${tenantId}/projects`,
    { method: 'POST', body: JSON.stringify(payload) },
  )
}

/**
 * 新建应用。
 *
 * 参数说明：
 *   - tenantId: [number] 企业 ID
 *   - payload: [object] 应用参数
 *
 * 返回说明：
 *   - [Promise<Application>] 新建的应用
 */
export function createApplication(
  tenantId: number,
  payload: { slug: string; name: string; project_id: number; description?: string },
): Promise<Application> {
  return apiFetch<Application>(
    `/api/v1/tenants/${tenantId}/applications`,
    { method: 'POST', body: JSON.stringify(payload) },
  )
}

/**
 * 删除部门。
 *
 * 参数说明：
 *   - tenantId: [number] 企业 ID
 *   - departmentId: [number] 部门 ID
 *
 * 返回说明：
 *   - [Promise<void>] 无返回值
 *
 * 异常情况：
 *   - 部门下仍有子节点：后端返回 409
 */
export function deleteDepartment(
  tenantId: number,
  departmentId: number,
): Promise<void> {
  return apiFetch<void>(
    `/api/v1/tenants/${tenantId}/departments/${departmentId}`,
    { method: 'DELETE' },
  )
}

/**
 * 删除项目。
 *
 * 参数说明：
 *   - tenantId: [number] 企业 ID
 *   - projectId: [number] 项目 ID
 *
 * 返回说明：
 *   - [Promise<void>] 无返回值
 *
 * 异常情况：
 *   - 项目下仍有应用：后端返回 409
 */
export function deleteProject(
  tenantId: number,
  projectId: number,
): Promise<void> {
  return apiFetch<void>(
    `/api/v1/tenants/${tenantId}/projects/${projectId}`,
    { method: 'DELETE' },
  )
}

/**
 * 删除应用。
 *
 * 参数说明：
 *   - tenantId: [number] 企业 ID
 *   - applicationId: [number] 应用 ID
 *
 * 返回说明：
 *   - [Promise<void>] 无返回值
 *
 * 异常情况：
 *   - 应用下仍有凭证：后端返回 409
 */
export function deleteApplication(
  tenantId: number,
  applicationId: number,
): Promise<void> {
  return apiFetch<void>(
    `/api/v1/tenants/${tenantId}/applications/${applicationId}`,
    { method: 'DELETE' },
  )
}

/**
 * 查询主体的组织链路。
 *
 * 参数说明：
 *   - subjectType: [string] 主体类型：tenant/department/project/application
 *   - subjectId: [number] 主体 ID
 *
 * 返回说明：
 *   - [Promise<SubjectRef[]>] 从企业根到该主体的祖先链
 */
export function fetchSubjectChain(
  subjectType: string,
  subjectId: number,
): Promise<SubjectRef[]> {
  return apiFetch<SubjectRef[]>(
    `/api/v1/subjects/${subjectType}/${subjectId}/chain`,
  )
}

/**
 * 列出企业凭证。
 *
 * 参数说明：
 *   - tenantId: [number] 企业 ID
 *   - applicationId: [number] 应用 ID，0 表示全部
 *
 * 返回说明：
 *   - [Promise<Credential[]>] 凭证列表
 */
export function fetchCredentials(
  tenantId = 0,
  applicationId = 0,
): Promise<Credential[]> {
  return apiFetch<Credential[]>(
    `/api/v1/credentials${queryString({
      tenant_id: tenantId,
      application_id: applicationId,
    })}`,
  )
}

/**
 * 签发应用凭证。
 *
 * 参数说明：
 *   - payload: [object] 签发参数
 *
 * 返回说明：
 *   - [Promise<IssueCredentialResult>] 凭证与明文密钥
 *
 * 说明：
 *   plaintext_key 只在本次响应中返回一次，之后无法再取回。
 */
export function issueCredential(payload: {
  tenant_id: number
  application_id: number
  name: string
  expires_at?: string
}): Promise<IssueCredentialResult> {
  return apiFetch<IssueCredentialResult>('/api/v1/credentials', {
    method: 'POST',
    body: JSON.stringify(payload),
  })
}

/**
 * 吊销应用凭证。
 *
 * 参数说明：
 *   - credentialId: [number] 凭证 ID
 *
 * 返回说明：
 *   - [Promise<{revoked: boolean}>] 操作结果
 */
export function revokeCredential(
  credentialId: number,
): Promise<{ revoked: boolean }> {
  return apiFetch<{ revoked: boolean }>(`/api/v1/credentials/${credentialId}`, {
    method: 'DELETE',
  })
}

/**
 * 列出模型价格。
 *
 * 参数说明：
 *   - modelSlug: [string] 模型标识，为空表示全部
 *
 * 返回说明：
 *   - [Promise<ModelPrice[]>] 价格版本列表
 */
export function fetchModelPrices(modelSlug = ''): Promise<ModelPrice[]> {
  return apiFetch<ModelPrice[]>(
    `/api/v1/model-prices${queryString({ model: modelSlug })}`,
  )
}

/**
 * 新增模型价格版本。
 *
 * 参数说明：
 *   - payload: [object] 价格内容
 *
 * 返回说明：
 *   - [Promise<ModelPrice>] 新建的���格版本
 *
 * 说明：
 *   调价不覆盖历史——新版本追加，老版本自动失效。
 */
export function upsertModelPrice(payload: {
  model_slug: string
  input_price: number
  output_price: number
  cached_price?: number
  currency?: string
  price_unit?: string
  effective_from?: string
}): Promise<ModelPrice> {  return apiFetch<ModelPrice>('/api/v1/model-prices', {
    method: 'POST',
    body: JSON.stringify(payload),
  })
}
