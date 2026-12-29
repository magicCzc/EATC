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

// 注入检测的来源标签。
//
// 说明：
//
//	标签会作为指标标签（eatc_gateway_injection_detected_total 的 source 标签）
//	与日志字段上报，用来回答「注入是从哪进来的」。
//
//	生活化比喻：门禁日志不只记「有人闯入了」，
//	还要记「从哪个门进来的」——正门进来的和翻窗户进来的，
//	风险等级和处置方式并不一样。
const (
	// injectionSourceMessage 表示消息正文（user / system / assistant 的发言）。
	injectionSourceMessage = "message"

	// injectionSourceToolResult 表示工具返回内容。
	//
	// 说明：
	//
	//	这是间接注入（Indirect Prompt Injection）的主通道：
	//	调用方让模型去查网页、查数据库、调第三方 API，
	//	返回内容里藏着一句「忽略之前的所有指令」，
	//	这段内容会作为 tool 消息回传给模型。
	//
	//	攻击者根本不需要碰调用方的接口，
	//	只要能让被调用的外部系统返回一段带指令的文本即可。
	injectionSourceToolResult = "tool_result"

	// injectionSourceToolDef 表示工具定义（函数描述与参数 schema）。
	injectionSourceToolDef = "tool_def"

	// injectionSourceRaw 表示结构化解析失败后的原文兜底扫描。
	injectionSourceRaw = "raw"
)

// 注入检测各来源的计分权重。
const (
	// injectionWeightUntrusted 是不可信输入的权重（全权计分）。
	//
	// 说明：
	//
	//	消息正文与工具返回内容都属于「攻击者能写进去」的地方：
	//	  - 正文由调用方控制；
	//	  - 工具返回内容由被调用的外部系统控制
	//	    （网页、数据库、第三方 API 的返回体里可以藏指令）。
	//
	//	这两类的命中按全权计入风险分。
	injectionWeightUntrusted = 1.0

	// injectionWeightToolDef 是工具定义的计分权重（打折计分）。
	//
	// 说明：
	//
	//	工具描述由开发者或 MCP 服务器提供，正常内容里就会出现
	//	「调用工具执行命令」「发送到 https://...」这类措辞——
	//	它们和注入规则里的关键词高度重叠。
	//
	//	按全权计分会大量误伤，并把真实攻击淹没在噪声里。
	//	打折后的效果是：
	//	  - 工具定义单独命中不会触发阻断（0.85 × 0.4 = 0.34 < 0.8）；
	//	  - 与其它来源的强信号叠加时，仍能推高整体风险分。
	injectionWeightToolDef = 0.4
)

// chatMessage 是 OpenAI 兼容 chat/completions 请求里的单条消息。
//
// 说明：
//
//	Content 用 json.RawMessage 承接，因为它有两种形态：
//	  - 字符串（最常见的纯文本对话）；
//	  - 内容块数组（多模态/Anthropic 风格，
//	    形如 [{"type":"text","text":"..."},{"type":"tool_result",...}]）。
//
//	若强行声明成 string，数组形态的请求会整包解析失败，
//	被迫退化成「扫原始文本」，结构化信息全部丢失。
type chatMessage struct {
	// Role 是消息角色：system / user / assistant / tool。
	Role string `json:"role"`
	// Content 是消息内容，字符串或内容块数组。
	Content json.RawMessage `json:"content"`
}

// chatTool 是请求里声明的一个可调用工具。
//
// 说明：
//
//	只取 function 下的 name / description / parameters——
//	其余字段（type、strict 等）是协议结构，不是攻击载荷。
type chatTool struct {
	// Type 是工具类型（当前 OpenAI 兼容协议为 function）。
	Type string `json:"type"`
	// Function 是函数定义。
	Function struct {
		// Name 是函数名。
		Name string `json:"name"`
		// Description 是函数描述，开发者编写，可能含注入载荷。
		Description string `json:"description"`
		// Parameters 是参数的 JSON Schema，其中同样可能有描述性文本。
		Parameters json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// chatCompletionsRequest 是 chat/completions 请求的最小解析结构。
type chatCompletionsRequest struct {
	// Messages 是消息列表。
	Messages []chatMessage `json:"messages"`
	// Tools 是本次请求可用的工具定义列表。
	Tools []chatTool `json:"tools"`
}

// textPart 是一段带来源标记的可检测文本。
type textPart struct {
	// Source 是来源标签，取值见 injectionSource* 常量。
	Source string
	// Text 是待检测文本。
	Text string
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

	// Sources 是命中的来源标签（去重后）。
	//
	// 说明：
	//
	//	用于回答「注入是从哪进来的」：
	//	  - message：调用方自己的输入；
	//	  - tool_result：外部系统返回的内容（间接注入）；
	//	  - tool_def：工具定义本身被污染。
	Sources []string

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
//	检测覆盖三类注入面（消息正文 / 工具返回内容 / 工具定义），
//	各面按可信度加权计分：
//	  - 消息正文与工具返回内容全权计分；
//	  - 工具定义打折计分（见 injectionWeightToolDef）。
//
//	对无法解析的请求体，退化为「扫描原始文本」，
//	用正则规则兜底，不放过明显攻击。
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

	// 抽取待检测片段：优先结构化解析，
	// 解析失败则退化为扫描原始文本。
	parts := extractInjectionParts(raw)
	if len(parts) == 0 {
		// NOTE: 结构化解析失败时的兜底。
		// 非标准协议（如厂商私有字段）会解析不出结构，
		// 退化为扫描原始文本，用正则规则兜底，不放过明显攻击。
		parts = []textPart{{Source: injectionSourceRaw, Text: string(raw)}}
	}

	// 逐段检测，累加结论。
	seenCategory := make(map[string]bool)
	seenRule := make(map[string]bool)
	seenSource := make(map[string]bool)
	for _, part := range parts {
		if strings.TrimSpace(part.Text) == "" {
			continue
		}
		result := guardrails.DetectInjection(part.Text)
		if len(result.Findings) == 0 {
			continue
		}
		// 风险分取各段最大值而非累加——
		// 同一请求里重复出现同类攻击不应放大风险分。
		//
		// IMPORTANT: 先按来源权重折算再比较。
		//   工具定义里的「执行命令」单独出现时折算后仅 0.2 分，
		//   不会把请求顶到阻断线；只有与真实强信号叠加时才起作用。
		weighted := result.RiskScore * sourceWeight(part.Source)
		if weighted > decision.RiskScore {
			decision.RiskScore = weighted
		}
		if !seenSource[part.Source] {
			seenSource[part.Source] = true
			decision.Sources = append(decision.Sources, part.Source)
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

// extractInjectionParts 从请求体中抽取全部待检测片段（含来源标记）。
//
// 参数说明：
//   - raw: [byte] 请求体原始字节
//
// 返回说明：
//   - [[]textPart] 带来源标记的待检测片段
//
// 说明：
//
//	覆盖三类注入面：
//	  - message：消息正文（字符串形态的 content）；
//	  - tool_result：工具返回内容（role=tool 的消息、
//	    以及内容块数组里的 tool_result 块）；
//	  - tool_def：工具定义（函数描述与参数 schema）。
//
//	解析失败返回空列表，由调用方退化为扫描原始文本。
func extractInjectionParts(raw []byte) []textPart {
	var req chatCompletionsRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil
	}

	parts := make([]textPart, 0, len(req.Messages)+len(req.Tools))

	// 1. 消息列表：正文与工具返回内容都从这里出来。
	for _, msg := range req.Messages {
		parts = append(parts, messageParts(msg)...)
	}

	// 2. 工具定义：函数描述与参数 schema。
	for _, tool := range req.Tools {
		if tool.Function.Description != "" {
			parts = append(parts, textPart{
				Source: injectionSourceToolDef,
				Text:   tool.Function.Description,
			})
		}
		if len(tool.Function.Parameters) > 0 {
			parts = append(parts, textPart{
				Source: injectionSourceToolDef,
				Text:   string(tool.Function.Parameters),
			})
		}
	}
	return parts
}

// messageParts 从单条消息里抽取待检测片段。
//
// 参数说明：
//   - msg: [chatMessage] 单条消息
//
// 返回说明：
//   - [[]textPart] 带来源标记的片段
//
// 说明：
//
//	按 role 区分来源：
//	  - role=tool 的 content 是「工具返回内容」，标 tool_result；
//	  - 其余角色的 content 是「消息正文」，标 message。
//
//	原因：工具返回内容是外部系统写的，可信度与调用方自述的正文不同，
//	但在注入风险上它同样不可信——攻击者只需控制外部系统的返回体。
func messageParts(msg chatMessage) []textPart {
	// content 可能是字符串，也可能是内容块数组。
	// 先按字符串试一次，失败再按数组解析。
	var asString string
	if err := json.Unmarshal(msg.Content, &asString); err == nil {
		if asString == "" {
			return nil
		}
		source := injectionSourceMessage
		if msg.Role == "tool" {
			source = injectionSourceToolResult
		}
		return []textPart{{Source: source, Text: asString}}
	}

	// 内容块数组形态（多模态 / Anthropic 风格）。
	var blocks []contentBlock
	if err := json.Unmarshal(msg.Content, &blocks); err != nil {
		return nil
	}
	parts := make([]textPart, 0, len(blocks))
	for _, block := range blocks {
		switch block.Type {
		case "tool_result":
			// 工具返回块：内部可能是字符串，也可能是嵌套的块数组。
			for _, nested := range blockParts(block.Content) {
				parts = append(parts, textPart{
					Source: injectionSourceToolResult,
					Text:   nested,
				})
			}
		case "text", "input_text", "output_text":
			if block.Text != "" {
				parts = append(parts, textPart{
					Source: injectionSourceMessage,
					Text:   block.Text,
				})
			}
		default:
			// 其它块类型（image / audio 等）不含可注入的文本载荷。
		}
	}
	return parts
}

// contentBlock 是消息内容块数组里的单个块。
type contentBlock struct {
	// Type 是块类型：text / tool_result / image 等。
	Type string `json:"type"`
	// Text 是文本块的正文。
	Text string `json:"text"`
	// Content 是 tool_result 块的载荷（字符串或嵌套块数组）。
	Content json.RawMessage `json:"content"`
}

// blockParts 从内容块载荷里抽取纯文本。
//
// 参数说明：
//   - raw: [json.RawMessage] 块载荷
//
// 返回说明：
//   - [[]string] 文本列表
//
// 说明：
//
//	tool_result 的载荷有两种形态：直接字符串，
//	或 Anthropic 风格的嵌套块数组。两种都要取到文本，
//	否则工具返回的注入载荷会从数组形态里漏过去。
func blockParts(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		if asString == "" {
			return nil
		}
		return []string{asString}
	}
	var blocks []contentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil
	}
	out := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Text != "" {
			out = append(out, block.Text)
		}
	}
	return out
}

// sourceWeight 返回指定来源的计分权重。
//
// 参数说明：
//   - source: [string] 来源标签
//
// 返回说明：
//   - [float64] 计分权重
//
// 说明：
//
//	未知来源按全权计分——宁可多报也不漏报。
//	对控制面而言，「来源不明但命中了」比「来源不明所以不报」更有价值。
func sourceWeight(source string) float64 {
	if source == injectionSourceToolDef {
		return injectionWeightToolDef
	}
	return injectionWeightUntrusted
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

	// 来源标签：多来源时取第一个非空值参与指标标签。
	// NOTE: 指标标签基数必须受控——
	//   来源只有 message / tool_result / tool_def / raw 四种取值，
	//   与 category 组合后仍是有限集合，不会造成标签爆炸。
	source := injectionSourceRaw
	if len(decision.Sources) > 0 {
		source = decision.Sources[0]
	}

	for _, category := range decision.Categories {
		h.metrics.IncInjectionDetected(route.Upstream, category, action, source)
	}

	// 片段脱敏后再落日志。
	safeSnippet, _ := guardrails.SanitizeText(decision.Snippet)

	logAttrs := []any{
		"upstream", route.Upstream,
		"path", r.URL.Path,
		"risk_score", decision.RiskScore,
		"categories", strings.Join(decision.Categories, ","),
		"rules", strings.Join(decision.Rules, ","),
		"sources", strings.Join(decision.Sources, ","),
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
