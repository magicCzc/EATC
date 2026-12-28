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
// 本文件把它接上：按策略上限裁剪请求体里声明的输出 Token 数。
//
// 设计取舍：
//
//	- 只裁剪「调用方已经声明」的参数，不主动注入。
//	  原因：网关没有模型能力参数表（哪些模型只认 max_completion_tokens、
//	  哪些模型压根不接受该参数），盲注会让上游直接返回 400，
//	  把一个「限得更严」的需求变成「服务不可用」更糟。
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

// clampMaxTokensInBody 把请求体里声明的输出 Token 上限裁剪到策略允许值。
//
// 参数说明：
//   - r: [*http.Request] 待转发的请求
//   - limit: [int] 策略允许的单请求输出 Token 上限，必须为正数
//
// 返回说明：
//   - [int] 裁剪后调用方声明的输出 Token 数；未声明时为 0
//   - [bool] 是否发生了裁剪
//
// 说明：
//
//	请求体读出后会原样还原，不影响后续转发。
//	非 JSON、解析失败、体积过大时保持原样并返回 0/false——
//	此时网关无法得知调用方的意图，放行比猜测更安全。
//
// 使用示例：
//
//	eff, clamped := clampMaxTokensInBody(r, 4096)
//	if clamped {
//	    // 请求体里的 max_tokens 已被改为 4096
//	}
func clampMaxTokensInBody(r *http.Request, limit int) (int, bool) {
	if limit <= 0 || r.Body == nil {
		return 0, false
	}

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

	if !clamped {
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
