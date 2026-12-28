// 本文件是对账调度器的单元测试。
//
// 重点覆盖两类逻辑：
//   1. 账期与触发时间的计算——算错就会「对错账期」，
//      这类错误在生产里要等一个月才暴露，代价极高；
//   2. 取不到外部账单时的降级行为——必须标记待对账，
//      绝不代造账单（自对账没有意义）。
package reconciler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// TestResolveSchedulePeriod_默认对账上个月 验证默认账期是「上个月」。
//
// 说明：
//
//	2026-12-25 触发时，默认应核对 2026-11-01 ~ 2026-12-01。
func TestResolveSchedulePeriod_默认对账上个月(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	rule := &store.ReconciliationSchedule{PeriodOffsetDays: 0}

	start, end := resolveSchedulePeriod(rule, now)
	if want := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC); !start.Equal(want) {
		t.Fatalf("账期起始 = %v，期望 %v", start, want)
	}
	// 右开区间：结束应是账期起始的下个月月初。
	if want := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC); !end.Equal(want) {
		t.Fatalf("账期结束 = %v，期望 %v", end, want)
	}
}

// TestResolveSchedulePeriod_偏移两月 验证账期偏移生效。
//
// 说明：
//
//	偏移语义：offset=0 对账上个月，offset=1 对账上上个月，
//	offset=2 再往前一个（上上上个月）。
//	即偏移量越大，账期往前推得越远。
func TestResolveSchedulePeriod_偏移两月(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	rule := &store.ReconciliationSchedule{PeriodOffsetDays: 2}

	start, _ := resolveSchedulePeriod(rule, now)
	if want := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC); !start.Equal(want) {
		t.Fatalf("账期起始 = %v，期望 %v", start, want)
	}
}

// TestResolveSchedulePeriod_偏移一月 验证偏移 1 对账上上个月。
func TestResolveSchedulePeriod_偏移一月(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	rule := &store.ReconciliationSchedule{PeriodOffsetDays: 1}

	start, _ := resolveSchedulePeriod(rule, now)
	if want := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC); !start.Equal(want) {
		t.Fatalf("账期起始 = %v，期望 %v", start, want)
	}
}

// TestResolveSchedulePeriod_跨年 验证跨年场景（1 月触发对账去年 12 月）。
func TestResolveSchedulePeriod_跨年(t *testing.T) {
	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
	rule := &store.ReconciliationSchedule{PeriodOffsetDays: 0}

	start, end := resolveSchedulePeriod(rule, now)
	if want := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC); !start.Equal(want) {
		t.Fatalf("账期起始 = %v，期望 %v", start, want)
	}
	if want := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC); !end.Equal(want) {
		t.Fatalf("账期结束 = %v，期望 %v", end, want)
	}
}

// TestComputeNextRun_本月未到点 验证未到触发日时取本月。
func TestComputeNextRun_本月未到点(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	rule := &store.ReconciliationSchedule{DayOfMonth: 20, RunHour: 2}

	next := computeNextRun(rule, now)
	if want := time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC); !next.Equal(want) {
		t.Fatalf("下次触发 = %v，期望 %v", next, want)
	}
}

// TestComputeNextRun_本月已过点 验证已过触发日时顺延到下月。
func TestComputeNextRun_本月已过点(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	rule := &store.ReconciliationSchedule{DayOfMonth: 20, RunHour: 2}

	next := computeNextRun(rule, now)
	if want := time.Date(2027, 1, 20, 2, 0, 0, 0, time.UTC); !next.Equal(want) {
		t.Fatalf("下次触发 = %v，期望 %v", next, want)
	}
}

// TestFetchBill_无来源报错 验证未配置账单来源时返回错误。
//
// 说明：
//
//	这是「禁止自对账」红线的兜底：
//	没有外部账单来源时，调度器必须失败而不是造一份本地账单。
func TestFetchBill_无来源报错(t *testing.T) {
	s := NewScheduler(nil, nil, 0)
	rule := &store.ReconciliationSchedule{}

	if _, err := s.fetchBill(context.Background(), rule); err == nil {
		t.Fatal("未配置账单来源时应当返回错误，实际返回 nil")
	}
}

// TestFetchBill_从URL取账 验证能从外部地址取到账单内容。
func TestFetchBill_从URL取账(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("model,request_id\n"))
		}))
	defer server.Close()

	s := NewScheduler(nil, nil, 0)
	rule := &store.ReconciliationSchedule{BillSourceURL: server.URL}

	data, err := s.fetchBill(context.Background(), rule)
	if err != nil {
		t.Fatalf("取账单失败: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("取到的账单内容为空")
	}
}

// TestFetchBill_URL非2xx报错 验证上游返回错误状态时不静默通过。
func TestFetchBill_URL非2xx报错(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
	defer server.Close()

	s := NewScheduler(nil, nil, 0)
	rule := &store.ReconciliationSchedule{BillSourceURL: server.URL}

	if _, err := s.fetchBill(context.Background(), rule); err == nil {
		t.Fatal("上游返回 404 时应当报错，实际返回 nil")
	}
}

// TestFetchBill_从文件取账 验证能从本地账单文件取到内容。
func TestFetchBill_从文件取账(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bill.csv")
	if err := os.WriteFile(path, []byte("model,request_id\n"), 0o600); err != nil {
		t.Fatalf("写临时账单文件失败: %v", err)
	}

	s := NewScheduler(nil, nil, 0)
	rule := &store.ReconciliationSchedule{BillSourceFile: path}

	data, err := s.fetchBill(context.Background(), rule)
	if err != nil {
		t.Fatalf("取账单失败: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("取到的账单内容为空")
	}
}

// TestFetchBill_文件不存在报错 验证文件缺失时不静默通过。
func TestFetchBill_文件不存在报错(t *testing.T) {
	s := NewScheduler(nil, nil, 0)
	rule := &store.ReconciliationSchedule{
		BillSourceFile: filepath.Join(t.TempDir(), "missing.csv"),
	}

	if _, err := s.fetchBill(context.Background(), rule); err == nil {
		t.Fatal("账单文件不存在时应当报错，实际返回 nil")
	}
}
