package store

// 配置中心（config_revisions / config_deployments / config_change_logs）
// 的集成测试与差异算法单元测试。
//
// 说明：
//
//	集成测试依赖 EATC_TEST_DATABASE_URL，未设置时整体跳过；
//	表结构由 openTestDB 执行迁移脚本创建，保证与仓库中的迁移一致。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/secretbox"
)

// newConfigTestTenant 创建一个用于配置中心测试的企业。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - db: [*DB] 数据库句柄
//   - tag: [string] 标识串，用于区分同一次运行里的不同企业
//
// 返回说明：
//   - [int64] 企业 ID
//
// 说明：
//
//	企业 slug 带纳秒时间戳，避免多次运行互相冲突；
//	测试结束删除企业，配置版本与变更日志会随外键级联一起清理。
func newConfigTestTenant(t *testing.T, db *DB, tag string) int64 {
	t.Helper()
	ctx := context.Background()
	slug := fmt.Sprintf("cfg-test-%s-%d", tag, time.Now().UnixNano())

	tenant, err := db.CreateTenant(ctx, slug, "配置中心测试企业", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.pool.Exec(ctx, "DELETE FROM tenants WHERE id = $1", tenant.ID)
	})
	return tenant.ID
}

// TestConfigRevisionRoundTrip 验证配置版本的创建、读取与列表查询。
func TestConfigRevisionRoundTrip(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tenantID := newConfigTestTenant(t, db, "roundtrip")

	// 创建首个版本。
	rev, err := db.CreateConfigRevision(ctx, tenantID, "quota.tenants",
		json.RawMessage(`{"default":100}`), nil)
	if err != nil {
		t.Fatalf("创建配置版本失败: %v", err)
	}
	if rev.ID <= 0 {
		t.Fatalf("配置版本 ID 异常: %+v", rev)
	}
	if rev.Version != 1 {
		t.Fatalf("首个版本号应为 1，实际 %d", rev.Version)
	}
	if rev.Status != ConfigRevisionStatusDraft {
		t.Fatalf("新版本状态应为 draft，实际 %s", rev.Status)
	}
	if rev.ContentHash == "" {
		t.Fatalf("内容哈希不应为空: %+v", rev)
	}
	if rev.PublishedAt != nil {
		t.Fatalf("未发布的版本不应有发布时间: %+v", rev)
	}

	// 按 ID 读取，内容必须原样落库。
	got, err := db.GetConfigRevision(ctx, rev.ID)
	if err != nil {
		t.Fatalf("查询配置版本失败: %v", err)
	}
	if got.TenantID != tenantID || got.ConfigKey != "quota.tenants" {
		t.Fatalf("配置版本归属错误: %+v", got)
	}
	var content map[string]any
	if err := json.Unmarshal(got.Content, &content); err != nil {
		t.Fatalf("配置内容不是合法 JSON: %v", err)
	}
	if content["default"] != float64(100) {
		t.Fatalf("配置内容落库错误: %s", got.Content)
	}

	// 列表查询：按租户与配置项过滤。
	list, err := db.ListConfigRevisions(ctx, tenantID, "quota.tenants", 10)
	if err != nil {
		t.Fatalf("查询配置版本列表失败: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("期望 1 条配置版本，实际 %d 条", len(list))
	}
	if list[0].ID != rev.ID {
		t.Fatalf("列表返回的版本 ID 不符: %+v", list[0])
	}

	// 不限租户时应能看到全平台数据。
	all, err := db.ListConfigRevisions(ctx, 0, "", 0)
	if err != nil {
		t.Fatalf("查询全平台配置版本列表失败: %v", err)
	}
	found := false
	for _, item := range all {
		if item.ID == rev.ID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("全平台列表应包含新建的配置版本")
	}
}

// TestCreateConfigRevisionDeduplicatesSameContent 验证相同内容命中幂等去重。
//
// 说明：
//
//	content_hash 的用途就是「幂等下发与去重」，
//	重复提交同一份内容不应该把版本号刷高。
func TestCreateConfigRevisionDeduplicatesSameContent(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tenantID := newConfigTestTenant(t, db, "dedup")
	content := json.RawMessage(`{"default":100}`)

	first, err := db.CreateConfigRevision(ctx, tenantID, "quota.tenants",
		content, nil)
	if err != nil {
		t.Fatalf("创建配置版本失败: %v", err)
	}

	second, err := db.CreateConfigRevision(ctx, tenantID, "quota.tenants",
		content, nil)
	if err != nil {
		t.Fatalf("重复创建配置版本失败: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("相同内容应命中去重，期望 ID=%d，实际 %d",
			first.ID, second.ID)
	}
	if second.Version != first.Version {
		t.Fatalf("去重命中时版本号不应变化，期望 %d，实际 %d",
			first.Version, second.Version)
	}

	// 数据库里也只能有一行。
	list, err := db.ListConfigRevisions(ctx, tenantID, "quota.tenants", 10)
	if err != nil {
		t.Fatalf("查询配置版本列表失败: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("期望 1 条配置版本，实际 %d 条", len(list))
	}
}

// TestCreateConfigRevisionIncrementsVersion 验证内容变化时版本号自增。
func TestCreateConfigRevisionIncrementsVersion(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tenantID := newConfigTestTenant(t, db, "version")

	first, err := db.CreateConfigRevision(ctx, tenantID, "policy.default",
		json.RawMessage(`{"allow":true}`), nil)
	if err != nil {
		t.Fatalf("创建首个配置版本失败: %v", err)
	}
	second, err := db.CreateConfigRevision(ctx, tenantID, "policy.default",
		json.RawMessage(`{"allow":false}`), nil)
	if err != nil {
		t.Fatalf("创建第二个配置版本失败: %v", err)
	}
	if second.Version != first.Version+1 {
		t.Fatalf("版本号应自增，期望 %d，实际 %d",
			first.Version+1, second.Version)
	}
	if second.ContentHash == first.ContentHash {
		t.Fatalf("内容不同则哈希必须不同")
	}
}

// TestCreateConfigRevisionRejectsInvalidContent 验证非法 JSON 被拒绝。
func TestCreateConfigRevisionRejectsInvalidContent(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tenantID := newConfigTestTenant(t, db, "invalid")

	_, err := db.CreateConfigRevision(ctx, tenantID, "bad.key",
		json.RawMessage(`{"broken":`), nil)
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("非法内容应返回 ErrInvalidConfig，实际: %v", err)
	}
}

// TestGetConfigRevisionNotFound 验证不存在的版本返回 ErrNotFound。
func TestGetConfigRevisionNotFound(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	_, err := db.GetConfigRevision(ctx, 999999999)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的配置版本应返回 ErrNotFound，实际: %v", err)
	}
}

// TestPublishConfigRevisionWritesDeploymentAndChangeLog 验证发布动作
// 同时落三张表：下发记录、版本状态、变更日志。
func TestPublishConfigRevisionWritesDeploymentAndChangeLog(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tenantID := newConfigTestTenant(t, db, "publish")

	rev, err := db.CreateConfigRevision(ctx, tenantID, "quota.tenants",
		json.RawMessage(`{"default":100}`), nil)
	if err != nil {
		t.Fatalf("创建配置版本失败: %v", err)
	}

	deployment, changeLog, err := db.PublishConfigRevision(ctx, rev.ID,
		"all", nil, "req-test-0001")
	if err != nil {
		t.Fatalf("发布配置版本失败: %v", err)
	}

	// 下发记录：初始状态必须是 pending。
	if deployment.RevisionID != rev.ID || deployment.Target != "all" {
		t.Fatalf("下发记录内容错误: %+v", deployment)
	}
	if deployment.Status != ConfigDeploymentStatusPending {
		t.Fatalf("下发记录初始状态应为 pending，实际 %s", deployment.Status)
	}
	if deployment.TenantID != tenantID {
		t.Fatalf("下发记录租户归属错误: %+v", deployment)
	}

	// 变更日志：首次发布的 from_version 必须是 0。
	if changeLog.TenantID != tenantID || changeLog.ConfigKey != "quota.tenants" {
		t.Fatalf("变更日志归属错误: %+v", changeLog)
	}
	if changeLog.FromVersion != 0 || changeLog.ToVersion != rev.Version {
		t.Fatalf("版本跃迁记录错误: from=%d to=%d",
			changeLog.FromVersion, changeLog.ToVersion)
	}
	if changeLog.RequestID != "req-test-0001" {
		t.Fatalf("请求 ID 未记录: %+v", changeLog)
	}

	// 版本状态应推进为 published。
	published, err := db.GetConfigRevision(ctx, rev.ID)
	if err != nil {
		t.Fatalf("查询配置版本失败: %v", err)
	}
	if published.Status != ConfigRevisionStatusPublished {
		t.Fatalf("发布后状态应为 published，实际 %s", published.Status)
	}
	if published.PublishedAt == nil {
		t.Fatalf("发布后应记录发布时间: %+v", published)
	}
}

// TestPublishConfigRevisionRecordsVersionTransition 验证连续发布时
// 变更日志能记录「从哪个版本跃迁到哪个版本」。
func TestPublishConfigRevisionRecordsVersionTransition(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tenantID := newConfigTestTenant(t, db, "transition")

	first, err := db.CreateConfigRevision(ctx, tenantID, "policy.default",
		json.RawMessage(`{"allow":true,"rpm":100}`), nil)
	if err != nil {
		t.Fatalf("创建首个配置版本失败: %v", err)
	}
	if _, _, err := db.PublishConfigRevision(ctx, first.ID, "all", nil,
		"req-1"); err != nil {
		t.Fatalf("发布首个配置版本失败: %v", err)
	}

	second, err := db.CreateConfigRevision(ctx, tenantID, "policy.default",
		json.RawMessage(`{"allow":false,"rpm":200}`), nil)
	if err != nil {
		t.Fatalf("创建第二个配置版本失败: %v", err)
	}
	_, changeLog, err := db.PublishConfigRevision(ctx, second.ID, "all", nil,
		"req-2")
	if err != nil {
		t.Fatalf("发布第二个配置版本失败: %v", err)
	}
	if changeLog.FromVersion != first.Version ||
		changeLog.ToVersion != second.Version {
		t.Fatalf("版本跃迁记录错误: from=%d to=%d",
			changeLog.FromVersion, changeLog.ToVersion)
	}

	// 差异里应能看出 allow 与 rpm 两个键都变了。
	var diff struct {
		Added   []string `json:"added"`
		Removed []string `json:"removed"`
		Changed []string `json:"changed"`
	}
	if err := json.Unmarshal(changeLog.Diff, &diff); err != nil {
		t.Fatalf("变更差异不是合法 JSON: %v", err)
	}
	if len(diff.Changed) != 2 {
		t.Fatalf("期望 2 个变更键，实际 %v", diff.Changed)
	}
	if len(diff.Added) != 0 || len(diff.Removed) != 0 {
		t.Fatalf("差异不应有增删键: %+v", diff)
	}
}

// TestListConfigDeploymentsIsolatesTenants 验证下发记录按租户隔离。
//
// 说明：
//
//	config_deployments 自身没有 tenant_id，
//	列表必须通过关联 config_revisions 才能过滤租户。
func TestListConfigDeploymentsIsolatesTenants(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tenantA := newConfigTestTenant(t, db, "iso-a")
	tenantB := newConfigTestTenant(t, db, "iso-b")

	rev, err := db.CreateConfigRevision(ctx, tenantA, "quota.tenants",
		json.RawMessage(`{"default":100}`), nil)
	if err != nil {
		t.Fatalf("创建配置版本失败: %v", err)
	}
	if _, _, err := db.PublishConfigRevision(ctx, rev.ID, "all", nil,
		"req-iso"); err != nil {
		t.Fatalf("发布配置版本失败: %v", err)
	}

	// 本租户能看到自己的下发记录。
	mine, err := db.ListConfigDeployments(ctx, tenantA, 0, 50)
	if err != nil {
		t.Fatalf("查询配置下发记录失败: %v", err)
	}
	if len(mine) != 1 {
		t.Fatalf("期望 1 条下发记录，实际 %d 条", len(mine))
	}
	if mine[0].ConfigKey != "quota.tenants" {
		t.Fatalf("下发记录未带出配置项路径: %+v", mine[0])
	}

	// 别的租户看不到。
	others, err := db.ListConfigDeployments(ctx, tenantB, 0, 50)
	if err != nil {
		t.Fatalf("查询配置下发记录失败: %v", err)
	}
	if len(others) != 0 {
		t.Fatalf("其它租户不应看到下发记录，实际 %d 条", len(others))
	}
}

// TestListConfigChangeLogsFiltersByTenant 验证变更日志按租户与配置项过滤。
func TestListConfigChangeLogsFiltersByTenant(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tenantA := newConfigTestTenant(t, db, "log-a")
	tenantB := newConfigTestTenant(t, db, "log-b")

	rev, err := db.CreateConfigRevision(ctx, tenantA, "quota.tenants",
		json.RawMessage(`{"default":100}`), nil)
	if err != nil {
		t.Fatalf("创建配置版本失败: %v", err)
	}
	if _, _, err := db.PublishConfigRevision(ctx, rev.ID, "all", nil,
		"req-log"); err != nil {
		t.Fatalf("发布配置版本失败: %v", err)
	}

	logs, err := db.ListConfigChangeLogs(ctx, tenantA, "quota.tenants", 50)
	if err != nil {
		t.Fatalf("查询配置变更日志失败: %v", err)
	}
	if len(logs) != 1 {
		t.Fatalf("期望 1 条变更日志，实际 %d 条", len(logs))
	}
	if logs[0].TenantID != tenantA {
		t.Fatalf("变更日志租户归属错误: %+v", logs[0])
	}

	others, err := db.ListConfigChangeLogs(ctx, tenantB, "", 50)
	if err != nil {
		t.Fatalf("查询配置变更日志失败: %v", err)
	}
	if len(others) != 0 {
		t.Fatalf("其它租户不应看到变更日志，实际 %d 条", len(others))
	}
}

// TestFinishConfigDeploymentUpdatesStatus 验证下发结果可以被回写。
func TestFinishConfigDeploymentUpdatesStatus(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tenantID := newConfigTestTenant(t, db, "finish")

	rev, err := db.CreateConfigRevision(ctx, tenantID, "quota.tenants",
		json.RawMessage(`{"default":100}`), nil)
	if err != nil {
		t.Fatalf("创建配置版本失败: %v", err)
	}
	deployment, _, err := db.PublishConfigRevision(ctx, rev.ID, "all", nil,
		"req-finish")
	if err != nil {
		t.Fatalf("发布配置版本失败: %v", err)
	}

	finished, err := db.FinishConfigDeployment(ctx, deployment.ID,
		ConfigDeploymentStatusFailed, "网关实例不可用")
	if err != nil {
		t.Fatalf("回写配置下发结果失败: %v", err)
	}
	if finished.Status != ConfigDeploymentStatusFailed {
		t.Fatalf("下发状态应为 failed，实际 %s", finished.Status)
	}
	if finished.ErrorDetail != "网关实例不可用" {
		t.Fatalf("失败原因未记录: %+v", finished)
	}
	if finished.FinishedAt == nil {
		t.Fatalf("回写后应记录结束时间: %+v", finished)
	}
	if finished.TenantID != tenantID {
		t.Fatalf("回写结果未带出租户归属: %+v", finished)
	}

	// 非法状态必须被拒绝。
	if _, err := db.FinishConfigDeployment(ctx, deployment.ID, "unknown",
		""); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("非法状态应返回 ErrInvalidConfig，实际: %v", err)
	}
}

// TestDiffConfigContent 验证差异算法只比较顶层键的增删改。
func TestDiffConfigContent(t *testing.T) {
	oldContent := json.RawMessage(`{"a":1,"b":2,"gone":true}`)
	newContent := json.RawMessage(`{"a":1,"b":3,"added":true}`)

	diff := diffConfigContent(oldContent, newContent)

	var parsed struct {
		Added   []string `json:"added"`
		Removed []string `json:"removed"`
		Changed []string `json:"changed"`
	}
	if err := json.Unmarshal(diff, &parsed); err != nil {
		t.Fatalf("差异不是合法 JSON: %v", err)
	}
	if len(parsed.Added) != 1 || parsed.Added[0] != "added" {
		t.Fatalf("新增键计算错误: %v", parsed.Added)
	}
	if len(parsed.Removed) != 1 || parsed.Removed[0] != "gone" {
		t.Fatalf("移除键计算错误: %v", parsed.Removed)
	}
	if len(parsed.Changed) != 1 || parsed.Changed[0] != "b" {
		t.Fatalf("变更键计算错误: %v", parsed.Changed)
	}
}

// TestDiffConfigContentFirstPublish 验证首次发布的差异是「全部新增」。
func TestDiffConfigContentFirstPublish(t *testing.T) {
	diff := diffConfigContent(nil, json.RawMessage(`{"a":1,"b":2}`))

	var parsed struct {
		Added   []string `json:"added"`
		Removed []string `json:"removed"`
		Changed []string `json:"changed"`
	}
	if err := json.Unmarshal(diff, &parsed); err != nil {
		t.Fatalf("差异不是合法 JSON: %v", err)
	}
	if len(parsed.Added) != 2 {
		t.Fatalf("首次发布应全部记为新增，实际 %v", parsed.Added)
	}
	if len(parsed.Removed) != 0 || len(parsed.Changed) != 0 {
		t.Fatalf("首次发布不应有删除或变更: %+v", parsed)
	}
}

// TestHashConfigContentStable 验证内容哈希稳定且对内容敏感。
//
// 说明：
//
//	哈希是幂等去重的判据，同一份内容必须算出同一个哈希。
func TestHashConfigContentStable(t *testing.T) {
	a := hashConfigContent([]byte(`{"a":1}`))
	b := hashConfigContent([]byte(`{"a":1}`))
	c := hashConfigContent([]byte(`{"a":2}`))

	if a != b {
		t.Fatalf("相同内容哈希应一致")
	}
	if a == c {
		t.Fatalf("不同内容哈希必须不同")
	}
	if len(a) != 64 {
		t.Fatalf("SHA-256 十六进制长度应为 64，实际 %d", len(a))
	}
}

// TestNormalizeConfigLimit 验证列表行数上限的规整规则。
func TestNormalizeConfigLimit(t *testing.T) {
	cases := []struct {
		name  string
		input int
		want  int
	}{
		{name: "非正数回落默认值", input: 0, want: defaultConfigListLimit},
		{name: "负数回落默认值", input: -5, want: defaultConfigListLimit},
		{name: "超上限回落默认值", input: 1000, want: defaultConfigListLimit},
		{name: "合法值原样返回", input: 30, want: 30},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := normalizeConfigLimit(c.input); got != c.want {
				t.Fatalf("期望 %d，实际 %d", c.want, got)
			}
		})
	}
}

// newTestKeyring 构造测试用信封加密密钥环。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - kid: [string] 密钥标识
//
// 返回说明：
//   - [*secretbox.Keyring] 测试密钥环（32 字节密钥固定推导）
func newTestKeyring(t *testing.T, kid string) *secretbox.Keyring {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i*3 + 1)
	}
	kr, err := secretbox.ParseKeyring(
		kid + ":" + base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatalf("构造测试密钥环失败: %v", err)
	}
	return kr
}

// TestConfigContentEnvelopeHelpers 验证配置内容的信封加密辅助函数（无 DB）。
//
// 覆盖的核心不变量：
//   - 密钥环未挂载：原样落库（存量行为不变）；
//   - 密钥环挂载后：落库值是 enc:v1: 密文、读回还原明文；
//   - 存量明文行在挂钥后仍原样透传（向后兼容）；
//   - 未挂钥却读到密文、密文被篡改：一律报错（fail-closed）。
//
// 使用示例：
//
//	go test -run TestConfigContentEnvelopeHelpers ./internal/store/
func TestConfigContentEnvelopeHelpers(t *testing.T) {
	kr := newTestKeyring(t, "helper-test")
	plaintext := []byte(`{"api_key":"sk-eatc-secret"}`)

	// 未启用加密（密钥环 nil）：原样落库。
	stored, err := (&DB{}).encryptConfigContent(plaintext)
	if err != nil {
		t.Fatalf("未启用加密时不应报错: %v", err)
	}
	if string(stored) != string(plaintext) {
		t.Fatalf("未启用加密应原样落库，实际: %s", stored)
	}

	// 启用加密：落库值是信封密文，不暴露明文。
	stored, err = (&DB{keys: kr}).encryptConfigContent(plaintext)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	if string(stored) == string(plaintext) {
		t.Fatal("启用加密后落库值不应等于明文")
	}
	if !strings.HasPrefix(string(stored), "enc:v1:") {
		t.Fatalf("落库值应以 enc:v1: 开头，实际: %s", stored)
	}

	// 读回：还原为明文。
	plain, err := (&DB{keys: kr}).decryptConfigContent(stored)
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	if string(plain) != string(plaintext) {
		t.Fatalf("解密结果应与明文一致，实际: %s", plain)
	}

	// 存量明文行兼容：挂了密钥环也原样透传。
	plain, err = (&DB{keys: kr}).decryptConfigContent(plaintext)
	if err != nil {
		t.Fatalf("明文透传不应报错: %v", err)
	}
	if string(plain) != string(plaintext) {
		t.Fatalf("存量明文应原样返回，实际: %s", plain)
	}

	// fail-closed：未配置密钥环却读到密文 → 报错。
	if _, err := (&DB{}).decryptConfigContent(stored); err == nil {
		t.Fatal("未配置密钥环却读到密文时应报错（fail-closed）")
	}

	// 防篡改：密文段首字符被改动后解密必须报错。
	tampered := []byte(string(stored))
	idx := strings.LastIndex(string(stored), ":")
	if tampered[idx+1] == 'A' {
		tampered[idx+1] = 'B'
	} else {
		tampered[idx+1] = 'A'
	}
	if _, err := (&DB{keys: kr}).decryptConfigContent(tampered); err == nil {
		t.Fatal("密文被篡改后解密应报错")
	}
}

// TestConfigRevisionEncryptedAtRest 验证配置内容信封加密落库与解密读取。
//
// 说明：
//
//	挂载密钥环后：
//	  - 数据库里躺着的 content 是 enc:v1: 密文（静态数据加密）；
//	  - store 返回给调用方的 content 是明文（TLS 负责传输层）；
//	  - 幂等去重仍按明文哈希生效（重复提交返回同一版本）。
//
// 使用示例：
//
//	go test -run TestConfigRevisionEncryptedAtRest ./internal/store/
//	（需设置 EATC_TEST_DATABASE_URL，缺失时跳过）
func TestConfigRevisionEncryptedAtRest(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tenantID := newConfigTestTenant(t, db, "encrypt")
	db.WithSecretKeyring(newTestKeyring(t, "store-test"))

	content := json.RawMessage(`{"api_key":"sk-eatc-secret"}`)
	rev, err := db.CreateConfigRevision(ctx, tenantID, "quota.tenants",
		content, nil)
	if err != nil {
		t.Fatalf("创建配置版本失败: %v", err)
	}

	// 返回给调用方的是明文。
	if string(rev.Content) != string(content) {
		t.Fatalf("store 返回的 content 应为明文，实际: %s", rev.Content)
	}

	// 数据库里躺着的必须是密文（直接查库，绕过解密路径）。
	var raw []byte
	if err := db.pool.QueryRow(ctx,
		"SELECT content FROM config_revisions WHERE id = $1",
		rev.ID).Scan(&raw); err != nil {
		t.Fatalf("查询落库内容失败: %v", err)
	}
	if !strings.HasPrefix(string(raw), "enc:v1:") {
		t.Fatalf("落库内容应为信封密文，实际: %s", raw)
	}
	if strings.Contains(string(raw), "sk-eatc-secret") {
		t.Fatal("落库密文中不得出现明文凭据")
	}

	// 读取路径：解密后与明文一致。
	got, err := db.GetConfigRevision(ctx, rev.ID)
	if err != nil {
		t.Fatalf("读取配置版本失败: %v", err)
	}
	if string(got.Content) != string(content) {
		t.Fatalf("读取解密结果应与明文一致，实际: %s", got.Content)
	}

	// 幂等去重：同一明文重复提交返回同一版本（哈希按明文计算）。
	dup, err := db.CreateConfigRevision(ctx, tenantID, "quota.tenants",
		content, nil)
	if err != nil {
		t.Fatalf("重复创建配置版本失败: %v", err)
	}
	if dup.ID != rev.ID {
		t.Fatalf("同一明文重复提交应命中幂等去重: got id=%d want id=%d",
			dup.ID, rev.ID)
	}
	if dup.Version != rev.Version {
		t.Fatalf("幂等命中不应产生新版本: got v%d want v%d",
			dup.Version, rev.Version)
	}
}
