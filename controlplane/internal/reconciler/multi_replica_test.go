// 本文件验证多副本并发调度的端到端行为。
//
// 场景：
//
//	两个控制面副本同时运行对账调度器，
//	指向同一条已到期的调度规则，
//	验证「外部账单只被下载一次」。
//
// 为什么用真实 HTTP 服务器计数：
//
//	「账单被重复下载」是这个能力要解决的核心问题，
//	而计数点必须落在真正的下载动作上——
//	只验证数据库状态的话，
//	两副本各写一次、靠唯一索引「看起来正确」，
//	但账单其实已经被拉了两遍。
//
// 依赖：
//
//	需要 EATC_TEST_DATABASE_URL；未设置时自动跳过。
package reconciler

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// TestScheduler_多副本只下载一次账单 验证端到端的互斥效果。
//
// 说明：
//
//	这是本能力的最终验收断言：
//	两个副本同时跑一轮调度，
//	外部账单的下载次数必须是 1，而不是 2。
func TestScheduler_多副本只下载一次账单(t *testing.T) {
	db := openTestPool(t)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 外部账单服务器：记录被下载了几次。
	var downloadCount int32
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&downloadCount, 1)
			_, _ = w.Write([]byte("model,request_id\n"))
		}))
	defer server.Close()

	// 建一条已到期的规则。
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	tenant, err := db.CreateTenant(ctx, "multirep-"+suffix,
		"多副本调度测试企业", "用于验证多副本互斥")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	due := time.Now().Add(-time.Hour)
	rule := &store.ReconciliationSchedule{
		TenantID:         tenant.ID,
		Name:             "多副本互斥测试规则",
		PeriodOffsetDays: 0,
		DayOfMonth:       1,
		RunHour:          3,
		BillSourceURL:    server.URL,
		SourceName:       "测试源",
		Currency:         "CNY",
		Enabled:          true,
		NextRunAt:        &due,
	}
	ruleID, err := db.CreateReconciliationSchedule(ctx, rule)
	if err != nil {
		t.Fatalf("创建调度规则失败: %v", err)
	}
	t.Cleanup(func() {
		_ = db.DeleteReconciliationSchedule(ctx, ruleID)
	})

	// 起两个副本，同一轮里并发触发调度。
	first := NewScheduler(db, log, time.Hour)
	second := NewScheduler(db, log, time.Hour)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		first.runOnce(ctx)
	}()
	go func() {
		defer wg.Done()
		second.runOnce(ctx)
	}()
	wg.Wait()

	// 核心断言：账单只被下载一次。
	got := atomic.LoadInt32(&downloadCount)
	if got != 1 {
		t.Fatalf("外部账单下载次数 = %d，期望恰好 1 次（多副本重复执行）", got)
	}
}

// TestScheduler_非领导者跳过整轮 验证非 leader 副本不碰外部账单。
func TestScheduler_非领导者跳过整轮(t *testing.T) {
	db := openTestPool(t)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	var downloadCount int32
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&downloadCount, 1)
			_, _ = w.Write([]byte("model,request_id\n"))
		}))
	defer server.Close()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	tenant, err := db.CreateTenant(ctx, "follower-"+suffix,
		"非领导者测试企业", "用于验证非 leader 副本跳过")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	due := time.Now().Add(-time.Hour)
	rule := &store.ReconciliationSchedule{
		TenantID:         tenant.ID,
		Name:             "非领导者跳过测试规则",
		PeriodOffsetDays: 0,
		DayOfMonth:       1,
		RunHour:          3,
		BillSourceURL:    server.URL,
		SourceName:       "测试源",
		Currency:         "CNY",
		Enabled:          true,
		NextRunAt:        &due,
	}
	ruleID, err := db.CreateReconciliationSchedule(ctx, rule)
	if err != nil {
		t.Fatalf("创建调度规则失败: %v", err)
	}
	t.Cleanup(func() {
		_ = db.DeleteReconciliationSchedule(ctx, ruleID)
	})

	// 先让一个副本占住领导者锁。
	holder := NewScheduler(db, log, time.Hour)
	if _, err := holder.elector.TryAcquire(ctx); err != nil {
		t.Fatalf("抢占领导者锁失败: %v", err)
	}
	t.Cleanup(func() {
		_ = holder.elector.Release(ctx)
		holder.elector.Close()
	})

	// 此时 follower 副本应当整轮跳过，账单一次都不下载。
	follower := NewScheduler(db, log, time.Hour)
	follower.runOnce(ctx)

	if got := atomic.LoadInt32(&downloadCount); got != 0 {
		t.Fatalf("非领导者副本下载了账单 %d 次，期望 0 次", got)
	}
}
