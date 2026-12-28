package quota

// 本文件验证「命名空间级跨桶回收」的 Lua 脚本行为。
//
// 说明：
//
//	回收脚本必须连真实 Redis——它验的是 Lua 的原子性、
//	跨桶索引反查的正确性、以及「只归还未结算预占」的不变量，
//	用 mock 替身测不出来。

import (
	"context"
	"testing"
	"time"
)

// TestReclaimNamespaceRefundsAcrossBuckets 验证跨桶回收：多个桶的悬挂预占都被归还。
//
// 使用示例：
//
//	store := newTestStore(t, "eatc:test:reclaim-ns:")
//	store.Reserve(ctx, scopeA, 10000, "c|a-1", 500, 1)
//	store.Reserve(ctx, scopeB, 10000, "c|a-2", 300, 1)
//	// 等待预占过期
//	time.Sleep(1500 * time.Millisecond)
//	count, refund, _ := store.ReclaimNamespace(ctx, ns, 200, 300)
//	// count == 2, refund == 800
func TestReclaimNamespaceRefundsAcrossBuckets(t *testing.T) {
	store := newTestStore(t, "eatc:test:reclaim-ns:")
	ctx := context.Background()
	ns := "tenant-reclaim"

	// 两个不同桶（不同主体维度），各预占一笔。
	scopeA := Scope{Namespace: ns, SubjectID: "app-a", Model: "gpt-4", Class: "chat"}
	scopeB := Scope{Namespace: ns, SubjectID: "app-b", Model: "gpt-4", Class: "chat"}

	if _, err := store.Reserve(ctx, scopeA, 10000, "consumer|a-1", 500, 1); err != nil {
		t.Fatalf("桶 A 预占应成功: %v", err)
	}
	if _, err := store.Reserve(ctx, scopeB, 10000, "consumer|a-2", 300, 1); err != nil {
		t.Fatalf("桶 B 预占应成功: %v", err)
	}

	// 预占 TTL 为 1 秒，等它过期。
	time.Sleep(1500 * time.Millisecond)

	count, refund, err := store.ReclaimNamespace(ctx, ns, 200, 300)
	if err != nil {
		t.Fatalf("命名空间回收失败: %v", err)
	}
	if count != 2 {
		t.Errorf("回收条数应为 2，实际 %d", count)
	}
	if refund != 800 {
		t.Errorf("归还额度应为 800，实际 %d", refund)
	}

	// 两个桶的占用都应归零。
	usedA, err := store.BucketUsed(ctx, scopeA)
	if err != nil {
		t.Fatalf("查询桶 A 占用失败: %v", err)
	}
	if usedA != 0 {
		t.Errorf("桶 A 占用应归零，实际 %d", usedA)
	}
	usedB, err := store.BucketUsed(ctx, scopeB)
	if err != nil {
		t.Fatalf("查询桶 B 占用失败: %v", err)
	}
	if usedB != 0 {
		t.Errorf("桶 B 占用应归零，实际 %d", usedB)
	}
}

// TestReclaimNamespaceKeepsSettled 验证已结算的预占不被回收。
//
// 说明：
//
//	这是「不能白嫖」的不变量：结算过的请求已经按真实消耗记账，
//	回收任务再退一次等于免费使用。
func TestReclaimNamespaceKeepsSettled(t *testing.T) {
	store := newTestStore(t, "eatc:test:reclaim-settled:")
	ctx := context.Background()
	ns := "tenant-settled"

	scope := Scope{Namespace: ns, SubjectID: "app-a", Model: "gpt-4", Class: "chat"}
	if _, err := store.Reserve(ctx, scope, 10000, "consumer|a-1", 500, 1); err != nil {
		t.Fatalf("预占应成功: %v", err)
	}
	// 结算成功（真实消耗 400）。
	if _, err := store.Settle(ctx, scope, "consumer|a-1", 400, 300); err != nil {
		t.Fatalf("结算应成功: %v", err)
	}

	time.Sleep(1500 * time.Millisecond)

	count, refund, err := store.ReclaimNamespace(ctx, ns, 200, 300)
	if err != nil {
		t.Fatalf("命名空间回收失败: %v", err)
	}
	if count != 0 {
		t.Errorf("已结算的预占不应被回收，实际回收 %d 条", count)
	}
	if refund != 0 {
		t.Errorf("已结算的预占不应退还额度，实际退还 %d", refund)
	}

	// 结算后的占用（400）必须保持不变。
	used, err := store.BucketUsed(ctx, scope)
	if err != nil {
		t.Fatalf("查询桶占用失败: %v", err)
	}
	if used != 400 {
		t.Errorf("已结算的占用应为 400，实际 %d", used)
	}
}

// TestReclaimNamespaceRespectsLimit 验证单次回收条数受 limit 限制。
func TestReclaimNamespaceRespectsLimit(t *testing.T) {
	store := newTestStore(t, "eatc:test:reclaim-limit:")
	ctx := context.Background()
	ns := "tenant-limit"

	scope := Scope{Namespace: ns, SubjectID: "app-a", Model: "gpt-4", Class: "chat"}
	for i := 0; i < 3; i++ {
		idemKey := "consumer|a-" + string(rune('1'+i))
		if _, err := store.Reserve(ctx, scope, 10000, idemKey, 100, 1); err != nil {
			t.Fatalf("预占 %s 应成功: %v", idemKey, err)
		}
	}

	time.Sleep(1500 * time.Millisecond)

	count, refund, err := store.ReclaimNamespace(ctx, ns, 2, 300)
	if err != nil {
		t.Fatalf("命名空间回收失败: %v", err)
	}
	if count != 2 {
		t.Errorf("回收条数应受 limit=2 限制，实际 %d", count)
	}
	if refund != 200 {
		t.Errorf("归还额度应为 200，实际 %d", refund)
	}

	// 剩余一条未回收，桶里还有 100 占用。
	used, err := store.BucketUsed(ctx, scope)
	if err != nil {
		t.Fatalf("查询桶占用失败: %v", err)
	}
	if used != 100 {
		t.Errorf("剩余占用应为 100，实际 %d", used)
	}
}

// TestReclaimNamespaceIsolatesNamespaces 验证回收只影响指定命名空间。
func TestReclaimNamespaceIsolatesNamespaces(t *testing.T) {
	store := newTestStore(t, "eatc:test:reclaim-ns-iso:")
	ctx := context.Background()

	scopeA := Scope{Namespace: "tenant-a", SubjectID: "app-a", Model: "gpt-4", Class: "chat"}
	scopeB := Scope{Namespace: "tenant-b", SubjectID: "app-a", Model: "gpt-4", Class: "chat"}

	if _, err := store.Reserve(ctx, scopeA, 10000, "consumer|a-1", 500, 1); err != nil {
		t.Fatalf("租户 A 预占应成功: %v", err)
	}
	if _, err := store.Reserve(ctx, scopeB, 10000, "consumer|b-1", 700, 1); err != nil {
		t.Fatalf("租户 B 预占应成功: %v", err)
	}

	time.Sleep(1500 * time.Millisecond)

	// 只回收租户 A。
	count, refund, err := store.ReclaimNamespace(ctx, "tenant-a", 200, 300)
	if err != nil {
		t.Fatalf("命名空间回收失败: %v", err)
	}
	if count != 1 || refund != 500 {
		t.Errorf("租户 A 回收应得 1 条 / 500，实际 %d 条 / %d", count, refund)
	}

	// 租户 B 的占用不受影响。
	usedB, err := store.BucketUsed(ctx, scopeB)
	if err != nil {
		t.Fatalf("查询租户 B 占用失败: %v", err)
	}
	if usedB != 700 {
		t.Errorf("租户 B 占用应为 700（不受租户 A 回收影响），实际 %d", usedB)
	}
}

// TestReclaimNamespaceSkipsLiveReservation 验证未到期的预占不被回收。
func TestReclaimNamespaceSkipsLiveReservation(t *testing.T) {
	store := newTestStore(t, "eatc:test:reclaim-live:")
	ctx := context.Background()
	ns := "tenant-live"

	scope := Scope{Namespace: ns, SubjectID: "app-a", Model: "gpt-4", Class: "chat"}
	// TTL 300 秒，远未到期。
	if _, err := store.Reserve(ctx, scope, 10000, "consumer|a-1", 500, 300); err != nil {
		t.Fatalf("预占应成功: %v", err)
	}

	count, refund, err := store.ReclaimNamespace(ctx, ns, 200, 300)
	if err != nil {
		t.Fatalf("命名空间回收失败: %v", err)
	}
	if count != 0 || refund != 0 {
		t.Errorf("未到期的预占不应被回收，实际 %d 条 / %d", count, refund)
	}

	used, err := store.BucketUsed(ctx, scope)
	if err != nil {
		t.Fatalf("查询桶占用失败: %v", err)
	}
	if used != 500 {
		t.Errorf("未到期预占的占用应为 500，实际 %d", used)
	}
}
