package trace

import (
	"strings"
	"testing"
)

// TestFromRequestNoHeader 缺失 traceparent 时应开启新链路。
//
// 说明：
//
//	追踪是「尽力而为」的观测能力，不能因为客户端没带追踪头就拒绝请求。
func TestFromRequestNoHeader(t *testing.T) {
	ctx, state := FromRequest("", "")

	if len(ctx.TraceID) != hexTraceIDLen {
		t.Fatalf("新链路 trace_id 长度应为 %d，实际 %d", hexTraceIDLen, len(ctx.TraceID))
	}
	if !isHex(ctx.TraceID) {
		t.Fatalf("trace_id 应为十六进制，实际 %q", ctx.TraceID)
	}
	// 新链路的采样标志默认为开，否则链路会在网关侧凭空断掉。
	if !ctx.Sampled {
		t.Fatal("新链路应默认采样")
	}
	// 没有 tracestate 时不应回写空值，避免给下游塞一个无意义的空头。
	if state != "" {
		t.Fatalf("无 tracestate 时应返回空串，实际 %q", state)
	}
	if ctx.ParentSpanID != "" {
		t.Fatalf("新链路不应有父 span，实际 %q", ctx.ParentSpanID)
	}
}

// TestFromRequestValidHeader 合法 traceparent 应被正确解析并沿用 trace_id。
func TestFromRequestValidHeader(t *testing.T) {
	// 这是 W3C 规范里的示例值。
	const incoming = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

	ctx, _ := FromRequest(incoming, "")

	if ctx.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("trace_id 应沿用客户端值，实际 %q", ctx.TraceID)
	}
	if ctx.ParentSpanID != "00f067aa0ba902b7" {
		t.Fatalf("父 span 应为 00f067aa0ba902b7，实际 %q", ctx.ParentSpanID)
	}
	if !ctx.Sampled {
		t.Fatal("采样标志应沿用客户端的 01")
	}
	// 网关自己这一跳必须生成新的 span，否则链路上无法区分是谁在处理。
	if ctx.SpanID == "00f067aa0ba902b7" {
		t.Fatal("网关应生成新的 span_id")
	}
	if len(ctx.SpanID) != hexSpanIDLen {
		t.Fatalf("span_id 长度应为 %d，实际 %d", hexSpanIDLen, len(ctx.SpanID))
	}
}

// TestFromRequestInvalidHeader 非法 traceparent 应被忽略并开启新链路。
func TestFromRequestInvalidHeader(t *testing.T) {
	// 覆盖各种 W3C 规范明确判定为非法的形态。
	cases := []struct {
		name  string
		value string
	}{
		{"段数不足", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7"},
		{"版本为 ff", "ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"},
		{"trace_id 全零", "00-00000000000000000000000000000000-00f067aa0ba902b7-01"},
		{"trace_id 长度不对", "00-4bf92f3577b34da6-00f067aa0ba902b7-01"},
		{"父 span 全零", "00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01"},
		{"含非法字符", "00-zzz92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"},
		{"flags 长度不对", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-1"},
		{"完全不是追踪头", "hello-world"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := FromRequest(tc.value, "")
			if ctx.TraceID == "4bf92f3577b34da6a3ce929d0e0e4736" {
				t.Fatalf("非法 traceparent 不应被沿用: %q", tc.value)
			}
			if len(ctx.TraceID) != hexTraceIDLen {
				t.Fatalf("应生成合法的新 trace_id，实际 %q", ctx.TraceID)
			}
		})
	}
}

// TestTraceParentRoundTrip 生成的 traceparent 应符合 W3C 格式且可被自身解析。
func TestTraceParentRoundTrip(t *testing.T) {
	ctx, _ := FromRequest("", "")
	value := ctx.TraceParent()

	parts := strings.Split(value, "-")
	if len(parts) != 4 {
		t.Fatalf("traceparent 应为 4 段，实际 %q", value)
	}
	if parts[0] != version00 {
		t.Fatalf("版本号应为 %s，实际 %s", version00, parts[0])
	}
	if len(parts[1]) != hexTraceIDLen {
		t.Fatalf("trace_id 段长度应为 %d，实际 %d", hexTraceIDLen, len(parts[1]))
	}
	if len(parts[2]) != hexSpanIDLen {
		t.Fatalf("span_id 段长度应为 %d，实际 %d", hexSpanIDLen, len(parts[2]))
	}
	if parts[3] != sampledFlag {
		t.Fatalf("采样时应输出 %s，实际 %s", sampledFlag, parts[3])
	}

	// 自洽性：自己生成的值必须能被自己解析回来。
	parsed, _, _, ok := parseTraceParent(value)
	if !ok {
		t.Fatalf("自己生成的 traceparent 应可被解析: %q", value)
	}
	if parsed != ctx.TraceID {
		t.Fatalf("往返后 trace_id 不一致: %q vs %q", parsed, ctx.TraceID)
	}
}

// TestTraceParentNotSampled 未采样标志应被沿用。
func TestTraceParentNotSampled(t *testing.T) {
	const incoming = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00"

	ctx, _ := FromRequest(incoming, "")
	if ctx.Sampled {
		t.Fatal("采样标志 00 不应被当作已采样")
	}
	if !strings.HasSuffix(ctx.TraceParent(), notSampledFlag) {
		t.Fatalf("应沿用未采样标志，实际 %q", ctx.TraceParent())
	}
}

// TestTracestatePassthrough tracestate 应被原样透传。
func TestTracestatePassthrough(t *testing.T) {
	const state = "vendor1=abc,vendor2=def"

	_, got := FromRequest("", state)
	if got != state {
		t.Fatalf("tracestate 应原样透传，期望 %q，实际 %q", state, got)
	}
}

// TestSpanIDUniqueness 每次生成的 span_id 必须不同。
func TestSpanIDUniqueness(t *testing.T) {
	seen := make(map[string]bool, 512)
	for i := 0; i < 512; i++ {
		id := GenerateSpanID()
		if seen[id] {
			t.Fatalf("span_id 出现重复: %s", id)
		}
		seen[id] = true
	}
}

// TestGenerateTraceIDUniqueness 每次生成的 trace_id 必须不同。
func TestGenerateTraceIDUniqueness(t *testing.T) {
	seen := make(map[string]bool, 512)
	for i := 0; i < 512; i++ {
		id := GenerateTraceID()
		if seen[id] {
			t.Fatalf("trace_id 出现重复: %s", id)
		}
		seen[id] = true
	}
}
