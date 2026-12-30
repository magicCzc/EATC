// 本文件是对账调度乐观锁的集成测试。
//
// 覆盖目标：
//  1. 条件推进成功时返回 true，且 next_run_at 被正确写入；
//  2. 条件推进失败时返回 false，且不覆盖已有值——
//     这是「同一条规则不会被执行两次」的关键保证；
//  3. 回写执行结果不影响 next_run_at——
//     保证「先推进、后回写」的两段式写入不会互相覆盖。
//
// 依赖：
//
//	需要 EATC_TEST_DATABASE_URL；未设置时自动跳过。
package store

import (
	"context"
	"strconv"
	"testing"
	"time"
)

// TestAdvanceReconciliationSchedule_首次推进成功 验证乐观锁推进的正常路径。
//
// 使用示例：
//
//	expected := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
//	next := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
//	advanced, err := db.AdvanceReconciliationSchedule(ctx, id, &expected, &next, &now, "running", "")
func TestAdvanceReconciliationSchedule_首次推进成功(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	rule := seedSchedule(t, db)

	expected := *rule.NextRunAt
	next := expected.AddDate(0, 1, 0)
	now := expected

	advanced, err := db.AdvanceReconciliationSchedule(
		ctx, rule.ID, &expected, &next, &now, "running", "")
	if err != nil {
		t.Fatalf("推进调度规则失败: %v", err)
	}
	if !advanced {
		t.Fatal("首次推进应成功返回 true")
	}

	got, err := db.GetReconciliationSchedule(ctx, rule.ID)
	if err != nil {
		t.Fatalf("查询调度规则失败: %v", err)
	}
	if got.NextRunAt == nil || !got.NextRunAt.Equal(next) {
		t.Fatalf("next_run_at = %v，期望 %v", got.NextRunAt, next)
	}
	if got.LastStatus != "running" {
		t.Fatalf("last_status = %q，期望 %q", got.LastStatus, "running")
	}
}

// TestAdvanceReconciliationSchedule_重复推进被拒 验证乐观锁拦住了第二次推进。
//
// 说明：
//
//	这正是「多副本不会重复执行同一条规则」的核心断言。
func TestAdvanceReconciliationSchedule_重复推进被拒(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	rule := seedSchedule(t, db)

	expected := *rule.NextRunAt
	next := expected.AddDate(0, 1, 0)
	now := expected

	// 第一个执行者推进成功。
	advanced, err := db.AdvanceReconciliationSchedule(
		ctx, rule.ID, &expected, &next, &now, "running", "")
	if err != nil {
		t.Fatalf("首次推进失败: %v", err)
	}
	if !advanced {
		t.Fatal("首次推进应成功")
	}

	// 第二个执行者拿着同样的旧值来推进，必须失败。
	otherNext := expected.AddDate(0, 2, 0)
	advanced, err = db.AdvanceReconciliationSchedule(
		ctx, rule.ID, &expected, &otherNext, &now, "running", "")
	if err != nil {
		t.Fatalf("重复推进不应报错: %v", err)
	}
	if advanced {
		t.Fatal("重复推进应返回 false（乐观锁生效）")
	}

	// 关键：值不能被第二个执行者覆盖。
	got, err := db.GetReconciliationSchedule(ctx, rule.ID)
	if err != nil {
		t.Fatalf("查询调度规则失败: %v", err)
	}
	if got.NextRunAt == nil || !got.NextRunAt.Equal(next) {
		t.Fatalf("next_run_at = %v，期望保持为 %v（未被覆盖）", got.NextRunAt, next)
	}
}

// TestAdvanceReconciliationSchedule_并发只有一个成功 验证并发场景下只有一个执行者拿到推进权。
//
// 说明：
//
//	这模拟「两个副本在同一时刻都看到规则到期」的真实竞态。
func TestAdvanceReconciliationSchedule_并发只有一个成功(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	rule := seedSchedule(t, db)
	expected := *rule.NextRunAt
	now := expected

	// 启动两个并发推进者，用同一条规则、同一份旧值。
	const workers = 2
	results := make(chan bool, workers)
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		go func(offset int) {
			next := expected.AddDate(0, 1+offset, 0)
			advanced, err := db.AdvanceReconciliationSchedule(
				ctx, rule.ID, &expected, &next, &now, "running", "")
			if err != nil {
				errs <- err
				return
			}
			results <- advanced
		}(i)
	}

	successCount := 0
	for i := 0; i < workers; i++ {
		select {
		case err := <-errs:
			t.Fatalf("并发推进报错: %v", err)
		case ok := <-results:
			if ok {
				successCount++
			}
		case <-time.After(10 * time.Second):
			t.Fatal("并发推进超时")
		}
	}

	if successCount != 1 {
		t.Fatalf("成功推进的执行者数量 = %d，期望恰好 1 个", successCount)
	}
}

// TestUpdateReconciliationScheduleResult_不影响下次运行时间 验证两段式写入互不干扰。
func TestUpdateReconciliationScheduleResult_不影响下次运行时间(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	rule := seedSchedule(t, db)

	expected := *rule.NextRunAt
	next := expected.AddDate(0, 1, 0)
	now := expected

	advanced, err := db.AdvanceReconciliationSchedule(
		ctx, rule.ID, &expected, &next, &now, "running", "")
	if err != nil || !advanced {
		t.Fatalf("推进失败: advanced=%v err=%v", advanced, err)
	}

	// 回写最终结果，不应动 next_run_at。
	finished := now.Add(time.Minute)
	if err := db.UpdateReconciliationScheduleResult(
		ctx, rule.ID, &finished, "success", ""); err != nil {
		t.Fatalf("回写执行结果失败: %v", err)
	}

	got, err := db.GetReconciliationSchedule(ctx, rule.ID)
	if err != nil {
		t.Fatalf("查询调度规则失败: %v", err)
	}
	if got.NextRunAt == nil || !got.NextRunAt.Equal(next) {
		t.Fatalf("next_run_at = %v，期望保持为 %v", got.NextRunAt, next)
	}
	if got.LastStatus != "success" {
		t.Fatalf("last_status = %q，期望 %q", got.LastStatus, "success")
	}
	if got.LastRunAt == nil || !got.LastRunAt.Equal(finished) {
		t.Fatalf("last_run_at = %v，期望 %v", got.LastRunAt, finished)
	}
}

// TestUpdateReconciliationScheduleSettings_不改写执行结果 验证管理端编辑不会抹掉执行结果。
//
// 说明：
//
//	这是「读-改-写」竞争的回归测试：
//	管理端编辑规则时若把读到的 last_status 一并写回，
//	调度器刚写入的执行结果会被覆盖成陈旧值。
func TestUpdateReconciliationScheduleSettings_不改写执行结果(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	rule := seedSchedule(t, db)

	// 先模拟调度器写入执行结果。
	expected := *rule.NextRunAt
	next := expected.AddDate(0, 1, 0)
	now := expected
	if _, err := db.AdvanceReconciliationSchedule(
		ctx, rule.ID, &expected, &next, &now, "running", ""); err != nil {
		t.Fatalf("推进失败: %v", err)
	}
	if err := db.UpdateReconciliationScheduleResult(
		ctx, rule.ID, &now, "success", ""); err != nil {
		t.Fatalf("回写执行结果失败: %v", err)
	}

	// 管理端编辑规则：只改配置，不应动执行结果。
	edited := *rule
	edited.Name = "改过的名字"
	edited.NextRunAt = &next
	if err := db.UpdateReconciliationScheduleSettings(ctx, &edited); err != nil {
		t.Fatalf("更新配置失败: %v", err)
	}

	got, err := db.GetReconciliationSchedule(ctx, rule.ID)
	if err != nil {
		t.Fatalf("查询调度规则失败: %v", err)
	}
	if got.Name != "改过的名字" {
		t.Fatalf("name = %q，期望 %q", got.Name, "改过的名字")
	}
	if got.LastStatus != "success" {
		t.Fatalf("last_status = %q，期望保持 %q（不应被管理端抹掉）",
			got.LastStatus, "success")
	}
}

// seedSchedule 插入一条用于测试的调度规则。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - db: [*DB] 数据库句柄
//
// 返回说明：
//   - [*ReconciliationSchedule] 插入后的规则（含数据库生成的 ID）
func seedSchedule(t *testing.T, db *DB) *ReconciliationSchedule {
	t.Helper()
	ctx := context.Background()

	// 调度规则带租户外键，必须先建一个真实租户。
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	tenant, err := db.CreateTenant(ctx, "schedlock-"+suffix,
		"调度乐观锁测试企业", "用于对账调度乐观锁测试")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}

	next := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rule := &ReconciliationSchedule{
		TenantID:         tenant.ID,
		Name:             "乐观锁测试规则",
		PeriodOffsetDays: 0,
		DayOfMonth:       1,
		RunHour:          3,
		SourceName:       "测试源",
		Currency:         "CNY",
		Enabled:          true,
		NextRunAt:        &next,
	}
	id, err := db.CreateReconciliationSchedule(ctx, rule)
	if err != nil {
		t.Fatalf("创建调度规则失败: %v", err)
	}
	rule.ID = id
	t.Cleanup(func() {
		_ = db.DeleteReconciliationSchedule(ctx, rule.ID)
	})
	return rule
}
