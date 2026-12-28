// Package proxy 的提示词注入检测接入层（P4-4）。
//
// 职责边界：
//
//	本文件只做「检测 → 记录 → （可选）阻断」三件事，
//	不修改请求内容、不改写用户输入。
//
// 为什么放在 proxy 层而不是上游：
//
//	网关是所有 LLM 调用的必经之路，是唯一能同时看到
//	「完整请求体」与「调用方身份」的位置。在上游做检测，
//	等于让每个上游各自实现一遍，规则会不一致、还会漏。
//
// 生活化比喻：检测器像机场安检——
//
//	发现违禁品先登记（记录），要不要扣人（阻断）由机场规则决定，
//	安检本身不会没收你的行李（不改内容）。
package proxy

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/magicCzc/EATC/gateway/internal/config"
	"github.com/magicCzc/EATC/gateway/internal/guardrails"
)

// HeaderInjectionRisk 是注入风险回写头。
//
// 说明：
//
//	业务方据此知道「你的请求被判定为高风险」，
//	便于上游应用做自己的降级或人工确认流程。
const HeaderInjectionRisk = "X-Eatc-Injection-Risk"

// 默认扫描上限。
const defaultInjectionScanBytes = 64 * 1024

// chatMessage 是 OpenAI 兼容 chat/completions 请求里的单条消息。
//
// 说明：
//
//	只取 content 字段做检测——其他字段（role、name 等）
//	是协议结构，不是攻击载荷。
type chatMessage struct {
	// Role 是消息角色：system / user / assistant / tool。
	Role string `json:"role"`
	// Content 是消息内容。
	Content string `json:"content"`
}

// chatCompletionsRequest 是 chat/completions 请求的最小解析结构。
type chatCompletionsRequest struct {
	// Messages 是消息列表。
	Messages []chatMessage `json:"messages"`
}

// injectionDecision 是检测结论与处置决策。
type injectionDecision struct {
	// Blocked 表示是否应阻断本次请求。
	Blocked bool

	// RiskScore 是聚合风险分。
	RiskScore float64

	// Categories 是命中的注入类别（去重后）。
	Categories []string

	// Rules 是命中的规则名（去重后）。
	Rules []string

	// Snippet 是首个命中片段的上下文。
	Snippet string
}

// detectInjectionScan 检测请求体中的提示词注入痕迹。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - guard: [config.InjectionGuardConfig] 检测配置
//
// 返回说明：
//   - [injectionDecision] 检测结论与处置决策
//
// 说明：
//
//	检测只覆盖 chat/completions 的 messages[].content。
//	原因：
//	  - 这是 LLM 交互的主要注入面，命中率最高；
//	  - 解析完整请求体需要理解各家厂商的私有字段，
//	    成本高且易碎；
//	  - 对无法解析的请求体，退化为「扫描原始文本」，
//	    用正则规则兜底，不放过明显攻击。
//
//	IMPORTANT: 检测器不改写任何内容，也不阻断（除非配置了阈值）。
func (h *Handler) detectInjectionScan(
	r *http.Request,
	guard config.InjectionGuardConfig,
) injectionDecision {
	decision := injectionDecision{}

	// 读取请求体。safeRequestBody 会读完还原，不影响后续转发。
	raw := safeRequestBody(r)
	if len(raw) == 0 {
		return decision
	}

	// 超长请求截断：扫描成本高且命中概率低。
	maxBytes := guard.MaxScanBytes
	if maxBytes <= 0 {
		maxBytes = defaultInjectionScanBytes
	}
	if len(raw) > maxBytes {
		raw = raw[:maxBytes]
	}

	// 抽取待检测文本：优先结构化解析 messages[].content，
	// 解析失败则退化为扫描原始文本。
	texts := extractPromptTexts(raw)
	if len(texts) == 0 {
		// NOTE: 结构化解析失败时的兜底。
		// 非标准协议（如厂商私有字段、多模态数组形态的 content）
		// 会解析不出 messages，退化为扫描原始文本，
		// 用正则规则兜底，不放过明显攻击。
		texts = []string{string(raw)}
	}

	// 逐段检测，累加结论。
	seenCategory := make(map[string]bool)
	seenRule := make(map[string]bool)
	for _, text := range texts {
		if strings.TrimSpace(text) == "" {
			continue
		}
		result := guardrails.DetectInjection(text)
		if len(result.Findings) == 0 {
			continue
		}
		// 风险分取各段最大值而非累加——
		// 同一请求里重复出现同类攻击不应放大风险分。
		if result.RiskScore > decision.RiskScore {
			decision.RiskScore = result.RiskScore
		}
		for _, f := range result.Findings {
			cat := string(f.Category)
			if !seenCategory[cat] {
				seenCategory[cat] = true
				decision.Categories = append(decision.Categories, cat)
			}
			if !seenRule[f.Rule] {
				seenRule[f.Rule] = true
				decision.Rules = append(decision.Rules, f.Rule)
			}
			if decision.Snippet == "" {
				decision.Snippet = f.Snippet
			}
		}
	}

	// 阻断决策：仅当配置了阈值且风险分达标。
	if guard.BlockThreshold > 0 && decision.RiskScore >= guard.BlockThreshold {
		decision.Blocked = true
	}
	return decision
}

// extractPromptTexts 从请求体中抽取待检测的文本片段。
//
// 参数说明：
//   - raw: [byte] 请求体原始字节
//
// 返回说明：
//   - [[]string] 待检测文本列表
//
// 说明：
//
//	优先按 OpenAI 兼容结构解析 messages[].content。
//	解析失败返回空列表，由调用方退化为扫描原始文本。
func extractPromptTexts(raw []byte) []string {
	var req chatCompletionsRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil
	}
	texts := make([]string, 0, len(req.Messages))
	for _, msg := range req.Messages {
		if msg.Content != "" {
			texts = append(texts, msg.Content)
		}
	}
	return texts
}

// handleInjectionDecision 处理注入检测结论：记录指标、记日志、必要时阻断。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//   - route: [*config.RouteConfig] 命中的路由
//   - decision: [injectionDecision] 检测结论
//   - requestID: [string] 请求 ID
//
// 返回说明：
//   - [bool] true 表示请求已被阻断，调用方应立即返回
//
// 说明：
//
//	IMPORTANT: 阻断时返回 400 而不是 403。
//	400 表示「请求内容有问题」，403 会被理解为「你没有权限」——
//	后者会让调用方误以为是凭证问题，排查方向完全跑偏。
//
//	IMPORTANT: 命中片段要过 PII 护栏后再落日志。
//	攻击者完全可能在注入载荷里塞真实手机号、身份证、API Key
//	来「投毒」平台日志——不做脱敏等于给攻击者开了一条泄露通道。
func (h *Handler) handleInjectionDecision(
	w http.ResponseWriter,
	r *http.Request,
	route *config.RouteConfig,
	decision injectionDecision,
	requestID string,
) bool {
	if len(decision.Categories) == 0 {
		return false
	}

	action := "logged"
	if decision.Blocked {
		action = "blocked"
	}

	for _, category := range decision.Categories {
		h.metrics.IncInjectionDetected(route.Upstream, category, action)
	}

	// 片段脱敏后再落日志。
	safeSnippet, _ := guardrails.SanitizeText(decision.Snippet)

	logAttrs := []any{
		"upstream", route.Upstream,
		"path", r.URL.Path,
		"risk_score", decision.RiskScore,
		"categories", strings.Join(decision.Categories, ","),
		"rules", strings.Join(decision.Rules, ","),
		"snippet", safeSnippet,
		"action", action,
		"request_id", requestID,
	}
	if decision.Blocked {
		h.log.Warn("提示词注入已阻断", logAttrs...)
	} else {
		h.log.Warn("检出提示词注入痕迹", logAttrs...)
	}

	if !decision.Blocked {
		return false
	}

	// 阻断：回写风险头，让业务方知道被拒的原因。
	w.Header().Set(HeaderInjectionRisk, "blocked")
	writeOpenAIError(w, http.StatusBadRequest, errTypeInvalidRequest,
		"prompt_injection_detected",
		"请求内容被检测为提示词注入，已拒绝", requestID)
	return true
}
