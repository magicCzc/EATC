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
// IMPORTANT: 降级会产生多次真实上游调用，
// 因此额度幂等键必须按「尝试」区分（attempt_id），
// 否则第二次尝试命中幂等检查不扣额度，账上记 1 倍、上游花 N 倍。

import (
	"bytes"
	"context"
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

// ctxKeyRouteScope 是路由作用域在 context 中的键。
type ctxKeyRouteScope struct{}

// routeScope 承载本次请求的路由决策上下文。
//
// 说明：ReverseProxy 内部会克隆请求，
// 局部变量无法跨到 Director 里，因此通过 context 传递。
type routeScope struct {
	// upstream 是本次实际选中的上游名称。
	upstream string
	// upstreamModel 是发往该上游的真实模型名。
	//
	// 说明：调用方写的是逻辑模型名（如 "eatc-main"），
	// 上游只认自己的模型名（如 "gpt-4o"），转发前必须改写。
	upstreamModel string
	// deployment 是部署名，写入遥测用于成本归因。
	deployment string
	// provider 是供应商标识，写入遥测用于成本归因。
	provider string
}

// upstreamFor 产出转发目标。
//
// 参数说明：
//   - upstream: [string] 网关上游名称
//   - deployment: [string] 部署名
//   - provider: [string] 供应商标识
//   - upstreamModel: [string] 上游真实模型名
//
// 返回说明：
//   - [*routeScope] 路由作用域
func newRouteScope(upstream, deployment, provider, upstreamModel string) *routeScope {
	return &routeScope{
		upstream:      upstream,
		deployment:    deployment,
		provider:      provider,
		upstreamModel: upstreamModel,
	}
}

// resolveCandidates 解析本次请求的候选上游链。
//
// 参数说明：
//   - model: [string] 请求体里的逻辑模型名
//
// 返回说明：
//   - [[]config.UpstreamConfig] 候选上游链（按降级顺序）；
//     无可用候选时返回空切片
//
// 说明：
//
//	候选链的来源是控制面下发的路由规则（routing.Table）。
//	每个部署候选按 provider_slug 匹配网关本地的上游配置——
//	凭证与地址只存在网关侧，控制面只决定「去哪一家」。
//	匹配不上的候选被跳过（网关没配这家供应商的上游）。
func (h *Handler) resolveCandidates(model string) []config.UpstreamConfig {
	if h.routes == nil || model == "" {
		return nil
	}

	deployments := h.routes.Lookup(model)
	if len(deployments) == 0 {
		return nil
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
	return out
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

// withRouteScope 把路由作用域挂到请求 context 上。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - scope: [*routeScope] 路由作用域
//
// 返回说明：
//   - [*http.Request] 携带作用域的新请求
func withRouteScope(r *http.Request, scope *routeScope) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ctxKeyRouteScope{}, scope))
}

// routeScopeFrom 从请求 context 取出路由作用域。
//
// 参数说明：
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - [*routeScope] 路由作用域；不存在时返回 nil
func routeScopeFrom(r *http.Request) *routeScope {
	scope, _ := r.Context().Value(ctxKeyRouteScope{}).(*routeScope)
	return scope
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
	const maxRewriteBodyBytes = 10 << 20
	if r.ContentLength > maxRewriteBodyBytes {
		return false
	}

	raw, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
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
