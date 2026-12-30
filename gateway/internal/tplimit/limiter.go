package tplimit

// 本文件实现限流器主体：规则快照热更新 + Redis 滑动窗口准入与结算。
//
// 并发模型：
//   - 快照用 atomic.Pointer 整体替换，读路径无锁；
//   - Redis 是唯一记账介质，多网关实例天然共享同一窗口
//     （额度层同理，这也是不用进程内计数器的决定性理由）。

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/redisx"
)

// snapshot 是运行时规则快照。
type snapshot struct {
	// ruleset 是最近一次成功下发的规则集。
	rs *ruleset
	// updatedAt 是快照更新时刻（观测用）。
	updatedAt time.Time
}

// Limiter 是 TPM/RPM 滑动窗口限流器。
type Limiter struct {
	// client 是 Redis 客户端（脚本执行介质）。
	client *redisx.Client
	// prefix 是键前缀，与额度层 key_prefix 分开，
	// 避免运维清额度桶时误清限流窗口。
	prefix string
	// window 是滑动窗口长度。
	window time.Duration
	// snap 是当前生效的规则快照。
	snap atomic.Pointer[snapshot]
	// log 是结构化日志器。
	log *slog.Logger
	// failOpen 决定 Redis 不可用时的取舍：
	// true 放行（可用性优先），false 拒绝（限流约束优先）。
	failOpen bool
}

// Options 是限流器构造选项。
type Options struct {
	// Client 是 Redis 客户端，必填。
	Client *redisx.Client
	// KeyPrefix 是键前缀，默认 "eatc:tl"。
	KeyPrefix string
	// WindowSec 是滑动窗口长度（秒），<= 0 取 60（即每分钟）。
	WindowSec int
	// FailOpen 决定 Redis 不可用时是否放行。
	FailOpen bool
	// Log 是日志器。
	Log *slog.Logger
}

// New 创建限流器。
//
// 参数说明：
//   - opts: [Options] 构造选项
//
// 返回说明：
//   - [*Limiter] 限流器实例
func New(opts Options) *Limiter {
	if opts.KeyPrefix == "" {
		opts.KeyPrefix = "eatc:tl"
	}
	if opts.WindowSec <= 0 {
		opts.WindowSec = 60
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	l := &Limiter{
		client:   opts.Client,
		prefix:   opts.KeyPrefix,
		window:   time.Duration(opts.WindowSec) * time.Second,
		log:      opts.Log,
		failOpen: opts.FailOpen,
	}
	l.snap.Store(&snapshot{rs: &ruleset{byRule: map[string]*PolicyRule{}}, updatedAt: time.Now()})
	return l
}

// ApplyRules 整体替换规则快照。
//
// 参数说明：
//   - rs: [*PolicyRuleset] 下发的规则集，nil 视为空规则集
//
// 返回说明：
//   - 无
//
// 说明：
//
//	与额度注册表 ApplyRules 同语义：下发是权威全量，
//	不存在「部分更新」。consumer 无规则 = 该 consumer 不限流。
func (l *Limiter) ApplyRules(rs *PolicyRuleset) {
	next := &ruleset{
		revision: "",
		byRule:   make(map[string]*PolicyRule, 16),
	}
	if rs != nil {
		next.revision = rs.Revision
		for i := range rs.Rules {
			r := &rs.Rules[i]
			if r.Consumer == "" {
				continue
			}
			next.byRule[r.Consumer] = r
		}
	}
	l.snap.Store(&snapshot{rs: next, updatedAt: time.Now()})
	l.log.Info("TPM 限流规则已更新",
		"revision", next.revision, "consumers", len(next.byRule))
}

// CheckResult 是准入检查结果。
type CheckResult struct {
	// Allowed 为 true 表示放行。
	Allowed bool
	// RetryAfterMS 是建议等待毫秒数（拒绝时有效）。
	RetryAfterMS int
	// Reason 是拒绝原因码：deny_policy / tpm_exceeded / rpm_exceeded /
	// max_tokens_exceeded / tplimit_unavailable / shadow_deny_policy /
	// shadow_tpm_exceeded / shadow_rpm_exceeded / shadow_max_tokens_exceeded。
	Reason string
	// TPMLimit / RPMLimit 记录命中的上限（日志与响应头用）。
	TPMLimit int
	RPMLimit int
	// MaxTokensLimit 记录命中的单请求输出 Token 上限（日志用）。
	MaxTokensLimit int
	// DenyModel 是触发 deny 的规则模型（响应信息与日志用）。
	DenyModel string
	// ShadowHit 表示本次命中的是影子规则（P6-3）。
	//
	// 说明：
	//
	//	true 时 Allowed 恒为 true（影子只记录不拦截），
	//	Reason 携带 shadow_ 前缀的原因码，调用方据此记日志与指标。
	//	窗口计数照常累加——影子也要能回答「若强制会拦多少」。
	ShadowHit bool
}

// keyPrefix 拼出限流键的命名空间段：<prefix>:{<ns>}:tplimit:
//
// 说明：namespace 作 hash tag 与额度层一致，
// 同租户的所有限流键落同一 slot，多键脚本可用。
func (l *Limiter) keyPrefix(ns string) string {
	return l.prefix + ":{" + ns + "}:tplimit:"
}

// checkDimension 对单个维度执行 Redis 窗口检查。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - ns: [string] 租户命名空间
//   - dim: [dimension] 限流维度（主体|模型）
//   - dimTag: [string] 维度标签（tpm/rpm），拼键用
//   - limit: [int] 该维度上限
//   - requestID: [string] 唯一请求 ID
//   - delta: [int64] 预估增量（TPM 用预估 Token；RPM 恒 1）
//
// 返回说明：
//   - [CheckResult] 检查结果
//   - [error] Redis 执行错误
func (l *Limiter) checkDimension(
	ctx context.Context,
	ns string,
	dim dimension,
	dimTag string,
	limit int,
	requestID string,
	delta int64,
) (CheckResult, error) {
	if limit <= 0 {
		// 该维度不限：不触达 Redis，直接放行。
		return CheckResult{Allowed: true}, nil
	}
	base := l.keyPrefix(ns) + dim.key() + ":" + dimTag
	keys := []string{base + ":z", base + ":h"}
	now := time.Now().UnixMilli()
	args := []interface{}{
		now,
		l.window.Milliseconds(),
		limit,
		requestID,
		delta,
		"check",
	}
	res, err := windowScript.Run(ctx, l.client, keys, args...)
	if err != nil {
		return CheckResult{}, err
	}
	return parseCheckReply(res)
}

// parseCheckReply 解析 check 模式的脚本返回值。
//
// 参数说明：
//   - res: [interface{}] 脚本返回（int64 或 []interface{}）
//
// 返回说明：
//   - [CheckResult] 解析结果
//   - [error] 返回形态异常时的错误
func parseCheckReply(res interface{}) (CheckResult, error) {
	switch v := res.(type) {
	case int64:
		if v == ScriptOK {
			return CheckResult{Allowed: true}, nil
		}
		// 单值 1：脚本只在参数异常时 error_reply，不会裸返 1，
		// 出现即服务端行为不符预期，显式报错。
		return CheckResult{}, fmt.Errorf("tplimit: 异常单值返回 %d", v)
	case []interface{}:
		if len(v) == 2 {
			if code, ok := v[0].(int64); ok && code == ScriptRejected {
				hint := 1000
				if h, ok := v[1].(int64); ok && h > 0 {
					hint = int(h)
				}
				return CheckResult{Allowed: false, RetryAfterMS: hint}, nil
			}
		}
		return CheckResult{}, fmt.Errorf("tplimit: 异常数组返回 %v", v)
	default:
		return CheckResult{}, fmt.Errorf("tplimit: 未知返回类型 %T", res)
	}
}

// MaxTokensLimit 返回本次请求生效的单请求输出 Token 上限。
//
// 参数说明：
//   - consumer: [string] 消费方标识（"auth:" + key_hash）
//   - model: [string] 本次请求的模型名（空视为通配）
//
// 返回说明：
//   - [int] 上限值；0 表示不限
//   - [bool] 是否处于影子模式（影子模式只报告不拦截）
//
// 说明：
//
//		组织链上多个主体可能各自声明上限，生效值取最小非零：
//		链上任一层级收紧，整条链就收紧——与 TPM/RPM 的取小语义一致。
//
//		IMPORTANT: 这个字段此前定义了却从不读取，
//		控制面上配的「单请求最大输出 Token」完全不起作用。
//		现在由调用方据此裁剪请求，避免输出预算失控。
//
//		参数说明：
//	  - consumer: [string] 消费方标识
//	  - model: [string] 本次请求的模型名
//	  - class: [string] 本次请求的端点类别
//
//		类别匹配与 Check/Settle 保持一致：
//		「图像端点的单请求输出上限」通常远高于「对话端点」，
//		两者混在一起取小会让对话业务永远被图像的上限卡住。
func (l *Limiter) MaxTokensLimit(
	consumer, model, class string,
) (int, bool) {
	s := l.snap.Load()
	if s == nil || s.rs == nil {
		return 0, false
	}
	rule, ok := s.rs.byRule[consumer]
	if !ok || len(rule.Limits) == 0 {
		return 0, false
	}

	limit := 0
	shadow := false
	for i := range rule.Limits {
		lim := &rule.Limits[i]
		// deny 规则不携带输出上限；模型/类别不匹配的规则不适用。
		if lim.Deny || (lim.ModelSlug != "" && lim.ModelSlug != model) {
			continue
		}
		if lim.EndpointClass != "" && lim.EndpointClass != class {
			continue
		}
		if lim.MaxTokens <= 0 {
			continue
		}
		// 取最小非零值。
		if limit == 0 || lim.MaxTokens < limit {
			limit = lim.MaxTokens
			shadow = lim.Shadow
		}
	}
	return limit, shadow
}

// Check 请求到达时的准入检查。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - consumer: [string] 消费方标识（"auth:" + key_hash）
//   - model: [string] 本次请求的模型名（空视为通配）
//   - requestID: [string] 唯一请求 ID
//   - estTokens: [int64] 本次请求预估 Token（输入估算 + max_tokens 兜底）
//
// 返回说明：
//   - [CheckResult] 检查结果
//
// 决策顺序：
//  1. consumer 无规则 → 放行（不在管控范围）；
//  2. 组织链上逐条限制：deny 命中 → 拒绝；
//  3. 每条限制按其 Subject 维度检查 TPM/RPM 窗口；
//  4. Redis 不可用 → 按 failOpen 决定放行或拒绝。
//
// 说明：
//
//	「预估 Token」只用于本次准入判断（在请求发出前无从得知真实值），
//	响应后 settle 用真实 usage 覆盖累计——窗口里存的是真实用量，
//	预估只影响准入的松紧，不进入统计口径。
func (l *Limiter) Check(
	ctx context.Context,
	consumer, model, class, requestID string,
	estTokens int64,
) CheckResult {
	s := l.snap.Load()
	if s == nil || s.rs == nil {
		return CheckResult{Allowed: true}
	}
	rule, ok := s.rs.byRule[consumer]
	if !ok || len(rule.Limits) == 0 {
		// 该 consumer 无任何限制：放行。
		return CheckResult{Allowed: true}
	}

	ns := rule.Namespace
	// 第一遍扫描：deny 终态优先。
	//
	// IMPORTANT: deny 必须在所有窗口检查之前判定。
	// 规则集是「组织链上各主体限制」的列表（如租户通配 allow + 应用精确 deny），
	// 若按列表顺序边扫边查窗口，通配 allow 的 RPM 窗口满时
	// 请求会先拿到 429，永远走不到后面的 deny 规则——
	// 语义就从「禁止用某模型」退化成「窗口满了才想起来禁」。
	//
	// 影子 deny（P6-3）：只报告不拒绝，继续走窗口检查。
	for i := range rule.Limits {
		lim := &rule.Limits[i]
		if !lim.Deny {
			continue
		}
		if lim.ModelSlug != "" && lim.ModelSlug != model {
			continue
		}
		// 类别匹配：空类别通配全部类别。
		//
		// WHY 需要类别匹配：
		//   deny 的价值往往在于「禁止调用某类昂贵端点」，
		//   比如「这个凭证不许调图像生成」。
		//   若只按模型禁，跨厂商的图像模型（如多个 provider 的
		//   绘图模型）就禁不住——
		//   只能靠把每个模型名都列一遍，
		//   新模型上线就漏。
		if lim.EndpointClass != "" && lim.EndpointClass != class {
			continue
		}
		if lim.Shadow {
			return CheckResult{
				Allowed:   true,
				Reason:    "shadow_deny_policy",
				DenyModel: lim.ModelSlug,
				ShadowHit: true,
			}
		}
		return CheckResult{
			Allowed:   false,
			Reason:    "deny_policy",
			DenyModel: lim.ModelSlug,
		}
	}

	// 第二遍扫描：逐条限制做 TPM/RPM 窗口检查。
	//
	// 影子规则（P6-3）照常查窗口、照常计数（若超限窗口照样累加——
	// 才能回答「若强制会拦多少」），但超限不拒绝，转为影子命中返回。
	for i := range rule.Limits {
		lim := &rule.Limits[i]
		// deny 已在第一遍处理；模型/类别不匹配的限制不适用。
		if lim.Deny || (lim.ModelSlug != "" && lim.ModelSlug != model) {
			continue
		}
		// 类别匹配：空类别通配全部类别。
		if lim.EndpointClass != "" && lim.EndpointClass != class {
			continue
		}

		// IMPORTANT: 维度里的类别段用的是**规则自己的类别**，
		//   不是本次请求的类别。
		//
		// WHY:
		//   规则命中时二者必然相等（上面刚校验过 lim.EndpointClass == class），
		//   所以取谁都一样。
		//   但通配规则（lim.EndpointClass == ""）必须产出**空类别段**——
		//   这样它的 key 与本能力上线前完全一致，
		//   存量规则与存量 Redis key 继续有效。
		//   若这里改成取请求类别，通配规则就会按 chat/image/... 分散成
		//   多个桶，每个桶各自独立计数——
		//   阈值实际上被放大成 N 倍，限流失效。
		dim := dimensionOf(lim.Subject,
			modelFor(lim.ModelSlug, model), lim.EndpointClass)

		// TPM 检查：预估增量 = 输入估算 + 声明输出上限。
		if lim.TPMLimit > 0 {
			r, err := l.checkDimension(ctx, ns, dim, "tpm", lim.TPMLimit, requestID, estTokens)
			if err != nil {
				return l.onRedisError(err)
			}
			if !r.Allowed {
				if lim.Shadow {
					r.Allowed = true
					r.Reason = "shadow_tpm_exceeded"
					r.TPMLimit = lim.TPMLimit
					r.ShadowHit = true
					return r
				}
				r.Reason = "tpm_exceeded"
				r.TPMLimit = lim.TPMLimit
				return r
			}
		}

		// RPM 检查：每请求恒计 1 次。
		if lim.RPMLimit > 0 {
			r, err := l.checkDimension(ctx, ns, dim, "rpm", lim.RPMLimit, requestID, 1)
			if err != nil {
				return l.onRedisError(err)
			}
			if !r.Allowed {
				if lim.Shadow {
					r.Allowed = true
					r.Reason = "shadow_rpm_exceeded"
					r.RPMLimit = lim.RPMLimit
					r.ShadowHit = true
					return r
				}
				r.Reason = "rpm_exceeded"
				r.RPMLimit = lim.RPMLimit
				return r
			}
		}
	}
	return CheckResult{Allowed: true}
}

// modelFor 计算限流键里的模型段。
//
// 参数说明：
//   - ruleModel: [string] 规则声明的模型（空=通配）
//   - reqModel: [string] 本次请求模型
//
// 返回说明：
//   - [string] 键段：规则通配时用通配符（所有请求共享同一通配窗口），
//     精确规则时用请求模型名。
func modelFor(ruleModel, reqModel string) string {
	if ruleModel == "" {
		return "*"
	}
	return reqModel
}

// onRedisError 决定 Redis 故障时的取舍。
//
// 参数说明：
//   - err: [error] Redis 错误
//
// 返回说明：
//   - [CheckResult] 按 failOpen 决定的结果
func (l *Limiter) onRedisError(err error) CheckResult {
	l.log.Warn("TPM 限流 Redis 故障", "error", err, "fail_open", l.failOpen)
	if l.failOpen {
		return CheckResult{Allowed: true}
	}
	return CheckResult{
		Allowed: false,
		Reason:  "tplimit_unavailable",
	}
}

// Settle 响应返回后用真实 usage 结算入窗。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - consumer: [string] 消费方标识
//   - model: [string] 本次请求的模型名
//   - class: [string] 本次请求的端点类别
//   - requestID: [string] 唯一请求 ID（与 Check 一致，幂等键）
//   - tokens: [int64] 真实 Token 用量（输入+输出，缓存已计价另议）；
//     为 0 时仍会记 1 个请求数到 RPM 窗口
//
// 返回说明：
//   - [error] Redis 执行错误（调用方记日志即可，不影响主流程）
//
// 说明：
//
//	IMPORTANT: 只结算「放行且已响应」的请求。
//	拒绝的请求不进窗口（它们没消耗任何上游能力）。
//	requestID 幂等：重复结算同一请求不会重复累计。
//
//	IMPORTANT: 类别匹配与维度必须与 Check 完全一致。
//	  - 匹配条件不一致 → 准入查的桶与结算写的桶不是同一个，
//	    计数会漏记，限流形同虚设；
//	  - 维度里的类别段必须用规则自己的类别（与 Check 同），
//	    否则结算会写进另一个桶。
func (l *Limiter) Settle(
	ctx context.Context,
	consumer, model, class, requestID string,
	tokens int64,
) error {
	s := l.snap.Load()
	if s == nil || s.rs == nil {
		return nil
	}
	rule, ok := s.rs.byRule[consumer]
	if !ok || len(rule.Limits) == 0 {
		return nil
	}
	ns := rule.Namespace
	for i := range rule.Limits {
		lim := &rule.Limits[i]
		if lim.ModelSlug != "" && lim.ModelSlug != model {
			continue
		}
		if lim.Deny {
			continue
		}
		// 类别匹配：与 Check 保持同一套条件。
		if lim.EndpointClass != "" && lim.EndpointClass != class {
			continue
		}
		dim := dimensionOf(lim.Subject,
			modelFor(lim.ModelSlug, model), lim.EndpointClass)
		if lim.TPMLimit > 0 {
			if err := l.execSettle(ctx, ns, dim, "tpm", lim.TPMLimit, requestID, tokens); err != nil {
				return err
			}
		}
		if lim.RPMLimit > 0 {
			if err := l.execSettle(ctx, ns, dim, "rpm", lim.RPMLimit, requestID, 1); err != nil {
				return err
			}
		}
	}
	return nil
}

// execSettle 执行 settle 模式的脚本调用。
//
// 返回说明：
//   - [error] 脚本执行失败时的错误
func (l *Limiter) execSettle(
	ctx context.Context,
	ns string,
	dim dimension,
	dimTag string,
	limit int,
	requestID string,
	delta int64,
) error {
	if limit <= 0 {
		return nil
	}
	base := l.keyPrefix(ns) + dim.key() + ":" + dimTag
	keys := []string{base + ":z", base + ":h"}
	now := time.Now().UnixMilli()
	args := []interface{}{
		now,
		l.window.Milliseconds(),
		limit,
		requestID,
		delta,
		"settle",
	}
	res, err := windowScript.Run(ctx, l.client, keys, args...)
	if err != nil {
		return err
	}
	if v, ok := res.(int64); ok && v == ScriptOK {
		return nil
	}
	return fmt.Errorf("tplimit: settle 异常返回 %v", res)
}
