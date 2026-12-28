/**
 * 控制台使用的数据类型定义。
 *
 * 说明：
 *   - 字段名与控制面后端 JSON tag 保持一致。
 */

/** LoginRequest 是登录请求体。 */
export interface LoginRequest {
  /** username 是用户名。 */
  username: string
  /** password 是密码。 */
  password: string
  /** tenant_slug 是企业短名，平台管理员登录时可留空。 */
  tenant_slug?: string
}

/** LoginResponse 是登录响应数据。 */
export interface LoginResponse {
  /** access_token 是访问令牌。 */
  access_token: string
  /** refresh_token 是刷新令牌。 */
  refresh_token: string
  /** token_type 是令牌类型。 */
  token_type: string
  /** expires_in 是访问令牌有效期（秒）。 */
  expires_in: number
  /** user_id 是用户 ID。 */
  user_id: number
  /** username 是用户名。 */
  username: string
  /** tenant_id 是当前租户 ID。 */
  tenant_id: number
  /** permissions 是权限码列表。 */
  permissions: string[]
}

/** UserInfo 是用户基本信息。 */
export interface UserInfo {
  /** id 是用户 ID。 */
  id: number
  /** username 是用户名。 */
  username: string
  /** email 是邮箱。 */
  email: string
  /** display_name 是显示名。 */
  display_name: string
  /** status 是状态。 */
  status: string
}

/** MeResponse 是 /auth/me 响应数据。 */
export interface MeResponse {
  /** user 是用户信息。 */
  user: UserInfo
  /** tenant_id 是当前租户 ID，0 表示平台级。 */
  tenant_id: number
  /** is_platform_admin 是否平台管理员。 */
  is_platform_admin: boolean
  /** permissions 是权限码列表。 */
  permissions: string[]
}

/** Role 是角色定义。 */
export interface Role {
  /** id 是角色 ID。 */
  id: number
  /** slug 是角色短名。 */
  slug: string
  /** name 是角色名。 */
  name: string
  /** description 是描述。 */
  description: string
  /** is_builtin 是否内置角色。 */
  is_builtin: boolean
}

/** Tenant 是企业（租户）。 */
export interface Tenant {
  /** id 是租户 ID。 */
  id: number
  /** slug 是短名。 */
  slug: string
  /** name 是名称。 */
  name: string
  /** description 是描述。 */
  description: string
  /** status 是状态。 */
  status: string
  /** created_at 是创建时间。 */
  created_at: string
}

/** Department 是部门。 */
export interface Department {
  /** id 是部门 ID。 */
  id: number
  /** tenant_id 是所属企业 ID。 */
  tenant_id: number
  /** parent_id 是上级部门 ID，企业根下直属为 0。 */
  parent_id: number
  /** slug 是短名。 */
  slug: string
  /** name 是名称。 */
  name: string
  /** path 是物化路径，形如 /3/11/。 */
  path: string
  /** depth 是层级深度。 */
  depth: number
  /** status 是状态。 */
  status: string
}

/** Project 是项目。 */
export interface Project {
  /** id 是项目 ID。 */
  id: number
  /** tenant_id 是所属企业 ID。 */
  tenant_id: number
  /** department_id 是所属部门 ID，0 表示直接挂在企业下。 */
  department_id: number
  /** slug 是短名。 */
  slug: string
  /** name 是名称。 */
  name: string
  /** status 是状态。 */
  status: string
  /** description 是描述。 */
  description: string
  /** created_at 是创建时间。 */
  created_at: string
}

/** SubjectRef 是主体链上的一个节点。 */
export interface SubjectRef {
  /** type 是主体类型：tenant/department/project/application。 */
  type: string
  /** id 是主体 ID。 */
  id: number
  /** slug 是主体短名。 */
  slug: string
  /** name 是主体显示名。 */
  name: string
}

/** Membership 是成员关系。 */
export interface Membership {
  /** id 是成员关系 ID。 */
  id: number
  /** user_id 是用户 ID。 */
  user_id: number
  /** tenant_id 是租户 ID。 */
  tenant_id: number
  /** role_id 是角色 ID。 */
  role_id: number
  /** role_slug 是角色短名。 */
  role_slug: string
  /** username 是用户名。 */
  username: string
  /** created_at 是创建时间。 */
  created_at: string
}

/** Overview 是首页概览指标。 */
export interface Overview {
  /** tenant_count 是租户数量。 */
  tenant_count: number
  /** user_count 是用户数量。 */
  user_count: number
  /** policy_count 是策略数量。 */
  policy_count: number
  /** published_policy_count 是已发布策略数量。 */
  published_policy_count: number
  /** budget_count 是预算规则数量。 */
  budget_count: number
  /** model_count 是模型数量。 */
  model_count: number
  /** deployment_count 是部署实例数量。 */
  deployment_count: number
  /** request_count_24h 是 24 小时请求数。 */
  request_count_24h: number
  /** error_count_24h 是 24 小时失败数。 */
  error_count_24h: number
  /** token_count_24h 是 24 小时 Token 总量。 */
  token_count_24h: number
  /** cost_amount_24h 是 24 小时成本，单位「分」。 */
  cost_amount_24h: number
  /** avg_latency_ms_24h 是 24 小时平均延迟。 */
  avg_latency_ms_24h: number
}

/** UsageSummary 是用量汇总的一行。 */
export interface UsageSummary {
  /** bucket 是时间桶。 */
  bucket: string
  /** model_slug 是模型标识。 */
  model_slug: string
  /** request_count 是请求数。 */
  request_count: number
  /** input_tokens 是输入 Token。 */
  input_tokens: number
  /** output_tokens 是输出 Token。 */
  output_tokens: number
  /** cached_tokens 是缓存 Token。 */
  cached_tokens: number
  /** total_tokens 是 Token 总量。 */
  total_tokens: number
  /** error_count 是失败数。 */
  error_count: number
  /** avg_latency_ms 是平均延迟。 */
  avg_latency_ms: number
  /** p95_latency_ms 是 P95 延迟。 */
  p95_latency_ms: number
}

/** UsageStats 是用量统计结果。 */
export interface UsageStats {
  /** summary 是明细行。 */
  summary: UsageSummary[]
  /** total_requests 是总请求数。 */
  total_requests: number
  /** total_input_tokens 是总输入 Token。 */
  total_input_tokens: number
  /** total_output_tokens 是总输出 Token。 */
  total_output_tokens: number
  /** total_cost_amount 是总成本，单位「分」。 */
  total_cost_amount: number
}

/** RequestEvent 是调用事件明细。 */
export interface RequestEvent {
  /** id 是事件 ID。 */
  id: number
  /** request_id 是请求 ID。 */
  request_id: string
  /** model_slug 是模型标识。 */
  model_slug: string
  /** status 是状态：success/failed/rejected。 */
  status: string
  /** http_status 是 HTTP 状态码。 */
  http_status: number
  /** latency_ms 是延迟。 */
  latency_ms: number
  /** ttft_ms 是首字延迟。 */
  ttft_ms: number
  /** attempt_count 是尝试次数。 */
  attempt_count: number
  /** error_code 是错误码。 */
  error_code: string
  /** subject_type 是主体类型。 */
  subject_type: string
  /** subject_id 是主体 ID。 */
  subject_id: number
  /** occurred_at 是发生时间。 */
  occurred_at: string
  /** tenant_id 是归属企业 ID，0 表示未归属。 */
  tenant_id: number
}

/** AttemptStep 是 Fallback 降级链上的单次尝试明细。 */
export interface AttemptStep {
  /** attempt_id 是单次尝试 ID。 */
  attempt_id: string
  /** provider_slug 是供应商标识。 */
  provider_slug: string
  /** deployment_name 是部署名。 */
  deployment_name: string
  /** http_status 是本次尝试的 HTTP 状态码，0 表示未到达上游。 */
  http_status: number
  /** error_code 是错误码，空表示本次成功。 */
  error_code: string
  /** latency_ms 是本次尝试耗时。 */
  latency_ms: number
  /** input_tokens 是输入 Token。 */
  input_tokens: number
  /** output_tokens 是输出 Token。 */
  output_tokens: number
  /** cached_tokens 是缓存命中 Token。 */
  cached_tokens: number
  /** measurement_type 是测量类型：ACTUAL/ESTIMATED/UNKNOWN。 */
  measurement_type: string
  /** occurred_at 是发生时间。 */
  occurred_at: string
}

/** CostRecord 是成本明细。 */
export interface CostRecord {
  /** id 是记录 ID。 */
  id: number
  /** request_id 是请求 ID。 */
  request_id: string
  /** model_slug 是模型标识。 */
  model_slug: string
  /** price_version 是价格版本。 */
  price_version: number
  /** cost_amount 是金额，单位「分」。 */
  cost_amount: number
  /** currency 是币种。 */
  currency: string
  /** subject_type 是主体类型。 */
  subject_type: string
  /** subject_id 是主体 ID。 */
  subject_id: number
  /** occurred_at 是发生时间。 */
  occurred_at: string
  /** tenant_id 是归属企业 ID，0 表示未归属。 */
  tenant_id: number
}

/** Policy 是访问策略。 */
export interface Policy {
  /** id 是策略 ID。 */
  id: number
  /** tenant_id 是租户 ID。 */
  tenant_id: number
  /** slug 是策略标识。 */
  slug: string
  /** name 是名称。 */
  name: string
  /** description 是描述。 */
  description: string
  /** status 是状态：draft/published/disabled。 */
  status: string
  /** version 是版本号。 */
  version: number
  /** rule_count 是规则数。 */
  rule_count: number
  /** created_at 是创建时间。 */
  created_at: string
  /** updated_at 是最后修改时间。 */
  updated_at: string
}

/** PolicyRule 是策略规则。 */
export interface PolicyRule {
  /** id 是规则 ID。 */
  id: number
  /** policy_id 是所属策略。 */
  policy_id: number
  /** subject_type 是主体类型。 */
  subject_type: string
  /** subject_id 是主体 ID。 */
  subject_id: number
  /** effect 是效果：allow/deny。 */
  effect: string
  /** model_slug 是作用模型。 */
  model_slug: string
  /** rpm_limit 是 RPM 上限。 */
  rpm_limit: number
  /** tpm_limit 是 TPM 上限。 */
  tpm_limit: number
  /** max_tokens 是单请求最大输出 Token。 */
  max_tokens: number
  /** description 是描述。 */
  description: string
}

/** Budget 是预算规则。 */
export interface Budget {
  /** id 是预算 ID。 */
  id: number
  /** tenant_id 是租户 ID。 */
  tenant_id: number
  /** subject_type 是主体类型。 */
  subject_type: string
  /** subject_id 是主体 ID。 */
  subject_id: number
  /** class 是请求类别。 */
  class: string
  /** limit_amount 是加权 Token 上限。 */
  limit_amount: number
  /** inherit_parents 是否参与继承。 */
  inherit_parents: boolean
  /** weights 是计价权重。 */
  weights: Record<string, number>
  /** description 是描述。 */
  description: string
  /** updated_at 是最后修改时间。 */
  updated_at: string
}

/** AlertRule 是告警规则。 */
export interface AlertRule {
  /** id 是规则 ID。 */
  id: number
  /** tenant_id 是所属租户 ID。 */
  tenant_id: number
  /** subject_type 是监控主体类型。 */
  subject_type: string
  /** subject_id 是监控主体 ID。 */
  subject_id: number
  /** metric 是监控指标，本期为 budget_usage。 */
  metric: string
  /** threshold_pct 是触发阈值百分比。 */
  threshold_pct: number
  /** severity 是告警级别。 */
  severity: string
  /** enabled 是否启用。 */
  enabled: boolean
  /** description 是描述。 */
  description: string
  /** last_fired_at 是最近触发时间，未触发为 null。 */
  last_fired_at: string | null
  /** created_at 是创建时间。 */
  created_at: string
  /** updated_at 是更新时间。 */
  updated_at: string
}

/** AlertEvent 是告警事件。 */
export interface AlertEvent {
  /** id 是事件 ID。 */
  id: number
  /** tenant_id 是租户 ID。 */
  tenant_id: number
  /** alert_type 是告警类型。 */
  alert_type: string
  /** title 是告警标题。 */
  title: string
  /** severity 是告警级别。 */
  severity: string
  /** detail 是告警详情（用量、限额、占比等）。 */
  detail: Record<string, unknown>
  /** status 是处理状态：open/acknowledged/resolved。 */
  status: string
  /** rule_id 是触发规则 ID，手动告警为 0。 */
  rule_id: number
  /** day_key 是触发日标记。 */
  day_key: string
  /** created_at 是触发时间。 */
  created_at: string
  /** resolved_at 是解决时间，未解决为 null。 */
  resolved_at: string | null
}

/** AlertEventPage 是告警事件分页结果。 */
export interface AlertEventPage {
  /** items 是当前页事件。 */
  items: AlertEvent[]
  /** total 是总条数。 */
  total: number
}

/** Provider 是模型供应商。 */
export interface Provider {
  /** id 是供应商 ID。 */
  id: number
  /** slug 是唯一标识。 */
  slug: string
  /** name 是名称。 */
  name: string
  /** provider_type 是类型。 */
  provider_type: string
  /** base_url 是上游地址。 */
  base_url: string
  /** status 是状态。 */
  status: string
  /** description 是描述。 */
  description: string
}

/** Model 是逻辑模型。 */
export interface Model {
  /** id 是模型 ID。 */
  id: number
  /** slug 是模型标识。 */
  slug: string
  /** name 是名称。 */
  name: string
  /** model_type 是类型。 */
  model_type: string
  /** status 是状态。 */
  status: string
  /** description 是描述。 */
  description: string
  /** deployment_count 是部署实例数。 */
  deployment_count: number
}

/** ModelDeployment 是模型部署实例。 */
export interface ModelDeployment {
  /** id 是部署 ID。 */
  id: number
  /** model_id 是逻辑模型 ID。 */
  model_id: number
  /** model_slug 是逻辑模型标识。 */
  model_slug: string
  /** provider_id 是供应商 ID。 */
  provider_id: number
  /** provider_slug 是供应商标识。 */
  provider_slug: string
  /** deployment_name 是部署名。 */
  deployment_name: string
  /** upstream_model 是上游真实模型名。 */
  upstream_model: string
  /** priority 是优先级。 */
  priority: number
  /** weight 是权重。 */
  weight: number
  /** status 是状态。 */
  status: string
}

/** ComponentInstance 是一个开源组件实例的登记记录。 */
export interface ComponentInstance {
  /** id 是主键。 */
  id: number
  /** slug 是唯一标识。 */
  slug: string
  /** name 是显示名。 */
  name: string
  /** component_type 是组件类型：gateway/newapi/litellm/postgres/redis。 */
  component_type: string
  /** version 是固定版本号，禁止 latest。 */
  version: string
  /** base_url 是管理入口地址。 */
  base_url: string
  /** status 是运行状态：running/stopped/degraded/unknown。 */
  status: string
  /** health_detail 是最近一次健康检查的原始 JSON。 */
  health_detail: string
  /** last_checked_at 是最近一次健康检查时间。 */
  last_checked_at: string | null
  /** description 是描述。 */
  description: string
  /** created_at 是创建时间。 */
  created_at: string
  /** updated_at 是更新时间。 */
  updated_at: string
}

/** AuditLog 是审计日志。 */
export interface AuditLog {
  /** id 是日志 ID。 */
  id: number
  /** actor_id 是操作者 ID。 */
  actor_id: number
  /** actor_name 是操作者名。 */
  actor_name: string
  /** action 是操作动作。 */
  action: string
  /** resource_type 是资源类型。 */
  resource_type: string
  /** resource_id 是资源 ID。 */
  resource_id: string
  /** detail 是详情 JSON。 */
  detail: string
  /** created_at 是发生时间。 */
  created_at: string
}

/** Application 是应用（组织层级的最底层业务主体）。 */
export interface Application {
  /** id 是应用 ID。 */
  id: number
  /** tenant_id 是所属企业 ID。 */
  tenant_id: number
  /** project_id 是所属项目 ID。 */
  project_id: number
  /** slug 是应用标识。 */
  slug: string
  /** name 是应用名称。 */
  name: string
  /** description 是描述。 */
  description: string
  /** status 是状态。 */
  status: string
  /** created_at 是创建时间。 */
  created_at: string
}

/**
 * Credential 是应用访问凭证。
 *
 * 说明：
 *   明文密钥只在签发时返回一次，之后只能看到前缀。
 */
export interface Credential {
  /** id 是凭证 ID。 */
  id: number
  /** tenant_id 是所属企业 ID。 */
  tenant_id: number
  /** application_id 是所属应用 ID。 */
  application_id: number
  /** name 是凭证名称。 */
  name: string
  /** key_prefix 是密钥前缀，用于识别。 */
  key_prefix: string
  /** status 是状态：active/revoked。 */
  status: string
  /** expires_at 是过期时间，为空表示不过期。 */
  expires_at: string | null
  /** last_used_at 是最近使用时间。 */
  last_used_at: string | null
  /** created_at 是创建时间。 */
  created_at: string
}

/**
 * IssueCredentialResult 是签发凭证的结果。
 *
 * 说明：
 *   plaintext_key 只在本次响应里出现，刷新页面即丢失。
 */
export interface IssueCredentialResult {
  /** credential 是凭证元信息。 */
  credential: Credential
  /** plaintext_key 是明文密钥。 */
  plaintext_key: string
}

/** ModelPrice 是模型价格版本。 */
export interface ModelPrice {
  /** id 是价格记录 ID。 */
  id: number
  /** model_slug 是模型标识。 */
  model_slug: string
  /** price_version 是价格版本号，从 1 开始递增。 */
  price_version: number
  /** price_unit 是计价单位，如 per_1k_tokens。 */
  price_unit: string
  /** input_price 是输入单价。 */
  input_price: number
  /** output_price 是输出单价。 */
  output_price: number
  /** cached_price 是缓存命中单价。 */
  cached_price: number
  /** currency 是币种。 */
  currency: string
  /** effective_from 是生效起始时刻。 */
  effective_from: string
  /** effective_to 是生效结束时刻，为空表示当前生效。 */
  effective_to: string | null
}

/**
 * ReconciliationPeriod 是一个对账周期。
 *
 * 说明：
 *   对账 = 把外部导入的上游供应商账单与本地 usage 记录逐模型比对。
 *   tenant_id 为 0 表示平台级周期。
 */
export interface ReconciliationPeriod {
  /** id 是周期主键。 */
  id: number
  /** tenant_id 是租户 ID，0 表示平台级。 */
  tenant_id: number
  /** period_start 是周期起始时间（含）。 */
  period_start: string
  /** period_end 是周期结束时间（不含）。 */
  period_end: string
  /** status 是周期状态：pending / running / completed / failed。 */
  status: string
  /** trigger_type 是触发方式：manual / scheduled / api。 */
  trigger_type: string
  /** source_name 是账单来源标识。 */
  source_name: string
  /** currency 是结算币种。 */
  currency: string
  /** upstream_count 是上游账单条目数。 */
  upstream_count: number
  /** upstream_unparsed 是无法解析的账单行数。 */
  upstream_unparsed: number
  /** local_count 是本地账本参与比对的记录数。 */
  local_count: number
  /** token_diff 是上游减本地的 Token 差额。 */
  token_diff: number
  /** amount_diff_fen 是上游减本地的金额差额，单位「分」。 */
  amount_diff_fen: number
  /** diff_count 是差异明细条数。 */
  diff_count: number
  /** last_error 是最后一次错误描述。 */
  last_error: string
  /** created_at 是创建时间。 */
  created_at: string
  /** completed_at 是完成时间，进行中为 null。 */
  completed_at: string | null
}

/**
 * ReconciliationSnapshot 是按模型汇总的对账快照。
 *
 * 说明：
 *   每行 = 一个模型在周期内的「本地合计 vs 上游合计」对照。
 */
export interface ReconciliationSnapshot {
  /** model_slug 是模型标识。 */
  model_slug: string
  /** local_count 是本地账本记录数。 */
  local_count: number
  /** local_tokens 是本地账本 Token 总量。 */
  local_tokens: number
  /** local_amount_fen 是本地账本金额合计，单位「分」。 */
  local_amount_fen: number
  /** upstream_count 是上游账单条目数。 */
  upstream_count: number
  /** upstream_tokens 是上游账单 Token 总量。 */
  upstream_tokens: number
  /** upstream_amount_fen 是上游账单金额合计，单位「分」。 */
  upstream_amount_fen: number
  /** token_diff 是上游减本地的 Token 差额。 */
  token_diff: number
  /** amount_diff_fen 是上游减本地的金额差额，单位「分」。 */
  amount_diff_fen: number
  /** currency 是币种。 */
  currency: string
}

/**
 * ReconciliationDiff 是一条差异明细。
 *
 * 说明：
 *   usage_id 为 0 表示本地侧没有可定位的用量记录。
 */
export interface ReconciliationDiff {
  /** id 是差异明细主键。 */
  id: number
  /** diff_type 是差异类型：local_missing / upstream_missing / token_mismatch / amount_mismatch。 */
  diff_type: string
  /** model_slug 是差异涉及的模型。 */
  model_slug: string
  /** request_id 是可定位到的请求号，可能为空。 */
  request_id: string
  /** usage_id 是可定位到的本地用量记录 ID，0 表示没有对应记录。 */
  usage_id: number
  /** local_tokens 是本地侧 Token 数。 */
  local_tokens: number
  /** local_amount_fen 是本地侧金额，单位「分」。 */
  local_amount_fen: number
  /** upstream_tokens 是上游侧 Token 数。 */
  upstream_tokens: number
  /** upstream_amount_fen 是上游侧金额，单位「分」。 */
  upstream_amount_fen: number
  /** token_diff 是上游减本地的 Token 差额。 */
  token_diff: number
  /** amount_diff_fen 是上游减本地的金额差额，单位「分」。 */
  amount_diff_fen: number
  /** currency 是币种。 */
  currency: string
  /** detail 是人类可读的差异说明。 */
  detail: string
}

/**
 * ReconciliationDetail 是对账期间详情。
 *
 * 说明：
 *   period 是基本信息，snapshots 是按模型汇总的快照，
 *   diff_stats 是按差异类型统计的条数。
 */
export interface ReconciliationDetail {
  /** period 是周期基本信息。 */
  period: ReconciliationPeriod
  /** snapshots 是按模型汇总的快照列表。 */
  snapshots: ReconciliationSnapshot[]
  /** diff_stats 是按差异类型统计的条数。 */
  diff_stats: Record<string, number>
}

/**
 * DiffPage 是对账差异明细分页结果。
 */
export interface DiffPage {
  /** items 是当前页的差异明细。 */
  items: ReconciliationDiff[]
  /** total 是差异明细总条数。 */
  total: number
  /** page 是当前页码，从 1 开始。 */
  page: number
  /** page_size 是每页条数。 */
  page_size: number
}

/**
 * ReconciliationSchedule 是一条对账定时调度规则。
 */
export interface ReconciliationSchedule {
  /** id 是规则主键。 */
  id: number
  /** tenant_id 是归属租户 ID，0 表示平台级调度。 */
  tenant_id: number
  /** name 是规则名称。 */
  name: string
  /** period_offset_days 是账期往前推几个月，0 表示上个月。 */
  period_offset_days: number
  /** day_of_month 是每月触发的日子（1-28）。 */
  day_of_month: number
  /** run_hour 是触发时刻（0-23）。 */
  run_hour: number
  /** bill_source_url 是外部账单下载地址，空表示不自动取账单。 */
  bill_source_url: string
  /** bill_source_file 是本地账单文件路径，空表示不自动取账单。 */
  bill_source_file: string
  /** source_name 是账单来源标识。 */
  source_name: string
  /** currency 是结算币种。 */
  currency: string
  /** enabled 是启用状态。 */
  enabled: boolean
  /** last_run_at 是上次触发时间。 */
  last_run_at: string | null
  /** next_run_at 是下次触发时间。 */
  next_run_at: string | null
  /** last_status 是上次执行结果：success / failed / skipped。 */
  last_status: string
  /** last_error 是上次失败原因。 */
  last_error: string
  /** created_at 是创建时间。 */
  created_at: string
  /** updated_at 是最后修改时间。 */
  updated_at: string
}

/**
 * ImportBillResult 是导入上游账单并触发对账的结果。
 */
export interface ImportBillResult {
  /** period_id 是对账周期 ID。 */
  period_id: number
  /** parsed_count 是成功解析的账单条目数。 */
  parsed_count: number
  /** unparsed_count 是无法解析的账单行数。 */
  unparsed_count: number
  /** unparsed_details 是无法解析行的说明。 */
  unparsed_details: string[]
  /** diff_count 是差异明细条数。 */
  diff_count: number
  /** token_diff 是上游减本地的 Token 差额。 */
  token_diff: number
  /** amount_diff_fen 是上游减本地的金额差额，单位「分」。 */
  amount_diff_fen: number
}

/**
 * ConfigRevision 是一个配置版本。
 *
 * 说明：
 *   配置版本的内容写入后不可修改，只能新建版本或回滚——
 *   这是「任何时刻都能还原到某个已知配置」的前提。
 */
export interface ConfigRevision {
  /** id 是配置版本主键。 */
  id: number
  /** tenant_id 是所属租户 ID。 */
  tenant_id: number
  /** config_key 是配置项路径，如 quota.tenants / policy.default。 */
  config_key: string
  /** version 是同一配置项下的版本号，自增。 */
  version: number
  /** content 是配置内容的 JSON 快照。 */
  content: unknown
  /** content_hash 是内容哈希，用于幂等下发与去重。 */
  content_hash: string
  /** status 是状态：draft / published / rolled_back。 */
  status: string
  /** created_by 是创建者用户 ID，未记录时为 null。 */
  created_by: number | null
  /** created_at 是创建时间。 */
  created_at: string
  /** published_at 是发布时间，未发布时为 null。 */
  published_at: string | null
}

/**
 * ConfigDeployment 是一次配置下发记录。
 *
 * 说明：
 *   发布动作只是「创建一条下发记录」，真正下发由数据面拉取完成，
 *   完成后由数据面回写 status 与 error_detail。
 */
export interface ConfigDeployment {
  /** id 是下发记录主键。 */
  id: number
  /** revision_id 是被下发的配置版本 ID。 */
  revision_id: number
  /** tenant_id 是所属租户 ID。 */
  tenant_id: number
  /** config_key 是配置项路径（列表查询时由关联查询填充）。 */
  config_key: string
  /** revision_version 是配置版本号（列表查询时由关联查询填充）。 */
  revision_version: number
  /** target 是下发目标标识，如网关实例 ID 或 "all"。 */
  target: string
  /** status 是状态：pending / succeeded / failed。 */
  status: string
  /** error_detail 是失败原因，成功时为空串。 */
  error_detail: string
  /** created_at 是创建时间。 */
  created_at: string
  /** finished_at 是下发结束时间，未结束时为 null。 */
  finished_at: string | null
}

/**
 * ConfigChangeLog 是一条配置变更日志。
 */
export interface ConfigChangeLog {
  /** id 是变更日志主键。 */
  id: number
  /** tenant_id 是所属租户 ID。 */
  tenant_id: number
  /** config_key 是配置项路径。 */
  config_key: string
  /** from_version 是变更前版本号，首次发布为 0。 */
  from_version: number
  /** to_version 是变更后版本号。 */
  to_version: number
  /** operator 是操作者用户 ID，未记录时为 null。 */
  operator: number | null
  /** diff 是变更差异 JSON。 */
  diff: unknown
  /** request_id 是触发变更的请求 ID，用于串联调用链日志。 */
  request_id: string
  /** created_at 是变更时间。 */
  created_at: string
}

/**
 * ConfigPublishResult 是发布配置版本的结果。
 */
export interface ConfigPublishResult {
  /** deployment 是本次新建的下发记录。 */
  deployment: ConfigDeployment
  /** change_log 是本次新建的变更日志。 */
  change_log: ConfigChangeLog
  /** revision 是发布后的配置版本。 */
  revision: ConfigRevision
}

/**
 * Agent 是智能体注册表的单条记录。
 */
export interface Agent {
  /** id 是智能体主键。 */
  id: number
  /** tenant_id 是所属租户 ID。 */
  tenant_id: number
  /** slug 是租户内唯一的智能体标识（调用方在 X-Eatc-Agent 头里声明它）。 */
  slug: string
  /** name 是显示名。 */
  name: string
  /** description 是描述。 */
  description: string
  /** owner_user_id 是归属人用户 ID，0 表示暂未指定。 */
  owner_user_id: number
  /** status 是状态：active / disabled。 */
  status: string
  /** agent_type 是类型：chat / planner / tool_use。 */
  agent_type: string
  /** declared_scopes 是声明的权限范围。 */
  declared_scopes: string[]
  /** model_slug 是使用的模型标识，空表示未指定。 */
  model_slug: string
  /** created_at 是创建时间。 */
  created_at: string
  /** updated_at 是最后修改时间。 */
  updated_at: string
}

/**
 * AgentListResponse 是智能体列表响应。
 */
export interface AgentListResponse {
  /** items 是当前页的智能体列表。 */
  items: Agent[]
  /** total 是符合条件的总数。 */
  total: number
  /** limit 是本页上限。 */
  limit: number
  /** offset 是本页偏移。 */
  offset: number
}

/**
 * AgentAuditLog 是智能体行为审计流水的单条记录。
 */
export interface AgentAuditLog {
  /** id 是主键。 */
  id: number
  /** tenant_id 是所属租户 ID。 */
  tenant_id: number
  /** agent_id 是所属智能体 ID。 */
  agent_id: number
  /** request_id 是关联网关的请求 ID，可与网关日志对账。 */
  request_id: string
  /** action 是动作名，当前固定为 model_invoke。 */
  action: string
  /** resource 是操作对象标识（模型名）。 */
  resource: string
  /** result 是执行结果：success / failed / denied。 */
  result: string
  /** detail 是动作详情（模型、提供方、HTTP 状态、错误码等）。 */
  detail: Record<string, unknown>
  /** latency_ms 是动作耗时（毫秒）。 */
  latency_ms: number
  /** created_at 是发生时间。 */
  created_at: string
}

/**
 * AgentAuditListResponse 是智能体审计流水列表响应。
 */
export interface AgentAuditListResponse {
  /** items 是当前页的审计流水。 */
  items: AgentAuditLog[]
  /** total 是符合条件的总数。 */
  total: number
  /** limit 是本页上限。 */
  limit: number
  /** offset 是本页偏移。 */
  offset: number
}

/**
 * AgentAuditStats 是智能体行为统计结果。
 */
export interface AgentAuditStats {
  /** total 是动作总数。 */
  total: number
  /** success 是成功次数。 */
  success: number
  /** failed 是失败次数。 */
  failed: number
  /** denied 是被拒次数（含被熔断拦下的调用）。 */
  denied: number
  /** success_rate 是成功率（0-100 的百分数）。 */
  success_rate: number
  /** avg_latency_ms 是平均延迟（毫秒）。 */
  avg_latency_ms: number
}
