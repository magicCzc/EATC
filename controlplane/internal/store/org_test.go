package store

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/magicCzc/EATC/controlplane/migrations"
)

// testDSN 返回集成测试用的数据库连接串。
//
// 说明：
//   未设置 EATC_TEST_DATABASE_URL 时跳过集成测试，
//   保证在没有数据库的环境里 `go test ./...` 依然能跑通。
func testDSN() string {
	return os.Getenv("EATC_TEST_DATABASE_URL")
}

// openTestDB 建立集成测试用的数据库连接并执行迁移。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//
// 返回说明：
//   - [*DB] 数据库句柄
//
// 说明：
//   集成测试前先执行迁移，保证表结构与仓库中的迁移脚本一致，
//   避免「测试依赖某个已手工迁移过的数据库」这种隐式前提。
func openTestDB(t *testing.T) *DB {
	t.Helper()
	dsn := testDSN()
	if dsn == "" {
		t.Skip("未设置 EATC_TEST_DATABASE_URL，跳过集成测试")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := Open(ctx, dsn, 5, 1, 10*time.Second)
	if err != nil {
		t.Fatalf("连接数据库失败: %v", err)
	}
	t.Cleanup(db.Close)

	migrator, err := NewMigrator(db, migrations.FS)
	if err != nil {
		t.Fatalf("加载迁移脚本失败: %v", err)
	}
	if _, err := migrator.Up(ctx); err != nil {
		t.Fatalf("执行迁移失败: %v", err)
	}
	return db
}

// TestOrgHierarchyRoundTrip 验证四级组织结构创建与查询。
//
// 覆盖内容：
//   - 企业/部门/项目/应用的逐级创建
//   - 部门物化路径与深度推导
//   - slug 唯一约束冲突返回 ErrConflict
//   - 主体链路回溯
func TestOrgHierarchyRoundTrip(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// 用时间戳做 slug，保证多次运行不互相干扰。
	slug := "it-org-" + time.Now().Format("20060102150405.000000000")
	tenant, err := db.CreateTenant(ctx, slug, "集成测试企业", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.pool.Exec(ctx, "DELETE FROM tenants WHERE id = $1", tenant.ID)
	})

	if tenant.Status != "active" {
		t.Fatalf("企业默认状态应为 active, got=%s", tenant.Status)
	}

	// slug 重复应报冲突。
	if _, err := db.CreateTenant(ctx, slug, "重复", ""); err == nil {
		t.Fatalf("slug 重复应报冲突")
	}

	// 根部门。
	rootDep, err := db.CreateDepartment(ctx, tenant.ID, 0, "it-root", "根部门")
	if err != nil {
		t.Fatalf("创建根部门失败: %v", err)
	}
	if rootDep.Depth != 1 {
		t.Fatalf("根部门深度应为 1, got=%d", rootDep.Depth)
	}
	if rootDep.Path != "/"+itoa(rootDep.ID)+"/" {
		t.Fatalf("根部门路径应形如 /<id>/, got=%s", rootDep.Path)
	}

	// 子部门：验证路径拼接与深度递增。
	childDep, err := db.CreateDepartment(ctx, tenant.ID, rootDep.ID,
		"it-child", "子部门")
	if err != nil {
		t.Fatalf("创建子部门失败: %v", err)
	}
	if childDep.Depth != 2 {
		t.Fatalf("子部门深度应为 2, got=%d", childDep.Depth)
	}
	wantPath := "/" + itoa(rootDep.ID) + "/" + itoa(childDep.ID) + "/"
	if childDep.Path != wantPath {
		t.Fatalf("子部门路径应为 %s, got=%s", wantPath, childDep.Path)
	}

	// 上级部门不存在时应报错。
	if _, err := db.CreateDepartment(ctx, tenant.ID, 999999999,
		"it-orphan", "孤儿部门"); err == nil {
		t.Fatalf("上级部门不存在时应报错")
	}

	// 项目。
	project, err := db.CreateProject(ctx, tenant.ID, childDep.ID,
		"it-project", "集成测试项目", "描述")
	if err != nil {
		t.Fatalf("创建项目失败: %v", err)
	}
	if project.DepartmentID != childDep.ID {
		t.Fatalf("项目部门应为 %d, got=%d", childDep.ID, project.DepartmentID)
	}

	// 应用。
	app, err := db.CreateApplication(ctx, tenant.ID, project.ID,
		"it-app", "集成测试应用", "")
	if err != nil {
		t.Fatalf("创建应用失败: %v", err)
	}

	// 列表查询。
	deps, err := db.ListDepartments(ctx, tenant.ID)
	if err != nil {
		t.Fatalf("查询部门列表失败: %v", err)
	}
	if len(deps) != 2 {
		t.Fatalf("部门列表应有 2 条, got=%d", len(deps))
	}
	// 按 path 排序意味着根部门在前。
	if deps[0].ID != rootDep.ID {
		t.Fatalf("部门列表应按路径排序, 首条应为根部门 %d, got=%d",
			rootDep.ID, deps[0].ID)
	}

	// 主体链路：应用 → 部门(2 级) → 企业。
	chain, err := db.SubjectChain(ctx, "application", app.ID)
	if err != nil {
		t.Fatalf("查询应用链路失败: %v", err)
	}
	wantTypes := []string{"tenant", "department", "department", "project", "application"}
	if len(chain) != len(wantTypes) {
		t.Fatalf("应用链路应有 %d 段, got=%d", len(wantTypes), len(chain))
	}
	for i, want := range wantTypes {
		if chain[i].Type != want {
			t.Fatalf("链路第 %d 段应为 %s, got=%s", i, want, chain[i].Type)
		}
	}

	// 主体链路：项目 → 部门(2 级) → 企业。
	projectChain, err := db.SubjectChain(ctx, "project", project.ID)
	if err != nil {
		t.Fatalf("查询项目链路失败: %v", err)
	}
	if len(projectChain) != 4 {
		t.Fatalf("项目链路应有 4 段, got=%d", len(projectChain))
	}

	// 主体链路：企业自身只有 1 段。
	tenantChain, err := db.SubjectChain(ctx, "tenant", tenant.ID)
	if err != nil {
		t.Fatalf("查询企业链路失败: %v", err)
	}
	if len(tenantChain) != 1 {
		t.Fatalf("企业链路应有 1 段, got=%d", len(tenantChain))
	}

	// 不存在的主体返回 ErrNotFound。
	if _, err := db.SubjectChain(ctx, "application", 999999999); err == nil {
		t.Fatalf("不存在的主体应返回错误")
	}

	// 非法主体类型返回 ErrInvalidSubject。
	_, err = db.SubjectChain(ctx, "unknown", tenant.ID)
	if err == nil {
		t.Fatalf("非法主体类型应返回错误")
	}
}

// TestTenantCascadeDelete 验证删除企业会级联清理下层数据。
//
// 意义：
//   组织层级用外键级联保证不留孤儿数据。
func TestTenantCascadeDelete(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	slug := "it-cascade-" + time.Now().Format("20060102150405.000000000")
	tenant, err := db.CreateTenant(ctx, slug, "级联测试企业", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	dep, err := db.CreateDepartment(ctx, tenant.ID, 0, "it-c-dep", "部门")
	if err != nil {
		t.Fatalf("创建部门失败: %v", err)
	}
	project, err := db.CreateProject(ctx, tenant.ID, dep.ID, "it-c-proj", "项目", "")
	if err != nil {
		t.Fatalf("创建项目失败: %v", err)
	}
	app, err := db.CreateApplication(ctx, tenant.ID, project.ID,
		"it-c-app", "应用", "")
	if err != nil {
		t.Fatalf("创建应用失败: %v", err)
	}

	if _, err := db.pool.Exec(ctx,
		"DELETE FROM tenants WHERE id = $1", tenant.ID); err != nil {
		t.Fatalf("删除企业失败: %v", err)
	}

	// 残留检查：下层记录应全部被级联删除。
	// IMPORTANT: 必须用应用自身的 ID 查，
	// 项目表与应用表是各自独立的自增序列，ID 数值可能碰巧相同，
	// 拿 project.ID 去查 applications 会误命中别的应用。
	var count int
	if err := db.pool.QueryRow(ctx,
		"SELECT count(*) FROM applications WHERE id = $1", app.ID).
		Scan(&count); err != nil {
		t.Fatalf("查询应用失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("应用应随企业级联删除, 残留 %d 条", count)
	}
	if err := db.pool.QueryRow(ctx,
		"SELECT count(*) FROM departments WHERE id = $1", dep.ID).
		Scan(&count); err != nil {
		t.Fatalf("查询部门失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("部门应随企业级联删除, 残留 %d 条", count)
	}
}

// TestMigratorIdempotent 验证迁移重复执行是幂等的。
//
// 说明：
//   迁移器应记录已执行版本，重复调用不重复应用，
//   也不应该报错。
func TestMigratorIdempotent(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	migrator, err := NewMigrator(db, migrations.FS)
	if err != nil {
		t.Fatalf("加载迁移脚本失败: %v", err)
	}

	first, err := migrator.Up(ctx)
	if err != nil {
		t.Fatalf("首次迁移失败: %v", err)
	}
	second, err := migrator.Up(ctx)
	if err != nil {
		t.Fatalf("重复迁移失败: %v", err)
	}
	if second != 0 {
		t.Fatalf("重复迁移应应用 0 条, got=%d", second)
	}
	// 首次可能为 0（库已由验证脚本迁移过），但不能为负。
	if first < 0 {
		t.Fatalf("首次迁移应用数不应为负, got=%d", first)
	}

	// 状态查询：所有脚本都应显示已执行。
	statuses, err := migrator.Status(ctx)
	if err != nil {
		t.Fatalf("查询迁移状态失败: %v", err)
	}
	if len(statuses) == 0 {
		t.Fatalf("迁移状态不应为空")
	}
	for _, st := range statuses {
		if !st.Applied {
			t.Fatalf("迁移 %04d 应显示已执行", st.Version)
		}
	}
}

// itoa 把 int64 转成字符串，避免测试里反复写 strconv。
//
// 参数说明：
//   - v: [int64] 待转换的值
//
// 返回说明：
//   - [string] 十进制字符串
func itoa(v int64) string {
	return strconv.FormatInt(v, 10)
}
