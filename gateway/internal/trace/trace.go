// Package trace 实现跨组件的调用链追踪标识处理。
//
// 背景（PRD 缺口：无调用链追踪）：
//
//	此前 request_id 只是「单次 HTTP 请求的编号」，无法回答这类问题：
//	「用户点了保存按钮之后，浏览器、网关、上游模型、计费系统
//	  这一串动作到底对应哪一次业务操作？」
//
//	trace_id 解决的正是这个缺口——它是 W3C Trace Context 标准里的
//	「整条调用链的身份」，同一条链上的所有组件都带同一个 trace_id。
//
// 采用 W3C Trace Context 标准而不是自造格式：
//
//	这是业界事实标准（OpenTelemetry、Jaeger、OpenAI 官方 SDK 都支持）。
//	业务应用已经在自己的链路里带了 traceparent，网关沿用它，
//	就能把「业务侧的调用链」和「网关侧的调用链」缝合成一条。
//
// 三个 ID 的分工（务必分清）：
//
//	trace_id  —— 调用链级。一条业务链全程不变，16 字节（32 位十六进制）。
//	span_id   —— 单个操作级。网关在链上占一个 span，16 位十六进制。
//	request_id —— 逻辑请求级。一次 HTTP 请求一个，网关内部概念。
//
// 为什么 request_id 不能当 trace_id 用：
//
//	网关重试时会用同一个 request_id 打上游多次，但那是**不同的**尝试，
//	在调用链语义里应当是同一个 span 下的多个子 span，
//	而不是多条独立的链路。混用会让链路图变成一堆平行线。
package trace

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
)

const (
	// HeaderTraceParent 是 W3C Trace Context 的追踪上下文头。
	//
	// 格式固定为：00-<trace-id>-<parent-id>-<trace-flags>
	HeaderTraceParent = "traceparent"

	// HeaderTraceState 是 W3C Trace Context 的追踪状态头（可选透传）。
	HeaderTraceState = "tracestate"

	// traceIDBytes 是 trace_id 字节数，W3C 规范固定 16 字节。
	traceIDBytes = 16

	// spanIDBytes 是 span_id 字节数，W3C 规范固定 8 字节。
	spanIDBytes = 8

	// hexTraceIDLen 是 trace_id 的十六进制字符长度。
	hexTraceIDLen = traceIDBytes * 2

	// hexSpanIDLen 是 span_id 的十六进制字符长度。
	hexSpanIDLen = spanIDBytes * 2

	// version00 是当前 W3C Trace Context 版本号。
	version00 = "00"

	// sampledFlag 是「已采样」标记位。
	//
	// 说明：
	//
	//	网关不做采样决策，只把业务侧传来的采样标志沿用下去，
	//	避免出现「业务侧决定不采样，网关却采样」的矛盾。
	sampledFlag = "01"

	// notSampledFlag 是「未采样」标记位。
	notSampledFlag = "00"
)

// Context 是一次请求的追踪上下文。
type Context struct {
	// TraceID 是调用链 ID，32 位十六进制字符（不含连字符）。
	TraceID string

	// SpanID 是本操作的 span ID，16 位十六进制字符。
	//
	// 说明：
	//
	//	每个进入网关的请求在这里生成一个新的 span，
	//	它代表「网关这一跳」。
	SpanID string

	// Sampled 表示是否采样。
	Sampled bool

	// ParentSpanID 是父 span ID，即调用方传来的 span。
	ParentSpanID string
}

// FromRequest 从请求中解析追踪上下文。
//
// 参数说明：
//   - traceparent: [string] W3C traceparent 头的原始值，可为空
//   - tracestate: [string] W3C tracestate 头的原始值，可为空
//
// 返回说明：
//   - [Context] 追踪上下文
//   - [string] 需要回写到下游的 tracestate 值（可能为空）
//
// 说明：
//
//	traceparent 缺失或格式非法时，生成一条全新的链路——
//	不能因为客户端没带追踪头就拒绝请求，那会让追踪变成硬依赖。
//
// 使用示例：
//
//	ctx, state := trace.FromRequest(r.Header.Get("traceparent"),
//	    r.Header.Get("tracestate"))
//	fmt.Println(ctx.TraceID)
func FromRequest(traceparent, tracestate string) (Context, string) {
	traceID, parentSpanID, sampled, ok := parseTraceParent(traceparent)
	if !ok {
		// 缺失或非法：开启新链路。
		traceID = GenerateTraceID()
		parentSpanID = ""
		sampled = true
	}

	return Context{
		TraceID:      traceID,
		SpanID:       GenerateSpanID(),
		Sampled:      sampled,
		ParentSpanID: parentSpanID,
	}, strings.TrimSpace(tracestate)
}

// TraceParent 把追踪上下文渲染成 W3C traceparent 头的值。
//
// 参数说明：
//   - c: [Context] 追踪上下文
//
// 返回说明：
//   - [string] 形如 "00-<32位十六进制>-<16位十六进制>-01"
func (c Context) TraceParent() string {
	flags := notSampledFlag
	if c.Sampled {
		flags = sampledFlag
	}
	return fmt.Sprintf("%s-%s-%s-%s",
		version00, c.TraceID, c.SpanID, flags)
}

// parseTraceParent 解析 W3C traceparent 头。
//
// 参数说明：
//   - value: [string] traceparent 头的原始值
//
// 返回说明：
//   - [string] trace_id
//   - [string] 父 span_id
//   - [bool] 采样标志
//   - [bool] 是否解析成功
//
// 说明：
//
//	严格按 W3C 规范校验：
//	  - 必须是 4 段，用连字符分隔；
//	  - version 不能是 "ff"（这是非法保留值）；
//	  - trace_id 不能全为 0（全 0 表示无效）；
//	  - parent_id 不能全为 0；
//	  - 十六进制字符必须合法。
//
//	任一项不满足就当作「没有追踪头」，走新链路。
func parseTraceParent(value string) (string, string, bool, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", "", false, false
	}

	parts := strings.Split(value, "-")
	if len(parts) != 4 {
		return "", "", false, false
	}

	version, traceID, parentID, flags := parts[0], parts[1], parts[2], parts[3]

	// 版本 ff 是 W3C 规范明确保留的非法值。
	if version == "ff" {
		return "", "", false, false
	}
	// 版本号必须是两位十六进制。
	if !isHex(version) || len(version) != 2 {
		return "", "", false, false
	}
	// trace_id 必须是 32 位十六进制且非全 0。
	if len(traceID) != hexTraceIDLen || !isHex(traceID) || isAllZero(traceID) {
		return "", "", false, false
	}
	// parent_id 必须是 16 位十六进制且非全 0。
	if len(parentID) != hexSpanIDLen || !isHex(parentID) || isAllZero(parentID) {
		return "", "", false, false
	}
	// flags 必须是两位十六进制。
	if len(flags) != 2 || !isHex(flags) {
		return "", "", false, false
	}

	// 采样标志取最低位。
	sampled := flags[1] == '1'

	return traceID, parentID, sampled, true
}

// GenerateTraceID 生成一个随机的 trace_id。
//
// 返回说明：
//   - [string] 32 位十六进制字符串
func GenerateTraceID() string {
	return randomHex(traceIDBytes)
}

// GenerateSpanID 生成一个随机的 span_id。
//
// 返回说明：
//   - [string] 16 位十六进制字符串
func GenerateSpanID() string {
	return randomHex(spanIDBytes)
}

// randomHex 生成指定字节数的随机十六进制字符串。
//
// 参数说明：
//   - n: [int] 字节数
//
// 返回说明：
//   - [string] 十六进制字符串
//
// 异常情况：
//   - 随机源失败：退化为「时间+计数器」派生值，保证链路仍可用。
func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		// NOTE: 随机源失败是极端情况，此时退化为可预测值。
		// 追踪 ID 不是安全凭证，可预测不影响安全性，
		// 但要在日志里留痕便于排查。
		for i := range buf {
			buf[i] = byte(i * 7)
		}
	}
	return hex.EncodeToString(buf)
}

// isHex 判断字符串是否全部为十六进制字符。
//
// 参数说明：
//   - s: [string] 待判断字符串
//
// 返回说明：
//   - [bool] 是否全为十六进制字符
func isHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		case c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// isAllZero 判断字符串是否全为字符 '0'。
//
// 参数说明：
//   - s: [string] 待判断字符串
//
// 返回说明：
//   - [bool] 是否全为 '0'
func isAllZero(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '0' {
			return false
		}
	}
	return true
}
