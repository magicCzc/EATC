package config

// 本文件验证配置层的默认值与校验规则。
//
// 覆盖的核心不变量：
//   - 默认配置能通过校验（零配置即可启动）；
//   - 入口请求体上限不得低于降级重放上限
//     （否则「能过入口却拿不到快照」，降级能力被静默削弱）；
//   - 上游凭据的信封加密解密：带 enc:v1: 前缀的凭据加载时还原明文，
//     缺主密钥时 fail-closed 拒绝启动，明文凭据照常透传。
//
// 为什么这个测试重要：
//
//	校验规则的价值全在「该报错的时候真的报错」。
//	如果配置写错了却能正常启动，
//	用户会在生产环境里发现「配了降级但某些请求用不上」——
//	这类问题从行为上极难定位，只能在配置期拦住。
//	凭据解密同理：宁可网关起不来，也不能带错凭据转发。

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/magicCzc/EATC/gateway/internal/secretbox"
)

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

// testMasterSpec 构造测试用主密钥环 spec（32 字节密钥固定推导）。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//
// 返回说明：
//   - [string] 形如 "<kid>:<base64>" 的密钥环 spec
func testMasterSpec(t *testing.T) string {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 7)
	}
	return "gw-test:" + base64.StdEncoding.EncodeToString(key)
}

// writeGatewayYAML 把最小网关配置写入临时文件。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - credential: [string] 写入 upstreams[0].credential 的原始值
//
// 返回说明：
//   - [string] 临时配置文件路径
func writeGatewayYAML(t *testing.T, credential string) string {
	t.Helper()
	content := "server:\n" +
		"  listen: \"127.0.0.1:18080\"\n" +
		"upstreams:\n" +
		"  - name: up1\n" +
		"    target: \"http://127.0.0.1:3000\"\n" +
		"    credential: \"" + credential + "\"\n" +
		"routes:\n" +
		"  - path_prefix: \"/v1/\"\n" +
		"    upstream: up1\n"
	path := filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("写入测试配置文件失败: %v", err)
	}
	return path
}

// sealTestCredential 用测试主密钥环把明文凭据加密成信封密文。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - spec: [string] 密钥环 spec
//   - plain: [string] 明文凭据
//
// 返回说明：
//   - [string] enc:v1: 形式的信封密文
func sealTestCredential(t *testing.T, spec, plain string) string {
	t.Helper()
	kr, err := secretbox.ParseKeyring(spec)
	if err != nil {
		t.Fatalf("解析测试密钥环失败: %v", err)
	}
	sealed, err := kr.Encrypt(plain)
	if err != nil {
		t.Fatalf("加密测试凭据失败: %v", err)
	}
	return sealed
}

// TestLoadEncryptedCredentialDecrypts 验证带信封密文的凭据加载时被解密。
//
// 说明：
//
//	凭据以 enc:v1: 密文落盘（静态数据加密），
//	加载时用 EATC_MASTER_KEY 指定的密钥环还原成明文；
//	转发链路只接触明文，无需感知加密层的存在。
//
// 使用示例：
//
//	go test -run TestLoadEncryptedCredentialDecrypts ./internal/config/
func TestLoadEncryptedCredentialDecrypts(t *testing.T) {
	spec := testMasterSpec(t)
	sealed := sealTestCredential(t, spec, "sk-upstream-secret")

	t.Setenv("EATC_MASTER_KEY", spec)
	// 清空环境变量，避免开发机本机的同名变量干扰测试结果。
	t.Setenv("EATC_UPSTREAM_CREDENTIAL", "")

	cfg, err := Load(writeGatewayYAML(t, sealed))
	if err != nil {
		t.Fatalf("带主密钥加载密文凭据不应报错: %v", err)
	}
	if cfg.Upstreams[0].Credential != "sk-upstream-secret" {
		t.Fatalf("凭据应被解密还原，实际: %q", cfg.Upstreams[0].Credential)
	}
}

// TestLoadEncryptedCredentialViaEnvInjects 验证环境变量注入的密文凭据同样被解密。
//
// 说明：
//
//	EATC_UPSTREAM_CREDENTIAL 注入的值允许是 enc:v1: 信封密文，
//	与 YAML 内嵌密文走同一条解密路径。
//
// 使用示例：
//
//	go test -run TestLoadEncryptedCredentialViaEnvInjects ./internal/config/
func TestLoadEncryptedCredentialViaEnvInjects(t *testing.T) {
	spec := testMasterSpec(t)
	sealed := sealTestCredential(t, spec, "sk-env-injected")

	t.Setenv("EATC_MASTER_KEY", spec)
	t.Setenv("EATC_UPSTREAM_CREDENTIAL", sealed)

	// YAML 里的 credential 占位符有值（会被环境变量覆盖）。
	cfg, err := Load(writeGatewayYAML(t, "placeholder"))
	if err != nil {
		t.Fatalf("加载环境变量注入的密文凭据不应报错: %v", err)
	}
	if cfg.Upstreams[0].Credential != "sk-env-injected" {
		t.Fatalf("注入的密文凭据应被解密，实际: %q",
			cfg.Upstreams[0].Credential)
	}
}

// TestLoadPlainCredentialUnchanged 验证存量明文凭据照常加载。
//
// 说明：
//
//	未启用加密的部署（不设 EATC_MASTER_KEY）行为不变，
//	升级不需要一次性迁移凭据。
//
// 使用示例：
//
//	go test -run TestLoadPlainCredentialUnchanged ./internal/config/
func TestLoadPlainCredentialUnchanged(t *testing.T) {
	t.Setenv("EATC_MASTER_KEY", "")
	t.Setenv("EATC_UPSTREAM_CREDENTIAL", "")

	cfg, err := Load(writeGatewayYAML(t, "sk-legacy-plain"))
	if err != nil {
		t.Fatalf("加载明文凭据不应报错: %v", err)
	}
	if cfg.Upstreams[0].Credential != "sk-legacy-plain" {
		t.Fatalf("明文凭据应原样保留，实际: %q", cfg.Upstreams[0].Credential)
	}
}

// TestLoadEncryptedCredentialWithoutMasterKeyFailsClosed 验证 fail-closed。
//
// 说明：
//
//	带密文前缀却拿不到解密钥匙时直接终止启动——
//	宁可起不来，也不带错凭据转发
//	（错凭据会让每个请求都吃到上游的 401/403）。
//
// 使用示例：
//
//	go test -run TestLoadEncryptedCredentialWithoutMasterKeyFailsClosed ./internal/config/
func TestLoadEncryptedCredentialWithoutMasterKeyFailsClosed(t *testing.T) {
	sealed := sealTestCredential(t, testMasterSpec(t), "sk-upstream-secret")

	// EATC_MASTER_KEY 留空 = 未启用加密（密钥环 nil）。
	t.Setenv("EATC_MASTER_KEY", "")
	t.Setenv("EATC_UPSTREAM_CREDENTIAL", "")

	if _, err := Load(writeGatewayYAML(t, sealed)); err == nil {
		t.Fatal("带密文凭据但未配置 EATC_MASTER_KEY 时应报错（fail-closed）")
	}
}

// TestLoadWithInvalidMasterKeyFails 验证主密钥格式非法时报错。
//
// 说明：
//
//	主密钥写错多半是运维笔误，静默忽略会让带病配置上线。
//
// 使用示例：
//
//	go test -run TestLoadWithInvalidMasterKeyFails ./internal/config/
func TestLoadWithInvalidMasterKeyFails(t *testing.T) {
	t.Setenv("EATC_MASTER_KEY", "broken-spec")
	t.Setenv("EATC_UPSTREAM_CREDENTIAL", "")

	if _, err := Load(writeGatewayYAML(t, "sk-plain")); err == nil {
		t.Fatal("EATC_MASTER_KEY 格式非法时应报错")
	}
}
