package tplimit

// 本文件定义限流规则的下发形态与运行时合并逻辑。
//
// 与控制面 store/policyrules_dataplane.go 的 JSON 结构严格对齐，
// 字段名即下发协议。

import (
	"strings"
)

// PolicyLimit 是单条生效限制（控制面下发的 DataplanePolicyLimit 镜像）。
type PolicyLimit struct {
	// Subject 是主体维度，形如 "application:7" / "tenant:1"。
	Subject string `json:"subject"`
	// ModelSlug 是作用模型，空表示全部模型。
	ModelSlug string `json:"model_slug"`
	// EndpointClass 是作用端点类别，空表示全部类别。
	//
	// 说明：
	//
	//	与 ModelSlug 同为「空 = 通配」语义。
	//	作用：让「图像生成的额度」与「对话的额度」分开计算——
	//	否则一次批量出图就能把对话业务的速率额度吃光。
	EndpointClass string `json:"endpoint_class"`
	// RPMLimit 是每分钟请求次数上限，0 表示不限。
	RPMLimit int `json:"rpm_limit"`
	// TPMLimit 是每分钟 Token 上限，0 表示不限。
	TPMLimit int `json:"tpm_limit"`
	// MaxTokens 是单次请求最大输出 Token，0 表示不限。
	MaxTokens int `json:"max_tokens"`
	// Deny 为 true 时直接拒绝对应模型请求。
	Deny bool `json:"deny"`
	// Shadow 是影子模式标记（P6-3）：true = 只记录不拦截。
	Shadow bool `json:"shadow"`
}

// PolicyRule 是单条凭证级策略规则（控制面下发的 DataplanePolicyRule 镜像）。
type PolicyRule struct {
	// Consumer 是 "auth:" + key_hash，与额度规则同源。
	Consumer string `json:"consumer"`
	// Namespace 是租户命名空间（Redis hash tag）。
	Namespace string `json:"namespace"`
	// Limits 是组织链上的生效限制，根→叶排列。
	Limits []PolicyLimit `json:"limits,omitempty"`
}

// PolicyRuleset 是规则集（控制面下发的 DataplanePolicyRuleset 镜像）。
type PolicyRuleset struct {
	// GeneratedAt 是规则集生成时刻。
	GeneratedAt string `json:"generated_at"`
	// Revision 是规则版本标识，供日志对账。
	Revision string `json:"revision"`
	// Rules 是凭证级规则列表。
	Rules []PolicyRule `json:"rules"`
}

// ruleset 是运行时快照：consumer → 规则。
type ruleset struct {
	revision string
	byRule   map[string]*PolicyRule
}

// dimension 是限流键的一个维度段（主体|模型|类别）。
//
// 限流键布局：
//
//	有类别：<prefix>:{ns}:tplimit:<subject>:<model_slug>:<class>:<dim>
//	无类别：<prefix>:{ns}:tplimit:<subject>:<model_slug>:<dim>
//
// dim 为 tpm / rpm，两者窗口一致（60 秒）但计数对象不同。
//
// WHY 类别段是可选的（而不是恒定三段）：
//
//	这是向后兼容的关键设计。
//	Redis key 是全字符串匹配，键名不同就是完全不同的桶。
//
//	若把格式硬改成三段：
//	  - 存量 key 立刻失效，需要停机清理
//	    （且限流脚本没有 TTL，旧 key 会永久残留占用内存）；
//	  - 滚动升级期间新旧网关副本各写各的 key，
//	    同一个主体的限流实际上被算了两遍，
//	    阈值翻倍——限流反而形同虚设。
//
//	让「无类别规则」沿用旧格式、「有类别规则」用新格式，
//	存量规则零改动、存量 key 继续有效，
//	新能力按需启用，两种形态可以共存。
type dimension struct {
	// subjectKey 是主体维度，如 "application:7"。
	subjectKey string
	// model 是模型维度，空表示通配全部模型。
	model string
	// class 是端点类别维度，空表示通配全部类别。
	//
	// 说明：
	//
	//	空值时 key() 不产出类别段，
	//	与本能力上线前的键格式完全一致。
	class string
}

// key 拼出该维度的 Redis 键尾段。
//
// 说明：主体、模型、类别都可能含特殊字符，统一走转义，
// 与额度层的键段转义约定保持一致（冒号/竖线/花括号）。
func (d dimension) key() string {
	base := escapeSegment(d.subjectKey) + ":" + escapeSegment(d.model)
	// 类别段可选：空类别不产出这一段，保持旧键格式。
	if d.class == "" {
		return base
	}
	return base + ":" + escapeSegment(d.class)
}

// escapeSegment 转义键段中的保留字符。
//
// Redis 集群 hash tag 用 {} 分隔，键段中出现花括号会改变 slot 归属；
// 竖线是维度分隔的保留字符（链桶 ID 用它拼主体|模型|类别）。
func escapeSegment(s string) string {
	r := strings.NewReplacer(
		":", "_3A",
		"|", "_7C",
		"{", "_7B",
		"}", "_7D",
	)
	return r.Replace(s)
}

// dimensionOf 构造限流键维度段。
//
// 参数说明：
//   - subject: [string] 主体维度，如 "application:7"
//   - model: [string] 模型名，空表示通配
//   - class: [string] 端点类别，空表示通配
//
// 返回说明：
//   - [dimension] 维度对象
func dimensionOf(subject, model, class string) dimension {
	return dimension{subjectKey: subject, model: model, class: class}
}
