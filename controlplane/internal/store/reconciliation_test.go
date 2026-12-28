package store

// 对账核心算法单元测试。
//
// 说明：
//
//	这些用例直接测 reconcileBill 这个纯函数，不依赖数据库，
//	目的是锁住两条关键语义：
//	  1. 同一笔差异不能被记两次（请求级 + 日级叠加会让 diff_count 翻倍）；
//	  2. 两侧请求号不同源时，不能把「请求号对不上」误判成差异。

import (
	"testing"
	"time"
)

// mustDay 构造一个 UTC 日期字符串。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - offsetDays: [int] 相对今天的天数偏移
//
// 返回说明：
//   - [string] 形如 "2026-11-10" 的日期
func mustDay(t *testing.T, offsetDays int) string {
	t.Helper()
	return time.Now().UTC().AddDate(0, 0, offsetDays).Format("2006-01-02")
}

// mustTime 构造一个指定日期的 UTC 时间。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - day: [string] 日期，形如 "2026-11-10"
//   - hour: [int] 小时
//
// 返回说明：
//   - [time.Time] UTC 时间
func mustTime(t *testing.T, day string, hour int) time.Time {
	t.Helper()
	parsed, err := time.ParseInLocation("2006-01-02 15:04:05", day+" 00:00:00", time.UTC)
	if err != nil {
		t.Fatalf("解析日期失败: %v", err)
	}
	return parsed.Add(time.Duration(hour) * time.Hour)
}

// countByType 按差异类型统计条数。
//
// 参数说明：
//   - diffs: [[]ReconciliationDiff] 差异明细
//
// 返回说明：
//   - [map[string]int] 类型 → 条数
func countByType(diffs []ReconciliationDiff) map[string]int {
	result := make(map[string]int, 4)
	for _, d := range diffs {
		result[d.DiffType]++
	}
	return result
}

// TestReconcileLocalMissingCountedOnce 回归测试：本地账本为空时，
// 上游每条账单只应产生一条差异。
//
// 背景：曾出现的缺陷是请求级与日级各记一条，
// 3 条账单产出 6 条差异（diff_count 翻倍、金额差额重复累加）。
func TestReconcileLocalMissingCountedOnce(t *testing.T) {
	day := mustDay(t, -10)
	entries := []UpstreamBillEntry{
		{
			ModelSlug:   "eatc-main",
			RequestID:   "up-req-0001",
			OccurredAt:  mustTime(t, day, 10),
			TotalTokens: 150,
			AmountFen:   1200,
		},
		{
			ModelSlug:   "eatc-main",
			RequestID:   "up-req-0002",
			OccurredAt:  mustTime(t, day, 11),
			TotalTokens: 280,
			AmountFen:   2400,
		},
		{
			ModelSlug:   "eatc-main",
			RequestID:   "up-req-0003",
			OccurredAt:  mustTime(t, day, 12),
			TotalTokens: 420,
			AmountFen:   3600,
		},
	}

	diffs, _ := reconcileBill(entries, nil, "CNY")

	// 3 条上游账单 → 恰好 3 条差异，不多不少。
	if len(diffs) != 3 {
		t.Fatalf("期望 3 条差异，实际 %d 条: %+v", len(diffs), diffs)
	}
	counts := countByType(diffs)
	if counts[DiffTypeLocalMissing] != 3 {
		t.Fatalf("期望 3 条 local_missing，实际 %d 条", counts[DiffTypeLocalMissing])
	}
	// 差额不能被重复累加：上游合计 850 Token / 7200 分。
	var totalTokenDiff, totalAmountDiff int64
	for _, d := range diffs {
		totalTokenDiff += d.TokenDiff
		totalAmountDiff += d.AmountDiffFen
	}
	if totalTokenDiff != 850 || totalAmountDiff != 7200 {
		t.Fatalf("差额被重复累加: token=%d amount=%d，期望 850 / 7200",
			totalTokenDiff, totalAmountDiff)
	}
}

// TestReconcileMatchedRequestNotCountedTwice 回归测试：
// 请求级匹配成功时，同一笔用量不能再在日级口径里重复计一条。
func TestReconcileMatchedRequestNotCountedTwice(t *testing.T) {
	day := mustDay(t, -9)
	entries := []UpstreamBillEntry{
		{
			ModelSlug:   "eatc-main",
			RequestID:   "req-shared-1",
			OccurredAt:  mustTime(t, day, 10),
			TotalTokens: 100,
			AmountFen:   500,
		},
	}
	localRecords := []localBillRecord{
		{
			requestID: "req-shared-1",
			modelSlug: "eatc-main",
			day:       day,
			tokens:    100,
			amountFen: 500,
			usageID:   7,
		},
	}

	diffs, _ := reconcileBill(entries, localRecords, "CNY")

	// 两侧完全一致 → 零差异。
	if len(diffs) != 0 {
		t.Fatalf("两侧一致时应无差异，实际 %d 条: %+v", len(diffs), diffs)
	}
}

// TestReconcileDifferentRequestIDSpaceUsesDayLevel 回归测试：
// 两侧请求号不同源（本地是网关逻辑 ID、上游是供应商 ID）时，
// 应由日级口径判定，而不是把每条都判成「本地缺失 + 上游缺失」。
func TestReconcileDifferentRequestIDSpaceUsesDayLevel(t *testing.T) {
	day := mustDay(t, -8)
	entries := []UpstreamBillEntry{
		{
			ModelSlug:   "eatc-main",
			RequestID:   "provider-abc",
			OccurredAt:  mustTime(t, day, 10),
			TotalTokens: 150,
			AmountFen:   1200,
		},
	}
	localRecords := []localBillRecord{
		{
			requestID: "req_20261115_gateway",
			modelSlug: "eatc-main",
			day:       day,
			tokens:    150,
			amountFen: 1200,
			usageID:   11,
		},
	}

	diffs, _ := reconcileBill(entries, localRecords, "CNY")

	// 金额与 Token 一致 → 日级口径下应判定为一致，无差异。
	if len(diffs) != 0 {
		t.Fatalf("日级口径一致时应无差异，实际 %d 条: %+v", len(diffs), diffs)
	}
}

// TestReconcileTokenMismatchDetected 验证数值不一致时能识别差异。
func TestReconcileTokenMismatchDetected(t *testing.T) {
	day := mustDay(t, -7)
	entries := []UpstreamBillEntry{
		{
			ModelSlug:   "eatc-main",
			RequestID:   "up-1",
			OccurredAt:  mustTime(t, day, 10),
			TotalTokens: 200,
			AmountFen:   1000,
		},
	}
	localRecords := []localBillRecord{
		{
			requestID: "up-1",
			modelSlug: "eatc-main",
			day:       day,
			tokens:    150,
			amountFen: 1000,
			usageID:   3,
		},
	}

	diffs, _ := reconcileBill(entries, localRecords, "CNY")

	counts := countByType(diffs)
	if counts[DiffTypeTokenMismatch] != 1 {
		t.Fatalf("期望 1 条 token_mismatch，实际 %d 条: %+v",
			counts[DiffTypeTokenMismatch], diffs)
	}
	// Token 差额只记一次：上游 200 - 本地 150 = 50。
	var totalTokenDiff int64
	for _, d := range diffs {
		totalTokenDiff += d.TokenDiff
	}
	if totalTokenDiff != 50 {
		t.Fatalf("Token 差额期望 50，实际 %d", totalTokenDiff)
	}
}

// TestReconcileUpstreamMissing 验证本地有、上游完全没有时的判定。
func TestReconcileUpstreamMissing(t *testing.T) {
	day := mustDay(t, -6)
	localRecords := []localBillRecord{
		{
			requestID: "req-only-local",
			modelSlug: "eatc-main",
			day:       day,
			tokens:    90,
			amountFen: 450,
			usageID:   5,
		},
	}

	diffs, _ := reconcileBill(nil, localRecords, "CNY")

	counts := countByType(diffs)
	if counts[DiffTypeUpstreamMissing] != 1 {
		t.Fatalf("期望 1 条 upstream_missing，实际 %d 条: %+v",
			counts[DiffTypeUpstreamMissing], diffs)
	}
	for _, d := range diffs {
		if d.TokenDiff != -90 {
			t.Fatalf("上游缺失的 Token 差额期望 -90，实际 %d", d.TokenDiff)
		}
	}
}

// TestReconcileSnapshotsIndependentOfDiffs 验证周期快照独立于差异明细计算，
// 两侧汇总数字不受对齐口径影响。
func TestReconcileSnapshotsIndependentOfDiffs(t *testing.T) {
	day := mustDay(t, -5)
	entries := []UpstreamBillEntry{
		{
			ModelSlug:   "eatc-main",
			RequestID:   "up-1",
			OccurredAt:  mustTime(t, day, 10),
			TotalTokens: 150,
			AmountFen:   1200,
		},
	}
	localRecords := []localBillRecord{
		{
			requestID: "req-1",
			modelSlug: "eatc-main",
			day:       day,
			tokens:    150,
			amountFen: 1200,
			usageID:   1,
		},
	}

	_, snapshots := reconcileBill(entries, localRecords, "CNY")
	if len(snapshots) != 1 {
		t.Fatalf("期望 1 条快照，实际 %d 条", len(snapshots))
	}
	snap := snapshots[0]
	if snap.LocalTokens != 150 || snap.UpstreamTokens != 150 {
		t.Fatalf("快照两侧 Token 期望 150/150，实际 %d/%d",
			snap.LocalTokens, snap.UpstreamTokens)
	}
	if snap.TokenDiff != 0 || snap.AmountDiffFen != 0 {
		t.Fatalf("快照差额期望 0，实际 token=%d amount=%d",
			snap.TokenDiff, snap.AmountDiffFen)
	}
}
