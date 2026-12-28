package respcache

import (
	"testing"
	"time"
)

// TestCacheableRequest 验证可缓存判定的边界条件。
//
// 判定矩阵：
//   - 非 POST / 非推理端点 → 不可缓存
//   - stream=true / 缺省 stream=false → true 不可缓存 / false 可缓存
//   - n>1 → 不可缓存
//   - temperature 缺省 → 不可缓存（缺省值是 1.0，非确定性）
//   - temperature>0 → 不可缓存
//   - temperature==0 → 可缓存
//   - 解析失败 → 不可缓存
func TestCacheableRequest(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
		body   string
		want   bool
	}{
		{"temperature缺省不可缓存", "POST", "/v1/chat/completions",
			`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, false},
		{"显式stream_false且temperature零可缓存", "POST", "/v1/chat/completions",
			`{"model":"gpt-4o","messages":[],"stream":false,"temperature":0}`, true},
		{"流式请求不可缓存", "POST", "/v1/chat/completions",
			`{"model":"gpt-4o","messages":[],"stream":true}`, false},
		{"GET方法不可缓存", "GET", "/v1/chat/completions", ``, false},
		{"非推理端点", "POST", "/v1/embeddings",
			`{"model":"e","input":"x"}`, false},
		{"多候选不可缓存", "POST", "/v1/chat/completions",
			`{"model":"gpt-4o","messages":[],"n":3}`, false},
		{"temperature正数不可缓存", "POST", "/v1/chat/completions",
			`{"model":"gpt-4o","messages":[],"temperature":0.7}`, false},
		{"temperature零可缓存", "POST", "/v1/chat/completions",
			`{"model":"gpt-4o","messages":[],"temperature":0}`, true},
		{"temperature负数不可缓存", "POST", "/v1/chat/completions",
			`{"model":"gpt-4o","messages":[],"temperature":-1}`, false},
		{"非法JSON不可缓存", "POST", "/v1/chat/completions",
			`{not-json`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CacheableRequest(tt.method, tt.path, []byte(tt.body)); got != tt.want {
				t.Errorf("CacheableRequest(%s,%s) = %v, want %v", tt.method, tt.path, got, tt.want)
			}
		})
	}
}

// TestCacheKeyDeterminism 验证缓存键的确定性与归一化行为。
//
// 断言：
//   - 相同模型+相同请求体 → 相同键
//   - 仅 metadata.request_id 不同 → 相同键（归一化剔除）
//   - 消息内容不同 → 不同键
//   - 不同模型 → 不同键
//   - 不同命名空间 → 不同键（租户隔离）
//   - JSON 键序不同 → 相同键（归一化按 key 排序）
func TestCacheKeyDeterminism(t *testing.T) {
	c := New(nil, Options{TTL: time.Minute})

	base := `{"model":"gpt-4o","messages":[{"role":"user","content":"你好"}],"metadata":{"request_id":"req_A"}}`
	sameButDiffMeta := `{"model":"gpt-4o","messages":[{"role":"user","content":"你好"}],"metadata":{"request_id":"req_B"}}`
	diffContent := `{"model":"gpt-4o","messages":[{"role":"user","content":"再见"}]}`
	diffModel := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"你好"}]}`
	reordered := `{"messages":[{"role":"user","content":"你好"}],"model":"gpt-4o","metadata":{"request_id":"req_A"}}`

	k1 := c.BuildKey("tenant-a", "gpt-4o", []byte(base))
	k2 := c.BuildKey("tenant-a", "gpt-4o", []byte(sameButDiffMeta))
	k3 := c.BuildKey("tenant-a", "gpt-4o", []byte(diffContent))
	k4 := c.BuildKey("tenant-a", "gpt-4o", []byte(diffModel))
	k5 := c.BuildKey("tenant-b", "gpt-4o", []byte(base))
	k6 := c.BuildKey("tenant-a", "gpt-4o", []byte(reordered))

	if k1 != k2 {
		t.Errorf("仅 metadata 不同应同键：\n%s\n%s", k1, k2)
	}
	if k1 == k3 {
		t.Errorf("消息内容不同应不同键")
	}
	if k1 == k4 {
		t.Errorf("模型不同应不同键")
	}
	if k1 == k5 {
		t.Errorf("跨租户应不同键：%s", k1)
	}
	if k1 != k6 {
		t.Errorf("JSON 键序不同应同键（归一化）：\n%s\n%s", k1, k6)
	}
	// 键必须带 hash tag（租户隔离 + 集群同 slot）。
	if len(k1) < 10 || k1[:8] != "eatc:rc:" {
		t.Errorf("键前缀应为 eatc:rc:，got %s", k1)
	}
}

// TestNormalizeBodyFallback 验证非 JSON 请求体的归一化回退。
//
// 断言：解析失败时返回原样副本（内容一致，独立内存）。
func TestNormalizeBodyFallback(t *testing.T) {
	raw := []byte(`this is not json {`)
	out := normalizeBody(raw)
	if string(out) != string(raw) {
		t.Errorf("非 JSON 应原样返回：got %q want %q", out, raw)
	}
	// 修改副本不应影响原 slice（独立拷贝）。
	out[0] = 'X'
	if raw[0] == 'X' {
		t.Errorf("归一化副本应与原 slice 独立")
	}
}

// TestPutRejectsOversizedBody 验证超大响应体不写入缓存。
//
// 说明：Put 对超限体应静默返回 nil（不算错误），绝不写入。
func TestPutRejectsOversizedBody(t *testing.T) {
	// 用 nil client 构造实例——Put 在超限分支应在触达 Redis 前返回。
	c := New(nil, Options{MaxBodyBytes: 16})
	entry := &Entry{
		Status:      200,
		ContentType: "application/json",
		Body:        make([]byte, 64), // 64 字节 > 上限 16 字节
	}
	if err := c.Put(t.Context(), "k", entry); err != nil {
		t.Errorf("超限响应应静默跳过（nil），got error: %v", err)
	}
	// 空条目同样跳过。
	if err := c.Put(t.Context(), "k", nil); err != nil {
		t.Errorf("nil 条目应静默跳过，got error: %v", err)
	}
}
