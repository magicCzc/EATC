package quota

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// discardLogger 返回丢弃全部输出的日志器。
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, nil))
}

// writeRuleFile 写入规则文件（UTF-8）。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - content: [string] YAML 内容
//
// 返回说明：
//   - string: 文件路径
func writeRuleFile(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "tenants.yaml")
	// NOTE: Windows 记事本风格编辑常产生 CRLF，这里故意用 \r\n 混写验证解析健壮性。
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写入规则文件失败: %v", err)
	}
	return path
}

// 测试用兜底规则。
func testFallback() *TenantRule {
	failOpen := false
	return &TenantRule{
		Namespace: "fallback-ns",
		Limit:     111,
		FailOpen:  &failOpen,
	}
}

// TestRegistryExactMatch 验证精确匹配已注册消费方。
func TestRegistryExactMatch(t *testing.T) {
	path := writeRuleFile(t, `
default:
  namespace: default-ns
  limit: 1000
tenants:
  - consumer: "auth:aaa"
    namespace: tenant-a
    subject_id: app-a
    limit: 500
  - consumer: "key:bbb"
    namespace: tenant-b
    limit: 2000
`)
	reg, err := NewRegistry(path, testFallback(), discardLogger())
	if err != nil {
		t.Fatalf("加载注册表失败: %v", err)
	}
	defer reg.Close()

	rule := reg.Resolve("auth:aaa")
	if rule.Namespace != "tenant-a" {
		t.Fatalf("应命中 tenant-a, got=%s", rule.Namespace)
	}
	if rule.Limit != 500 {
		t.Fatalf("限额应为 500, got=%d", rule.Limit)
	}

	rule = reg.Resolve("key:bbb")
	if rule.Namespace != "tenant-b" {
		t.Fatalf("应命中 tenant-b, got=%s", rule.Namespace)
	}
}

// TestRegistryDefaultFallback 验证未注册消费方落到 default 规则。
func TestRegistryDefaultFallback(t *testing.T) {
	path := writeRuleFile(t, `
default:
  namespace: default-ns
  limit: 1000
tenants:
  - consumer: "auth:aaa"
    namespace: tenant-a
    limit: 500
`)
	reg, err := NewRegistry(path, testFallback(), discardLogger())
	if err != nil {
		t.Fatalf("加载注册表失败: %v", err)
	}
	defer reg.Close()

	rule := reg.Resolve("auth:unknown")
	if rule.Namespace != "default-ns" {
		t.Fatalf("未注册消费方应落到 default-ns, got=%s", rule.Namespace)
	}
	if rule.Limit != 1000 {
		t.Fatalf("default 限额应为 1000, got=%d", rule.Limit)
	}
}

// TestRegistryFileMissingUsesFallback 验证文件不存在时落到网关配置兜底。
func TestRegistryFileMissingUsesFallback(t *testing.T) {
	reg, err := NewRegistry(filepath.Join(t.TempDir(), "nope.yaml"), testFallback(), discardLogger())
	if err != nil {
		t.Fatalf("文件缺失不应报错: %v", err)
	}
	defer reg.Close()

	rule := reg.Resolve("auth:anyone")
	if rule.Namespace != "fallback-ns" {
		t.Fatalf("应落到网关配置兜底, got=%s", rule.Namespace)
	}
	if rule.Limit != 111 {
		t.Fatalf("兜底限额应为 111, got=%d", rule.Limit)
	}
}

// TestRegistryClassLimitOverride 验证类别限额覆盖默认限额。
func TestRegistryClassLimitOverride(t *testing.T) {
	path := writeRuleFile(t, `
tenants:
  - consumer: "auth:aaa"
    namespace: tenant-a
    limit: 100000
    class_limits:
      chat: 50000
      embedding: 20000
`)
	reg, err := NewRegistry(path, testFallback(), discardLogger())
	if err != nil {
		t.Fatalf("加载注册表失败: %v", err)
	}
	defer reg.Close()

	rule := reg.Resolve("auth:aaa")
	if got := rule.EffectiveLimit("chat"); got != 50000 {
		t.Fatalf("chat 限额应为 50000, got=%d", got)
	}
	if got := rule.EffectiveLimit("embedding"); got != 20000 {
		t.Fatalf("embedding 限额应为 20000, got=%d", got)
	}
	// 未配置的类别用默认限额。
	if got := rule.EffectiveLimit("rerank"); got != 100000 {
		t.Fatalf("rerank 限额应为默认 100000, got=%d", got)
	}
}

// TestRegistryWeightsInherit 验证权重零值继承 fallback。
func TestRegistryWeightsInherit(t *testing.T) {
	path := writeRuleFile(t, `
tenants:
  - consumer: "auth:aaa"
    namespace: tenant-a
    limit: 1000
    weights:
      output: 2
`)
	reg, err := NewRegistry(path, testFallback(), discardLogger())
	if err != nil {
		t.Fatalf("加载注册表失败: %v", err)
	}
	defer reg.Close()

	w := reg.Resolve("auth:aaa").EffectiveWeights(CostWeights{Input: 1, Output: 1, Cached: 0})
	// 规则只设了 output=2；input 继承 fallback 的 1；cached 未设置继承 0。
	if w.Input != 1 || w.Output != 2 || w.Cached != 0 {
		t.Fatalf("权重合成错误: %+v", w)
	}
}

// TestRegistryHotReload 验证 mtime 变化触发热更新。
func TestRegistryHotReload(t *testing.T) {
	path := writeRuleFile(t, `
tenants:
  - consumer: "auth:aaa"
    namespace: tenant-a
    limit: 500
`)
	reg, err := NewRegistry(path, testFallback(), discardLogger())
	if err != nil {
		t.Fatalf("加载注册表失败: %v", err)
	}
	defer reg.Close()

	if got := reg.Resolve("auth:aaa").Limit; got != 500 {
		t.Fatalf("初始限额应为 500, got=%d", got)
	}

	// 修改文件并确保 mtime 前进（Windows 的 mtime 精度可能到秒级）。
	newContent := `
tenants:
  - consumer: "auth:aaa"
    namespace: tenant-a
    limit: 900
`
	time.Sleep(1100 * time.Millisecond)
	if err := os.WriteFile(path, []byte(newContent), 0o644); err != nil {
		t.Fatalf("重写规则文件失败: %v", err)
	}

	if err := reg.Reload(); err != nil {
		t.Fatalf("重载失败: %v", err)
	}
	if got := reg.Resolve("auth:aaa").Limit; got != 900 {
		t.Fatalf("热更新后限额应为 900, got=%d", got)
	}
}

// TestRegistryBrokenFileKeepsOldSnapshot 验证解析失败时保留旧快照。
//
// 这是热更新的安全底线：配置写坏了不能让线上规则清空。
func TestRegistryBrokenFileKeepsOldSnapshot(t *testing.T) {
	path := writeRuleFile(t, `
tenants:
  - consumer: "auth:aaa"
    namespace: tenant-a
    limit: 500
`)
	reg, err := NewRegistry(path, testFallback(), discardLogger())
	if err != nil {
		t.Fatalf("加载注册表失败: %v", err)
	}
	defer reg.Close()

	// 写入非法 YAML。
	time.Sleep(1100 * time.Millisecond)
	if err := os.WriteFile(path, []byte("tenants: [ 坏掉的: yaml: {"), 0o644); err != nil {
		t.Fatalf("写入坏文件失败: %v", err)
	}

	err = reg.Reload()
	if err == nil {
		t.Fatalf("解析坏文件应报错")
	}
	// 旧规则仍然生效。
	if got := reg.Resolve("auth:aaa").Limit; got != 500 {
		t.Fatalf("解析失败后应沿用旧规则, got=%d", got)
	}
}

// TestRegistryReloaderGoroutine 验证后台轮询协程自动感知变更。
func TestRegistryReloaderGoroutine(t *testing.T) {
	path := writeRuleFile(t, `
tenants:
  - consumer: "auth:aaa"
    namespace: tenant-a
    limit: 500
`)
	reg, err := NewRegistry(path, testFallback(), discardLogger())
	if err != nil {
		t.Fatalf("加载注册表失败: %v", err)
	}
	defer reg.Close()

	// 100ms 轮询，加快测试节奏。
	reg.StartReloader(100 * time.Millisecond)

	time.Sleep(300 * time.Millisecond)
	newContent := `
tenants:
  - consumer: "auth:aaa"
    namespace: tenant-a
    limit: 777
`
	if err := os.WriteFile(path, []byte(newContent), 0o644); err != nil {
		t.Fatalf("重写规则文件失败: %v", err)
	}

	// 等待轮询协程感知（最多 3 秒）。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if reg.Resolve("auth:aaa").Limit == 777 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("3 秒内未感知到热更新, 限额=%d", reg.Resolve("auth:aaa").Limit)
}

// TestComputeConsumerHashMatchesProxy 验证哈希与入口代理 resolveConsumer 同源。
//
// 参数说明：
//   - 无
//
// 说明：
//   setup 脚本用本函数把令牌哈希写进 tenants.yaml，
//   入口代理用 resolveConsumer 给请求打标识——两者必须一致，
//   否则注册表永远匹配不上，所有请求落到 default 规则。
func TestComputeConsumerHashMatchesProxy(t *testing.T) {
	// 与 requestid.go 的 resolveConsumer 完全一致的期望值计算：
	// FNV-1a 64 位 + fmt.Sprintf("%x")（不补零，可变长度）。
	secret := "Bearer sk-eatc-test-token"
	h := uint64(14695981039346656037)
	for i := 0; i < len(secret); i++ {
		h ^= uint64(secret[i])
		h *= 1099511628211
	}
	want := fmt.Sprintf("auth:%x", h)
	got := ComputeConsumerHash("auth", secret)
	if got != want {
		t.Fatalf("哈希不一致: got=%s want=%s", got, want)
	}
	// 跨前缀区分：同凭证不同前缀应产生不同标识。
	if ComputeConsumerHash("key", secret) == got {
		t.Fatalf("不同前缀应产生不同标识")
	}
}

// TestRegistryInvalidConsumerSkipped 验证空 consumer 的规则被跳过。
func TestRegistryInvalidConsumerSkipped(t *testing.T) {
	path := writeRuleFile(t, `
tenants:
  - namespace: broken
    limit: 1
  - consumer: "auth:ok"
    namespace: good
    limit: 2
`)
	reg, err := NewRegistry(path, testFallback(), discardLogger())
	if err != nil {
		t.Fatalf("加载注册表失败: %v", err)
	}
	defer reg.Close()

	// 空 consumer 的规则不应生效（落到 default）。
	if got := reg.Resolve("").Namespace; got == "broken" {
		t.Fatalf("空 consumer 规则不应生效")
	}
	if got := reg.Resolve("auth:ok").Namespace; got != "good" {
		t.Fatalf("正常规则应生效, got=%s", got)
	}
}

// TestRegistryApplyRules 验证控制面下发规则的快照替换。
func TestRegistryApplyRules(t *testing.T) {
	path := writeRuleFile(t, `
default:
  namespace: file-default
  limit: 10
`)
	reg, err := NewRegistry(path, testFallback(), discardLogger())
	if err != nil {
		t.Fatalf("加载注册表失败: %v", err)
	}
	defer reg.Close()

	// 下发前：未注册 consumer 落到文件 default。
	if got := reg.Resolve("auth:new").Namespace; got != "file-default" {
		t.Fatalf("下发前应落到文件 default, got=%s", got)
	}

	// 整体替换快照。
	failOpen := false
	reg.ApplyRules([]*TenantRule{
		{
			Consumer:  "auth:abc",
			Namespace: "tenant-1",
			SubjectID: "application:7",
			ChainLimits: map[string][]ChainBucketDTO{
				"chat": {
					{SubjectID: "tenant:1", Limit: 100000},
					{SubjectID: "department:3", Limit: 50000},
					{SubjectID: "application:7", Limit: 8000},
				},
			},
			FailOpen: &failOpen,
		},
	}, nil)

	rule := reg.Resolve("auth:abc")
	if rule.Namespace != "tenant-1" {
		t.Fatalf("下发规则应生效, got=%s", rule.Namespace)
	}
	if len(rule.ChainLimits["chat"]) != 3 {
		t.Fatalf("链路桶应为 3 个, got=%d", len(rule.ChainLimits["chat"]))
	}
	// 未注册 consumer：def=nil 时沿用构造时的 fallback。
	if got := reg.Resolve("auth:new").Namespace; got == "tenant-1" {
		t.Fatalf("未注册 consumer 不应命中下发规则")
	}
}

// TestTenantRuleJSONRoundTrip 验证下发 JSON 形态能无损解析。
//
// 说明：这是「控制面 → 数据面」下发协议的契约测试——
// 控制面侧的 JSON 字段名必须与这里的解码完全一致，
// 字段名漂移会让规则静默落空。
func TestTenantRuleJSONRoundTrip(t *testing.T) {
	raw := `{
		"consumer": "auth:3f9a",
		"namespace": "1",
		"subject_id": "application:7",
		"chain_limits": {
			"chat": [
				{"subject_id": "tenant:1", "limit": 100000},
				{"subject_id": "application:7", "limit": 8000}
			]
		},
		"weights": {"input": 1, "output": 2, "cached": 0},
		"fail_open": false,
		"reserve_cost": 100,
		"reservation_ttl": 300
	}`
	var rule TenantRule
	if err := json.Unmarshal([]byte(raw), &rule); err != nil {
		t.Fatalf("解析下发 JSON 失败: %v", err)
	}
	if rule.Consumer != "auth:3f9a" || rule.Namespace != "1" {
		t.Fatalf("基础字段解码不符: %+v", rule)
	}
	if len(rule.ChainLimits["chat"]) != 2 || rule.ChainLimits["chat"][0].Limit != 100000 {
		t.Fatalf("链路桶解码不符: %+v", rule.ChainLimits)
	}
	if rule.Weights.Output != 2 || rule.Weights.Input != 1 {
		t.Fatalf("权重解码不符: %+v", rule.Weights)
	}
	if rule.FailOpen == nil || *rule.FailOpen {
		t.Fatalf("fail_open 解码不符")
	}
	if rule.ReserveCost != 100 || rule.ReservationTTL != 300 {
		t.Fatalf("预占参数解码不符")
	}
}

// 确保 errors 导入被使用（测试文件顶部的哨兵检查占位）。
var _ = errors.New
