package proxy

// 本文件实现「单请求输出 Token 上限」的强制执行。
//
// 背景（此前的能力空转）：
//
//	控制面的策略规则里有 max_tokens 维度（单请求最大输出 Token），
//	控制面下发时也会把它合并进 DataplanePolicyLimit，
//	但网关侧从来只读 rpm_limit 与 tpm_limit，
//	max_tokens 字段进了内存就被丢掉——
//	控制面上配的「单请求最大输出 Token」完全不起作用，
//	调用方想输出多少就输出多少，输出预算上限形同虚设。
//
// 本文件把它接上：按策略上限裁剪请求体里声明的输出 Token 数，
// 并在模型能力已知时主动注入输出上限。
//
// 设计取舍：
//
//	- 裁剪「调用方已经声明」的参数：始终执行。
//	- 主动注入输出上限：仅在模型能力参数已知时执行。
//	  原因：不同模型认的参数名不同（推理模型只认 max_completion_tokens，
//	  部分模型压根不接受输出上限参数），
//	  盲注会让上游直接返回 400——
//	  把一个「限得更严」的需求变成「服务不可用」更糟。
//	  能力参数由控制面下发（models.capabilities），
//	  未知时退化为「只裁剪不注入」的保守行为。
//	- 裁剪在缓存查找之前执行，缓存键与真正发往上游的请求体保持一致。
//	- 影子模式下只记录不裁剪，与 TPM/RPM 的影子语义一致。

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// 模型能力参数里的约定键。
const (
	// capKeyOutputTokenParam 是「输出上限参数名」的能力键。
	//
	// 说明：
	//
	//	取值形如 max_tokens / max_completion_tokens。
	//	网关据此决定往请求体里注入哪个参数名。
	capKeyOutputTokenParam = "output_token_param"

	// capKeyMaxOutputTokens 是「模型单次输出上限」的能力键。
	capKeyMaxOutputTokens = "max_output_tokens"
)

// 允许注入的输出上限参数名白名单。
//
// 说明：
//
//	能力参数来自控制面下发，理论上可能被填成任意字符串。
//	注入到请求体里的键名必须限定在已知参数集合内，
//	否则会往请求体塞进上游根本不认识的字段。
var allowedOutputTokenParams = map[string]bool{
	"max_tokens":            true,
	"max_completion_tokens": true,
}

// clampMaxTokensInBody 把请求体里声明的输出 Token 上限裁剪到策略允许值，
// 并在能力参数已知时注入缺失的输出上限。
//
// 参数说明：
//   - r: [*http.Request] 待转发的请求
//   - limit: [int] 策略允许的单请求输出 Token 上限，必须为正数
//   - capabilities: [map[string]any] 模型能力参数，
//     可为 nil（表示能力未知，此时不注入）
//
// 返回说明：
//   - [int] 生效的输出 Token 数（裁剪或注入后的值）；未声明时为 0
//   - [bool] 请求体是否被改写（裁剪或注入）
//
// 说明：
//
//	请求体读出后会原样还原，不影响后续转发。
//	非 JSON、解析失败、体积过大时保持原样并返回 0/false——
//	此时网关无法得知调用方的意图，放行比猜测更安全。
//
//	生效上限取「策略上限」与「模型自身输出上限」的较小值：
//	策略允许 10 万但模型只支持 4096 时，注入 10 万会让上游直接 400。
//
// 使用示例：
//
//	eff, clamped := clampMaxTokensInBody(r, 4096, nil)
//	if clamped {
//	    // 请求体里的 max_tokens 已被改为 4096
//	}
func clampMaxTokensInBody(
	r *http.Request,
	limit int,
	capabilities map[string]any,
) (int, bool) {
	if limit <= 0 || r.Body == nil {
		return 0, false
	}

	// 生效上限 = 策略上限 ∩ 模型能力上限。
	//
	// IMPORTANT: 不能只按策略上限注入。
	//   策略允许的上限可能超过模型自身能力
	//   （如策略 10 万、模型只支持 4096），
	//   注入超出模型能力的值会让上游返回 400。
	limit = effectiveMaxTokens(limit, capabilities)

	// 只处理 JSON 类型的请求体。
	contentType := r.Header.Get("Content-Type")
	if !strings.Contains(strings.ToLower(contentType), "application/json") {
		return 0, false
	}

	// 请求体过大时不做改写，避免为裁剪一个数字而把大请求体读进内存。
	const maxClampBodyBytes = 10 << 20
	if r.ContentLength > maxClampBodyBytes {
		return 0, false
	}

	raw, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		r.Body = io.NopCloser(bytes.NewReader(raw))
		return 0, false
	}
	// 先还原原始请求体：无论裁剪是否成功，后续转发都要能读到完整内容。
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))

	// IMPORTANT: 用 UseNumber 解码，避免大整数被转成 float64 丢精度
	// （max_tokens 超过 2^53 时会被科学计数法改写，上游直接报错）。
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var payload map[string]any
	if err := decoder.Decode(&payload); err != nil {
		return 0, false
	}

	clamped := false
	for _, field := range []string{"max_tokens", "max_completion_tokens"} {
		value, ok := payload[field]
		if !ok {
			continue
		}
		num, ok := value.(json.Number)
		if !ok {
			continue
		}
		declared, err := num.Int64()
		if err != nil || declared <= 0 {
			continue
		}
		if declared <= int64(limit) {
			continue
		}
		payload[field] = json.Number(strconv.Itoa(limit))
		clamped = true
	}

	// 调用方没声明输出上限时：能力参数已知才注入。
	//
	// IMPORTANT: 这是「只裁剪不注入」原则的例外实现。
	//	没有能力参数时无法确定该用 max_tokens 还是 max_completion_tokens，
	//	盲注会让上游返回 400，因此能力未知时保持原样。
	injected := false
	if !clamped && declaredMaxTokens(payload) == 0 {
		if param := outputTokenParam(capabilities); param != "" {
			payload[param] = json.Number(strconv.Itoa(limit))
			injected = true
		}
	}

	if !clamped && !injected {
		return declaredMaxTokens(payload), false
	}

	rewritten, err := json.Marshal(payload)
	if err != nil {
		return declaredMaxTokens(payload), false
	}

	r.Body = io.NopCloser(bytes.NewReader(rewritten))
	r.ContentLength = int64(len(rewritten))
	r.Header.Set("Content-Length", strconv.Itoa(len(rewritten)))
	return declaredMaxTokens(payload), true
}

// effectiveMaxTokens 计算本次生效的输出 Token 上限。
//
// 参数说明：
//   - limit: [int] 策略允许的上限
//   - capabilities: [map[string]any] 模型能力参数，可为 nil
//
// 返回说明：
//   - [int] 生效上限
//
// 说明：
//
//	模型能力里声明了 max_output_tokens 时，
//	生效上限取策略上限与模型上限的较小值。
//	能力未知时保持策略上限（不做猜测性收紧）。
func effectiveMaxTokens(limit int, capabilities map[string]any) int {
	modelMax := maxOutputTokens(capabilities)
	if modelMax > 0 && modelMax < limit {
		return modelMax
	}
	return limit
}

// maxOutputTokens 从能力参数里取出模型单次输出上限。
//
// 参数说明：
//   - capabilities: [map[string]any] 模型能力参数，可为 nil
//
// 返回说明：
//   - [int] 模型输出上限；未声明或取值非法时返回 0
//
// 说明：
//
//	能力参数是下发的数据，取值可能是浮点数、字符串或负数，
//	一律按「未知」处理返回 0，不参与上限收紧。
func maxOutputTokens(capabilities map[string]any) int {
	if len(capabilities) == 0 {
		return 0
	}
	raw, ok := capabilities[capKeyMaxOutputTokens]
	if !ok {
		return 0
	}
	num, ok := raw.(float64)
	if !ok {
		return 0
	}
	value := int(num)
	if value <= 0 {
		return 0
	}
	return value
}

// outputTokenParam 从能力参数里取出输出上限的参数名。
//
// 参数说明：
//   - capabilities: [map[string]any] 模型能力参数，可为 nil
//
// 返回说明：
//   - [string] 参数名；能力未知或取值非法时返回空串
//
// 说明：
//
//	只接受白名单内的参数名——
//	能力参数是下发的数据，不能假设它一定合法。
//	参数名非法时返回空串，调用方据此放弃注入（保守行为）。
func outputTokenParam(capabilities map[string]any) string {
	if len(capabilities) == 0 {
		return ""
	}
	raw, ok := capabilities[capKeyOutputTokenParam]
	if !ok {
		return ""
	}
	name, ok := raw.(string)
	if !ok {
		return ""
	}
	name = strings.TrimSpace(name)
	if !allowedOutputTokenParams[name] {
		return ""
	}
	return name
}

// declaredMaxTokens 取请求体里声明的输出 Token 数。
//
// 参数说明：
//   - payload: [map[string]any] 已解析的请求体
//
// 返回说明：
//   - [int] 声明值；未声明时为 0
//
// 说明：
//
//	优先级与 extractMaxTokens 保持一致：
//	max_tokens 优先，其次 max_completion_tokens。
//	两者都缺失或非正数时返回 0。
func declaredMaxTokens(payload map[string]any) int {
	read := func(field string) int {
		num, ok := payload[field].(json.Number)
		if !ok {
			return 0
		}
		value, err := num.Int64()
		if err != nil || value <= 0 {
			return 0
		}
		return int(value)
	}

	if value := read("max_tokens"); value > 0 {
		return value
	}
	return read("max_completion_tokens")
}
