package proxy

// 本文件实现「逻辑模型 → 具体上游」的路由决策层。
//
// 存在理由（对应 PRD 缺口 #3 多部署路由与 Fallback）：
//
//	控制面有 models → model_deployments → providers 三层结构，
//	priority（优先级）与 weight（同级权重）字段也早就有了，
//	但此前网关只做「路径前缀 → 单一上游」的静态路由，
//	控制面改完部署，行为纹丝不动——这是「宣称与交付不符」。
//	本文件把控制面下发的候选链翻译成实际转发决策。
//
// 决策流程：
//
//	1. 按请求体里的逻辑模型名查候选部署链；
//	2. 在最小 priority 组内按 weight 加权随机选一个；
//	3. 转发失败（连接错误 / 5xx）时按候选链顺序降级到下一个；
//	4. 全部候选失败才向调用方返回错误。
//
// IMPORTANT: 降级会产生多次真实上游调用，但额度预占在降级循环之外只做一次，
// 因此账上记 1 倍预占、1 倍结算，不会因重试而超卖。
// 详见 attempt.go 文件头的约束说明。

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/magicCzc/EATC/gateway/internal/config"
	"github.com/magicCzc/EATC/gateway/internal/routing"
)

// newBytesReader 把字节切片包装成只读流。
//
// 参数说明：
//   - b: [[]byte] 字节切片
//
// 返回说明：
//   - [*bytes.Reader] 只读流
func newBytesReader(b []byte) *bytes.Reader {
	return bytes.NewReader(b)
}

// itoa 把整数转成十进制字符串。
//
// 参数说明：
//   - v: [int64] 整数值
//
// 返回说明：
//   - [string] 十进制字符串
func itoa(v int64) string {
	return strconv.FormatInt(v, 10)
}

// resolveCandidates 解析本次请求的候选上游链.
//
// 参数说明：
//   - model: [string] 请求体里的逻辑模型名
//   - tenantID: [int64] 调用方所属租户 ID
//
// 返回说明：
//   - [[]config.UpstreamConfig] 候选上游链（按降级顺序）；
//     无可用候选时返回空切片
//   - [bool] 是否因租户隔离而查不到候选
//
// 说明：
//
//	候选链的来源是控制面下发的路由规则（routing.Table）。
//	每个部署候选按 provider_slug 匹配网关本地的上游配置——
//	凭证与地址只存在网关侧，控制面只决定「去哪一家」。
//	匹配不上的候选被跳过（网关没配这家供应商的上游）。
//
//	IMPORTANT: 候选先按租户过滤（LookupTenant），
//	再进入加权选择与降级编排。
//	其它租户的专属部署不会出现在候选链里，
//	既不会被选中，也不会进入降级链——这是路由层��租户隔离闸门。
//
//	第二个返回值用于区分两种「没有候选」：
//	  - 模型存在但对当前租户不可见 → 租户隔离，应拒绝（403）；
//	  - 模型压根没有路由规则     → 走静态路由回退。
//
//	这两种情况处置不同，不能混为一谈——
//	否则 A 租户访问 B 租户专属模型时会被静默回退到静态上游，
//	等于绕过了租户隔离。
func (h *Handler) resolveCandidates(
	model string,
	tenantID int64,
) ([]config.UpstreamConfig, bool) {
	if h.routes == nil || model == "" {
		return nil, false
	}

	// 先做租户维度的可见性过滤。
	deployments := h.routes.LookupTenant(model, tenantID)
	if len(deployments) == 0 {
		// 区分「模型不存在」与「模型对本报租户不可见」。
		tenantBlocked := len(h.routes.Lookup(model)) > 0
		return nil, tenantBlocked
	}

	// 先在最小 priority 组内加权选择，把选中的排到最前，
	// 其余按 priority 升序排列作为降级顺序。
	selected := routing.Select(deployments)
	ordered := routing.FallbackOrder(deployments, selected)

	out := make([]config.UpstreamConfig, 0, len(ordered))
	for _, d := range ordered {
		up := h.findUpstreamByProvider(d.ProviderSlug)
		if up == nil {
			// 网关没有配置这家供应商的上游，跳过该候选。
			h.log.Warn("路由候选缺少对应上游配置，已跳过",
				"model", model, "provider", d.ProviderSlug,
				"deployment", d.DeploymentName)
			continue
		}
		out = append(out, *up)
	}
	return out, false
}

// modelCapabilities 取逻辑模型的能力参数。
//
// 参数说明：
//   - model: [string] 逻辑模型名
//
// 返回说明：
//   - [map[string]any] 能力参数；未下发路由规则或能力未知时返回空 map
//
// 说明：
//
//	能力参数随路由规则一起下发（来自控制面 models.capabilities）。
//	路由表未注入时返回空 map——
//	调用方据此走「只裁剪不注入」的保守分支。
func (h *Handler) modelCapabilities(model string) map[string]any {
	if h.routes == nil || model == "" {
		return map[string]any{}
	}
	return h.routes.Capabilities(model)
}

// findUpstreamByProvider 按供应商标识查找网关本地的上游配置。
//
// 参数说明：
//   - providerSlug: [string] 供应商标识
//
// 返回说明：
//   - [*config.UpstreamConfig] 上游配置；未配置时返回 nil
func (h *Handler) findUpstreamByProvider(providerSlug string) *config.UpstreamConfig {
	if providerSlug == "" {
		return nil
	}
	for i := range h.cfg.Upstreams {
		if h.cfg.Upstreams[i].ProviderSlug == providerSlug {
			return &h.cfg.Upstreams[i]
		}
	}
	return nil
}

// deploymentMeta 取候选部署的元信息（部署名 / 供应商 / 上游模型名）。
//
// 参数说明：
//   - model: [string] 逻辑模型名
//   - upstreamName: [string] 网关上游名称
//
// 返回说明：
//   - [string] 部署名
//   - [string] 供应商标识
//   - [string] 上游真实模型名
//
// 说明：
//
//	按上游名反查候选链里的部署元信息。
//	查不到时返回的部署名等于上游名——
//	保证遥测的 deployment 字段永远有值，不会出现空归因。
func (h *Handler) deploymentMeta(model, upstreamName string) (string, string, string) {
	if h.routes == nil {
		return upstreamName, "", ""
	}
	for _, d := range h.routes.Lookup(model) {
		if up := h.findUpstreamByProvider(d.ProviderSlug); up != nil &&
			up.Name == upstreamName {
			return d.DeploymentName, d.ProviderSlug, d.UpstreamModel
		}
	}
	return upstreamName, "", ""
}

// stripRoutePrefix 从请求路径里剥离路由前缀。
//
// 参数说明：
//   - path: [string] 原始请求路径，如 "/v1/chat/completions"
//   - prefix: [string] 待剥离的前缀，如 "/v1/"
//
// 返回说明：
//   - [string] 剥离后的路径；前缀不匹配时原样返回
//
// 说明：
//
//	剥离后保证以 "/" 开头：
//	前缀 "/v1/" 剥掉后得到 "chat/completions"，
//	直接用会让上游收到没有起始斜杠的非法路径。
//
//	前缀与路径完全相同时（如前缀 "/v1/"、路径 "/v1/"），
//	结果是 "/" 而不是空串——空路径不是合法的 HTTP 请求目标。
//
// 使用示例：
//
//	stripRoutePrefix("/v1/chat/completions", "/v1/")  // => "/chat/completions"
//	stripRoutePrefix("/v1/", "/v1/")                  // => "/"
//	stripRoutePrefix("/api/health", "/v1/")            // => "/api/health"
func stripRoutePrefix(path, prefix string) string {
	if prefix == "" || !strings.HasPrefix(path, prefix) {
		return path
	}
	trimmed := strings.TrimPrefix(path, prefix)
	if trimmed == "" {
		return "/"
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "/" + trimmed
	}
	return trimmed
}

// rewriteModelInBody 改写请求体里的 model 字段。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - upstreamModel: [string] 上游真实模型名
//
// 返回说明：
//   - [bool] 是否发生了改写
//
// 说明：
//
//	调用方请求体里写的是逻辑模型名（控制面的 models.slug），
//	上游只认自己的模型名（model_deployments.upstream_model），
//	不改写就会拿到「模型不存在」的错误。
//
//	只处理 JSON 请求体；解析失败或字段缺失时保持原样，
//	让上游自己报错（比在网关层猜错更安全）。
//	非流式请求才改写：流式请求体在转发时需要保持字节流原样，
//	改写会破坏增量读取。
func rewriteModelInBody(r *http.Request, upstreamModel string) bool {
	if upstreamModel == "" || r.Body == nil {
		return false
	}

	contentType := r.Header.Get("Content-Type")
	if !strings.Contains(strings.ToLower(contentType), "application/json") {
		return false
	}

	// 请求体过大时不做改写，避免为改一个字段把大请求体读进内存。
	//
	// IMPORTANT: 上限按「实际读到的字节数」判定，不能只看 Content-Length。
	//	chunked 编码的请求 ContentLength 为 -1，
	//	只看声明长度等于完全不限体积。
	const maxRewriteBodyBytes = 10 << 20
	raw, ok := readBodyUpTo(r, maxRewriteBodyBytes)
	if !ok {
		// 超限：保持原样（readBodyUpTo 已还原请求体），不做改写。
		return false
	}

	// 先还原原始请求体：无论改写是否成功，后续转发都要能读到完整内容。
	r.Body = io.NopCloser(newBytesReader(raw))
	r.ContentLength = int64(len(raw))

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return false
	}

	current, ok := payload["model"].(string)
	if !ok || current == upstreamModel {
		// 字段缺失或已经是目标模型名，无需改写。
		return false
	}
	payload["model"] = upstreamModel

	rewritten, err := json.Marshal(payload)
	if err != nil {
		return false
	}

	r.Body = io.NopCloser(newBytesReader(rewritten))
	r.ContentLength = int64(len(rewritten))
	r.Header.Set("Content-Length", itoa(int64(len(rewritten))))
	return true
}
