package config

// 本文件验证配置层的默认值与校验规则。
//
// 覆盖的核心不变量：
//   - 默认配置能通过校验（零配置即可启动）；
//   - 入口请求体上限不得低于降级重放上限
//     （否则「能过入口却拿不到快照」，降级能力被静默削弱）。
//
// 为什么这个测试重要：
//
//	校验规则的价值全在「该报错的时候真的报错」。
//	如果配置写错了却能正常启动，
//	用户会在生产环境里发现「配了降级但某些请求用不上」——
//	这类问题从行为上极难定位，只能在配置期拦住。

import "testing"

// newValidConfig 构造一份通过校验的基础配置。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//
// 返回说明：
//   - [*Config] 基础配置实例
func newValidConfig(t *testing.T) *Config {
	t.Helper()
	cfg := &Config{
		Server: ServerConfig{Listen: "127.0.0.1:8080"},
		Upstreams: []UpstreamConfig{
			{Name: "up1", Target: "http://127.0.0.1:9000"},
		},
		Routes: []RouteConfig{
			{PathPrefix: "/v1/", Upstream: "up1"},
		},
	}
	return cfg
}

// TestDefaultConfigPassesValidation 验证默认配置能通过校验。
//
// 说明：
//
//	默认值保证「零配置即可启动」——
//	默认配置若过不了校验，网关开箱即崩。
//
// 使用示例：
//
//	go test -run TestDefaultConfigPassesValidation ./internal/config/
func TestDefaultConfigPassesValidation(t *testing.T) {
	cfg := Default()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("默认配置应通过校验，实际报错：%v", err)
	}
}

// TestRequestLimitBelowReplayBoundRejected 验证入口上限低于重放上限时报错。
//
// 说明：
//
//	入口上限 < 重放上限时，会出现「小于入口上限但大于重放上限」的请求体：
//	它们能通过入口，却拿不到请求体快照，降级能力被静默削弱。
//
// 使用示例：
//
//	go test -run TestRequestLimitBelowReplayBoundRejected ./internal/config/
func TestRequestLimitBelowReplayBoundRejected(t *testing.T) {
	cfg := newValidConfig(t)
	cfg.RequestLimits.MaxBodyBytes = MinReplayBodyBytes - 1

	if err := cfg.Validate(); err == nil {
		t.Fatal("入口上限低于降级重放上限时应报错，实际未报错")
	}
}

// TestRequestLimitEqualToReplayBoundAllowed 验证入口上限等于重放上限时允许。
//
// 说明：
//
//	边界值必须放行——
//	「小于」才需要拦，「等于」是合法配置。
//
// 使用示例：
//
//	go test -run TestRequestLimitEqualToReplayBoundAllowed ./internal/config/
func TestRequestLimitEqualToReplayBoundAllowed(t *testing.T) {
	cfg := newValidConfig(t)
	cfg.RequestLimits.MaxBodyBytes = MinReplayBodyBytes

	if err := cfg.Validate(); err != nil {
		t.Fatalf("入口上限等于重放上限时应允许，实际报错：%v", err)
	}
}

// TestRequestLimitZeroMeansUnlimited 验证上限为 0 时不限制且通过校验。
//
// 说明：
//
//	0 是显式关闭该能力的开关，语义上等价于「不限制」。
//
// 使用示例：
//
//	go test -run TestRequestLimitZeroMeansUnlimited ./internal/config/
func TestRequestLimitZeroMeansUnlimited(t *testing.T) {
	cfg := newValidConfig(t)
	cfg.RequestLimits.MaxBodyBytes = 0

	if err := cfg.Validate(); err != nil {
		t.Fatalf("上限为 0 时应通过校验，实际报错：%v", err)
	}
}

// TestDefaultRequestLimitIsSane 验证默认入口上限合理。
//
// 说明：
//
//	默认值要能覆盖绝大多数推理请求（含图片 base64 的多模态请求），
//	同时不得低于降级重放上限。
//
// 使用示例：
//
//	go test -run TestDefaultRequestLimitIsSane ./internal/config/
func TestDefaultRequestLimitIsSane(t *testing.T) {
	cfg := Default()
	if cfg.RequestLimits.MaxBodyBytes <= 0 {
		t.Fatal("默认入口上限应为正数")
	}
	if cfg.RequestLimits.MaxBodyBytes < MinReplayBodyBytes {
		t.Fatalf("默认入口上限 %d 不得低于降级重放上限 %d",
			cfg.RequestLimits.MaxBodyBytes, MinReplayBodyBytes)
	}
}

// TestUpstreamTimeoutValidation 验证上游超时配置的校验规则。
//
// 说明：
//
//	三个超时项的取值语义各不相同，校验必须跟上：
//	  - dial_timeout / tls_handshake_timeout：
//	    0 表示用默认值，正数为自定义值，负数非法；
//	  - response_idle_timeout：
//	    负数是「显式关闭保护」的合法用法，不该被拦。
//
//	为什么要拦负数：
//	建连阶段没有「完全不超时」的合理场景——
//	真要放开，兜底默认值就已经在起作用了，
//	写一个负数进去大概率是配置写错了。
//
//	使用示例：
//
//	go test -run TestUpstreamTimeoutValidation ./internal/config/
func TestUpstreamTimeoutValidation(t *testing.T) {
	// 负数 dial_timeout 应报错。
	cfg := newValidConfig(t)
	cfg.Upstreams[0].DialTimeout = -1
	if err := cfg.Validate(); err == nil {
		t.Fatal("dial_timeout 为负数时应报错")
	}

	// 负数 tls_handshake_timeout 应报错。
	cfg = newValidConfig(t)
	cfg.Upstreams[0].TLSHandshakeTimeout = -1
	if err := cfg.Validate(); err == nil {
		t.Fatal("tls_handshake_timeout 为负数时应报错")
	}

	// 负数 response_idle_timeout 是合法用法（显式关闭保护）。
	cfg = newValidConfig(t)
	cfg.Upstreams[0].ResponseIdleTimeout = -1
	if err := cfg.Validate(); err != nil {
		t.Fatalf("response_idle_timeout 为负数应合法，实际报错：%v", err)
	}

	// 正常取值应通过。
	cfg = newValidConfig(t)
	cfg.Upstreams[0].DialTimeout = 10
	cfg.Upstreams[0].TLSHandshakeTimeout = 5
	cfg.Upstreams[0].ResponseIdleTimeout = 60
	if err := cfg.Validate(); err != nil {
		t.Fatalf("正常超时取值应通过校验，实际报错：%v", err)
	}
}
