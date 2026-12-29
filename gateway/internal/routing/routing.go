// Package routing 实现网关侧的「模型 → 候选部署链」路由决策。
//
// 存在理由（对应 PRD 缺口 #3 多部署路由与 Fallback）：
//
//	控制面已经有 models → model_deployments → providers 三层结构，
//	priority（优先级）与 weight（同级权重）字段也早就有了，
//	但此前没有任何代码把它翻译成数据面可执行的决策——
//	控制面改完，网关行为纹丝不动。
//	本包补齐这段翻译：接收控制面下发的路由规则，
//	按「优先级分组 + 组内加权随机 + 失败降级」产出候选链。
//
// 设计取舍：
//
//  1. 规则以「逻辑模型名」为键。调用方请求体里的 model 字段
//     写的是逻辑模型名，网关据此查候选链。
//  2. 候选链的顺序即降级顺序：先在最小 priority 组内按 weight
//     加权随机选一个，失败时按 priority 升序往后降级。
//  3. 规则热更新：控制面改部署后，网关下次轮询即生效，
//     更新失败沿用旧快照（fail-safe，与额度/限流规则源一致）。
package routing

import (
	"math/rand"
	"sort"
	"sync"
)

// Deployment 是模型的一个部署候选。
type Deployment struct {
	// ProviderSlug 是供应商标识。
	//
	// IMPORTANT: 这是与网关侧 upstream 配置的关联键。
	// 网关按它找到本地配置的上游地址与渠道凭证——
	// 凭证永远留在网关侧，不经控制面下发。
	ProviderSlug string `json:"provider_slug"`
	// DeploymentName 是部署名（同一供应商下的实例区分）。
	DeploymentName string `json:"deployment_name"`
	// UpstreamModel 是上游真实模型名。
	//
	// 说明：调用方请求里写的是逻辑模型名，
	// 但供应商后端只认自己的模型名，转发前必须改写。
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

// Rule 是单个逻辑模型的路由规则。
type Rule struct {
	// ModelSlug 是逻辑模型标识，即调用方在请求体 model 字段里写的名字。
	ModelSlug string `json:"model_slug"`
	// Deployments 是候选部署链。
	Deployments []Deployment `json:"deployments"`
	// Capabilities 是该逻辑模型的能力参数。
	//
	// 说明：
	//
	//	网关据此决定「按什么参数名注入输出上限」——
	//	部分推理模型只认 max_completion_tokens，
	//	盲注 max_tokens 会让上游直接返回 400。
	//
	//	空 map 表示能力未知，网关退化为「只裁剪不注入」的保守行为。
	Capabilities map[string]any `json:"capabilities"`
}

// Ruleset 是路由规则集。
type Ruleset struct {
	// GeneratedAt 是规则集生成时刻。
	GeneratedAt string `json:"generated_at"`
	// Revision 是规则版本标识，供两侧日志对账使用。
	Revision string `json:"revision"`
	// Routes 是路由规则列表。
	Routes []Rule `json:"routes"`
}

// Table 是可热更新的路由规则表。
//
// 并发安全：读路径（Lookup）用读锁，写路径（Apply）用写锁。
// 路由决策在每个请求的关键路径上，锁竞争必须足够小。
type Table struct {
	// mu 保护 rules、caps 与 revision。
	mu sync.RWMutex
	// rules 是按逻辑模型名索引的候选链。
	rules map[string][]Deployment
	// caps 是按逻辑模型名索引的能力参数。
	caps map[string]map[string]any
	// revision 是当前规则版本号。
	revision string
}

// NewTable 创建空的路由规则表。
//
// 返回说明：
//   - [*Table] 规则表实例
func NewTable() *Table {
	return &Table{
		rules: make(map[string][]Deployment),
		caps:  make(map[string]map[string]any),
	}
}

// Apply 应用新的规则集（热更新）。
//
// 参数说明：
//   - rs: [*Ruleset] 新的规则集
//
// 说明：
//
//	按 priority 升序排序后存储：候选链的顺序即降级顺序，
//	网关取候选时不需要再排序。
//	权重非法（<= 0）的部署按 1 处理——数据库有 CHECK 约束，
//	这里是防御性兜底，避免除零。
func (t *Table) Apply(rs *Ruleset) {
	if rs == nil {
		return
	}

	built := make(map[string][]Deployment, len(rs.Routes))
	builtCaps := make(map[string]map[string]any, len(rs.Routes))
	for _, r := range rs.Routes {
		deps := make([]Deployment, len(r.Deployments))
		copy(deps, r.Deployments)
		// 候选链按优先级升序：priority 越小越靠前，即降级顺序。
		sort.SliceStable(deps, func(i, j int) bool {
			return deps[i].Priority < deps[j].Priority
		})
		// 权重兜底：非法值按 1 处理，防止加权计算除零。
		for i := range deps {
			if deps[i].Weight <= 0 {
				deps[i].Weight = 1
			}
		}
		built[r.ModelSlug] = deps
		// 能力参数：空 map 也要存，让「能力未知」与「未下发」可区分。
		caps := r.Capabilities
		if caps == nil {
			caps = map[string]any{}
		}
		builtCaps[r.ModelSlug] = caps
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.rules = built
	t.caps = builtCaps
	t.revision = rs.Revision
}

// Revision 返回当前规则版本号。
//
// 返回说明：
//   - [string] 版本号；尚未应用过规则时为空串
func (t *Table) Revision() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.revision
}

// Lookup 查某个逻辑模型的候选部署链（不区分租户）。
//
// 参数说明：
//   - modelSlug: [string] 逻辑模型标识
//
// 返回说明：
//   - [[]Deployment] 候选链（按 priority 升序）；无匹配时返回空切片
//
// 说明：
//
//	返回的是副本，调用方可以安全地持有与排序，
//	不会与热更新竞争。
//
//	IMPORTANT: 这是「不区分租户」的原始视图，
//	包含所有租户的专属部署。
//	请求路径必须用 LookupTenant——否则会把别的租户的专属部署
//	暴露给当前调用方（越权）。
func (t *Table) Lookup(modelSlug string) []Deployment {
	t.mu.RLock()
	defer t.mu.RUnlock()

	deps, ok := t.rules[modelSlug]
	if !ok || len(deps) == 0 {
		return nil
	}
	out := make([]Deployment, len(deps))
	copy(out, deps)
	return out
}

// LookupTenant 查某个逻辑模型对指定租户可见的候选部署链。
//
// 参数说明：
//   - modelSlug: [string] 逻辑模型标识
//   - tenantID: [int64] 调用方所属租户 ID
//
// 返回说明：
//   - [[]Deployment] 该租户可见的候选链（按 priority 升序）；无匹配时返回空切片
//
// 说明：
//
//	可见性规则：
//	  - TenantID == 0（全局共享部署）：所有租户可见；
//	  - TenantID == tenantID（租户专属部署）：仅该租户可见；
//	  - 其它租户的专属部署：一律不可见。
//
//	IMPORTANT: 这是路由层的租户隔离闸门。
//	调用方只有在自己租户的候选里才可能选中部署，
//	跨租户的专属部署既不会被选中，也不会进入降级链。
//
//	tenantID <= 0 表示调用方身份未能识别（无租户上下文）。
//	此时只返回全局共享部署——
//	拿不准时给更严格的视图，比误放行安全。
func (t *Table) LookupTenant(modelSlug string, tenantID int64) []Deployment {
	t.mu.RLock()
	defer t.mu.RUnlock()

	deps, ok := t.rules[modelSlug]
	if !ok || len(deps) == 0 {
		return nil
	}
	out := make([]Deployment, 0, len(deps))
	for _, d := range deps {
		if d.TenantID == 0 || (tenantID > 0 && d.TenantID == tenantID) {
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Capabilities 查某个逻辑模型的能力参数。
//
// 参数说明：
//   - modelSlug: [string] 逻辑模型标识
//
// 返回说明：
//   - [map[string]any] 能力参数；未下发或为空时返回空 map（不返回 nil）
//
// 说明：
//
//	返回的是副本，调用方可安全持有。
func (t *Table) Capabilities(modelSlug string) map[string]any {
	t.mu.RLock()
	defer t.mu.RUnlock()

	caps, ok := t.caps[modelSlug]
	if !ok || len(caps) == 0 {
		return map[string]any{}
	}
	out := make(map[string]any, len(caps))
	for k, v := range caps {
		out[k] = v
	}
	return out
}

// Has 判断某模型是否有下发规则。
//
// 参数说明：
//   - modelSlug: [string] 逻辑模型标识
//
// 返回说明：
//   - [bool] 是否有可用候选
func (t *Table) Has(modelSlug string) bool {
	return len(t.Lookup(modelSlug)) > 0
}

// Select 在候选链里挑出本次请求应使用的部署。
//
// 参数说明：
//   - candidates: [[]Deployment] 候选链（按 priority 升序）
//
// 返回说明：
//   - [Deployment] 选中的部署；候选链为空时返回零值
//
// 说明（决策顺序）：
//
//	第一步：只在「最小 priority 组」内做加权随机。
//	这样「主备关系」得以保持——priority=10 的主备实例
//	不会和 priority=100 的另一组实例抢流量。
//	第二步：同组内按 weight 做加权随机（平滑轮询）。
//	第三步：候选链为空时返回零值，由调用方回落到静态路由。
//
// IMPORTANT: 加权随机用的是全局 rand，调用方需自行加锁或使用
// 带锁的 rand 源——本函数自身不做并发保护，
// 因为 Table.Lookup 已经保证了入参是快照。
func Select(candidates []Deployment) Deployment {
	if len(candidates) == 0 {
		return Deployment{}
	}

	// 找出最小 priority 组。
	minPriority := candidates[0].Priority
	for _, d := range candidates {
		if d.Priority < minPriority {
			minPriority = d.Priority
		}
	}

	// 收集该组内的候选与权重总和。
	group := make([]Deployment, 0, len(candidates))
	total := 0
	for _, d := range candidates {
		if d.Priority == minPriority {
			group = append(group, d)
			total += d.Weight
		}
	}

	// 单候选时直接返回，省去随机开销。
	if len(group) == 1 {
		return group[0]
	}

	// 加权随机：在 [0, total) 区间内落点，命中累计权重对应的候选。
	point := rand.Intn(total)
	acc := 0
	for _, d := range group {
		acc += d.Weight
		if point < acc {
			return d
		}
	}
	// 理论上不可达（累加和等于 total），兜底返回最后一个。
	return group[len(group)-1]
}

// FallbackOrder 产出降级尝试顺序。
//
// 参数说明：
//   - candidates: [[]Deployment] 候选链（按 priority 升序）
//   - selected: [Deployment] 本次已选中的部署
//
// 返回说明：
//   - [[]Deployment] 降级尝试顺序（selected 在最前）
//
// 说明：
//
//	降级顺序 = 选中的那个优先，其余按 priority 升序排列。
//	这样「主实例失败 → 备用实例」的行为与 priority 语义一致。
func FallbackOrder(candidates []Deployment, selected Deployment) []Deployment {
	if len(candidates) == 0 {
		return nil
	}

	order := make([]Deployment, 0, len(candidates))
	order = append(order, selected)
	for _, d := range candidates {
		if d.DeploymentName == selected.DeploymentName &&
			d.ProviderSlug == selected.ProviderSlug {
			continue
		}
		order = append(order, d)
	}
	return order
}
