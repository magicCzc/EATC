package auth

import (
	"strings"
)

// 权限码常量（与 0006_rbac_seed.sql 中的种子数据一一对应）。
const (
	// PermTenantRead 是查看企业权限。
	PermTenantRead = "org:tenant:read"
	// PermTenantWrite 是管理企业权限。
	PermTenantWrite = "org:tenant:write"
	// PermDepartmentRead 是查看部门权限。
	PermDepartmentRead = "org:department:read"
	// PermDepartmentWrite 是管理部门权限。
	PermDepartmentWrite = "org:department:write"
	// PermProjectRead 是查看项目权限。
	PermProjectRead = "org:project:read"
	// PermProjectWrite 是管理项目权限。
	PermProjectWrite = "org:project:write"
	// PermApplicationRead 是查看应用权限。
	PermApplicationRead = "org:application:read"
	// PermApplicationWrite 是管理应用权限。
	PermApplicationWrite = "org:application:write"
	// PermMemberRead 是查看成员权限。
	PermMemberRead = "org:member:read"
	// PermMemberWrite 是管理成员权限。
	PermMemberWrite = "org:member:write"
	// PermCredentialRead 是查看凭证权限。
	PermCredentialRead = "org:credential:read"
	// PermCredentialWrite 是管理凭证权限。
	PermCredentialWrite = "org:credential:write"
	// PermPolicyRead 是查看策略权限。
	PermPolicyRead = "policy:read"
	// PermPolicyWrite 是管理策略权限。
	PermPolicyWrite = "policy:write"
	// PermBudgetRead 是查看额度权限。
	PermBudgetRead = "budget:read"
	// PermBudgetWrite 是管理额度权限。
	PermBudgetWrite = "budget:write"
	// PermModelRead 是查看模型资源权限。
	PermModelRead = "model:read"
	// PermModelWrite 是管理模型资源权限。
	PermModelWrite = "model:write"
	// PermUsageRead 是查看用量权限。
	PermUsageRead = "usage:read"
	// PermCostRead 是查看成本权限。
	PermCostRead = "cost:read"
	// PermCostReconcileRead 是查看对账报表权限。
	//
	// 说明：
	//
	//	用于查询对账周期、周期快照与差异明细。
	PermCostReconcileRead = "cost:reconcile:read"
	// PermCostReconcileWrite 是执行对账权限。
	//
	// 说明：
	//
	//	用于导入上游账单并触发对账比对，
	//	属于写操作，只授予平台管理员与企业管理员。
	PermCostReconcileWrite = "cost:reconcile:write"
	// PermConfigRead 是查看配置权限。
	PermConfigRead = "config:read"
	// PermConfigWrite 是管理配置权限。
	PermConfigWrite = "config:write"
	// PermAgentRead 是查看智能体权限。
	//
	// 说明：用于查询智能体注册表、行为审计流水与行为统计。
	PermAgentRead = "agent:read"
	// PermAgentWrite 是管理智能体权限。
	//
	// 说明：用于注册、修改与禁用智能体。
	PermAgentWrite = "agent:write"
	// PermComponentRead 是查看组件权限。
	PermComponentRead = "component:read"
	// PermComponentWrite 是管理组件权限。
	PermComponentWrite = "component:write"
	// PermAuditRead 是查看审计权限。
	PermAuditRead = "audit:read"
	// PermAlertRead 是查看告警权限。
	//
	// 说明：
	//
	//	查询告警规则与告警事件，由 0011_alerts.sql 种子并绑定角色。
	PermAlertRead = "alert:read"
	// PermAlertWrite 是管理告警权限。
	//
	// 说明：
	//
	//	创建/启停/删除告警规则、处理（确认/解决）告警事件。
	PermAlertWrite = "alert:write"
	// PermSystemAdmin 是平台管理权限。
	//
	// 说明：
	//
	//	只有 platform_admin 角色拥有此权限，
	//	持有它意味着可以跨租户执行管理动作。
	PermSystemAdmin = "system:admin"
)

// Principal 是已认证的请求主体。
type Principal struct {
	// UserID 是用户 ID。
	UserID int64
	// Username 是用户名。
	Username string
	// TenantID 是当前租户上下文。
	//
	// 说明：
	//
	//	0 表示平台级身份（持 system:admin），可跨租户操作。
	//	大于 0 时所有租户级操作都必须限定在该租户内。
	TenantID int64
	// Permissions 是权限码集合。
	Permissions map[string]bool
	// TokenType 是当前令牌类型。
	TokenType string
}

// HasPermission 判断主体是否拥有某权限。
//
// 参数说明：
//   - code: [string] 权限码
//
// 返回说明：
//   - [bool] 是否拥有该权限
//
// 使用示例：
//
//	>>> p := auth.Principal{Permissions: map[string]bool{"org:tenant:read": true}}
//	>>> p.HasPermission(auth.PermTenantRead) // true
//	>>> p.HasPermission(auth.PermTenantWrite) // false
func (p *Principal) HasPermission(code string) bool {
	if p == nil || p.Permissions == nil {
		return false
	}
	return p.Permissions[code]
}

// IsPlatformAdmin 判断主体是否是平台管理员。
//
// 返回说明：
//   - [bool] 是否持有 system:admin 权限
func (p *Principal) IsPlatformAdmin() bool {
	return p.HasPermission(PermSystemAdmin)
}

// CanAccessTenant 判断主体能否访问指定租户。
//
// 参数说明：
//   - tenantID: [int64] 目标租户 ID
//
// 返回说明：
//   - [bool] 是否可访问
//
// 说明：
//
//	平台管理员可跨租户访问；普通主体只能访问令牌中绑定的租户。
//	租户边界是 PRD 的硬性要求——不能因为「有权限码」就跨租户读数据。
func (p *Principal) CanAccessTenant(tenantID int64) bool {
	if p == nil {
		return false
	}
	if p.IsPlatformAdmin() {
		return true
	}
	return p.TenantID > 0 && p.TenantID == tenantID
}

// BuildPermissionSet 把权限码列表转成查找集合。
//
// 参数说明：
//   - codes: []string 权限码列表
//
// 返回说明：
//   - [map[string]bool] 权限查找集合
func BuildPermissionSet(codes []string) map[string]bool {
	set := make(map[string]bool, len(codes))
	for _, c := range codes {
		set[strings.TrimSpace(c)] = true
	}
	return set
}
