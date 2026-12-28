/**
 * 权限码常量。
 *
 * 说明：
 *   - 与后端 `controlplane/internal/auth/rbac.go` 中的定义一一对应。
 *   - 页面用这些常量做写操作按钮的门控：
 *     没有写权限的用户看不到按钮，而不是点下去收到 403。
 */

/** 权限码常量集合。 */
export const PERM = {
  /** org:tenant:read 查看企业。 */
  tenantRead: 'org:tenant:read',
  /** org:tenant:write 创建/修改企业。 */
  tenantWrite: 'org:tenant:write',
  /** org:department:read 查看部门。 */
  departmentRead: 'org:department:read',
  /** org:department:write 管理部门。 */
  departmentWrite: 'org:department:write',
  /** org:project:read 查看项目。 */
  projectRead: 'org:project:read',
  /** org:project:write 管理项目。 */
  projectWrite: 'org:project:write',
  /** org:application:read 查看应用。 */
  applicationRead: 'org:application:read',
  /** org:application:write 管理应用。 */
  applicationWrite: 'org:application:write',
  /** org:member:read 查看成员。 */
  memberRead: 'org:member:read',
  /** org:member:write 管理成员。 */
  memberWrite: 'org:member:write',
  /** org:credential:read 查看凭证。 */
  credentialRead: 'org:credential:read',
  /** org:credential:write 签发/吊销凭证。 */
  credentialWrite: 'org:credential:write',
  /** policy:read 查看策略。 */
  policyRead: 'policy:read',
  /** policy:write 管理策略。 */
  policyWrite: 'policy:write',
  /** budget:read 查看预算。 */
  budgetRead: 'budget:read',
  /** budget:write 管理预算。 */
  budgetWrite: 'budget:write',
  /** model:read 查看模型目录。 */
  modelRead: 'model:read',
  /** model:write 管理模型目录。 */
  modelWrite: 'model:write',
  /** config:read 查看配置。 */
  configRead: 'config:read',
  /** config:write 管理价格与配置。 */
  configWrite: 'config:write',
  /** component:read 查看组件实例。 */
  componentRead: 'component:read',
  /** component:write 管理组件实例。 */
  componentWrite: 'component:write',
  /** usage:read 查看用量。 */
  usageRead: 'usage:read',
  /** cost:read 查看成本。 */
  costRead: 'cost:read',
  /** cost:reconcile:read 查看对账报表（期间/快照/差异）。 */
  reconcileRead: 'cost:reconcile:read',
  /** cost:reconcile:write 导入上游账单并触发对账。 */
  reconcileWrite: 'cost:reconcile:write',
  /** audit:read 查看审计日志。 */
  auditRead: 'audit:read',
  /** alert:read 查看告警规则与事件。 */
  alertRead: 'alert:read',
  /** alert:write 管理告警规则、处理事件。 */
  alertWrite: 'alert:write',
} as const
