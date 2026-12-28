package quota

// 本文件验证回收后台任务的编排行为：
// 命名空间来源、失败隔离、启动即跑一轮、ctx 取消即退出。
//
// 说明：
//
//	脚本本身的原子性由 reclaim_ns_test.go 覆盖；
//	这里只测「任务怎么调度」这一层。

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingStore 是一个记录调用的 Store 替身。
//
// 说明：
//
//	用于验证回收任务的编排行为（调用了哪些命名空间、
//	参数传了什么），不涉及 Redis 的真实语义。
type countingStore struct {
	// calls 记录每次 ReclaimNamespace 的调用参数。
	mu sync.Mutex
	// calls 是调用记录。
	calls []reclaimCall
	// err 是返回的错误，非 nil 时每次调用都失败。
	err error
	// count 是每次调用返回的回收条数。
	count int64
}

// reclaimCall 记录一次回收调用。
type reclaimCall struct {
	// namespace 是被回收的命名空间。
	namespace string
	// limit 是单次回收条数上限。
	limit int64
	// ttl 是桶存活秒数。
	ttl int64
}

// Reclaim 实现 Store。
func (s *countingStore) Reclaim(
	ctx context.Context,
	scope Scope,
	limit int64,
	ttl int64,
) (int64, int64, error) {
	return 0, 0, nil
}

// ReclaimNamespace 实现 Store，记录调用参数。
func (s *countingStore) ReclaimNamespace(
	ctx context.Context,
	namespace string,
	limit int64,
	ttl int64,
) (int64, int64, error) {
	s.mu.Lock()
	s.calls = append(s.calls, reclaimCall{namespace: namespace, limit: limit, ttl: ttl})
	s.mu.Unlock()

	if s.err != nil {
		return 0, 0, s.err
	}
	return s.count, s.count * 100, nil
}

// Settle 实现 Store。
func (s *countingStore) Settle(
	ctx context.Context,
	scope Scope,
	idemKey string,
	cost int64,
	ttl int64,
) (SettleResult, error) {
	return SettleResult{}, nil
}

// Reserve 实现 Store。
func (s *countingStore) Reserve(
	ctx context.Context,
	scope Scope,
	limit int64,
	idemKey string,
	cost int64,
	ttl int64,
) (ReserveResult, error) {
	return ReserveResult{}, nil
}

// Release 实现 Store。
func (s *countingStore) Release(
	ctx context.Context,
	scope Scope,
	idemKey string,
	ttl int64,
) error {
	return nil
}

// Used 实现 Store。
func (s *countingStore) Used(ctx context.Context, scope Scope) (int64, error) {
	return 0, nil
}

// BucketUsed 实现 Store。
func (s *countingStore) BucketUsed(ctx context.Context, scope Scope) (int64, error) {
	return 0, nil
}

// Ping 实现 Store。
func (s *countingStore) Ping(ctx context.Context) error {
	return nil
}

// snapshot 返回调用记录的副本。
//
// 返回说明：
//   - []reclaimCall: 调用记录
func (s *countingStore) snapshot() []reclaimCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]reclaimCall, len(s.calls))
	copy(out, s.calls)
	return out
}

// newTestLogger 创建一个丢弃输出的日志器。
//
// 返回说明：
//   - *slog.Logger: 日志器
func newTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// TestReclaimerSweepsAllNamespaces 验证所有命名空间都被扫描。
func TestReclaimerSweepsAllNamespaces(t *testing.T) {
	store := &countingStore{}
	r := NewReclaimer(ReclaimerOptions{
		Store:      store,
		Log:        newTestLogger(),
		Namespaces: func() []string { return []string{"tenant-a", "tenant-b", "tenant-c"} },
		Interval:   time.Hour,
		BatchSize:  50,
		TTL:        300,
	})

	r.sweep(context.Background())

	calls := store.snapshot()
	if len(calls) != 3 {
		t.Fatalf("应扫描 3 个命名空间，实际 %d", len(calls))
	}
	wantNS := []string{"tenant-a", "tenant-b", "tenant-c"}
	for i, call := range calls {
		if call.namespace != wantNS[i] {
			t.Errorf("第 %d 次扫描的命名空间应为 %s，实际 %s", i, wantNS[i], call.namespace)
		}
		if call.limit != 50 {
			t.Errorf("单次回收条数上限应为 50，实际 %d", call.limit)
		}
		if call.ttl != 300 {
			t.Errorf("桶存活秒数应为 300，实际 %d", call.ttl)
		}
	}
}

// TestReclaimerSkipsEmptyNamespace 验证空命名空间被跳过。
//
// 说明：
//
//	空命名空间会拼出「前缀为空」的 Redis key，
//	扫描它既无意义又可能误伤别的 key。
func TestReclaimerSkipsEmptyNamespace(t *testing.T) {
	store := &countingStore{}
	r := NewReclaimer(ReclaimerOptions{
		Store:      store,
		Log:        newTestLogger(),
		Namespaces: func() []string { return []string{"", "tenant-a", ""} },
		Interval:   time.Hour,
	})

	r.sweep(context.Background())

	calls := store.snapshot()
	if len(calls) != 1 {
		t.Fatalf("应只扫描 1 个非空命名空间，实际 %d", len(calls))
	}
	if calls[0].namespace != "tenant-a" {
		t.Errorf("扫描的命名空间应为 tenant-a，实际 %s", calls[0].namespace)
	}
}

// TestReclaimerIsolatesNamespaceFailure 验证单个命名空间失败不影响其他命名空间。
//
// 说明：
//
//	一个租户的 Redis 异常不应该拖垮全局回收——
//	否则其余租户的额度泄漏永远得不到归还。
func TestReclaimerIsolatesNamespaceFailure(t *testing.T) {
	store := &countingStore{err: errors.New("redis 抖动")}
	r := NewReclaimer(ReclaimerOptions{
		Store:      store,
		Log:        newTestLogger(),
		Namespaces: func() []string { return []string{"tenant-a", "tenant-b"} },
		Interval:   time.Hour,
	})

	r.sweep(context.Background())

	calls := store.snapshot()
	if len(calls) != 2 {
		t.Fatalf("失败后仍应继续扫描其余命名空间，实际扫描 %d 个", len(calls))
	}
}

// TestReclaimerReadsNamespacesEachRound 验证每轮扫描都重新读取命名空间。
//
// 说明：
//
//	命名空间来自租户规则快照，规则热更新后新增的租户
//	必须在下一轮就被覆盖到，否则新租户的额度泄漏永远收不回来。
func TestReclaimerReadsNamespacesEachRound(t *testing.T) {
	store := &countingStore{}
	var round atomic.Int64
	r := NewReclaimer(ReclaimerOptions{
		Store: store,
		Log:   newTestLogger(),
		Namespaces: func() []string {
			if round.Add(1) == 1 {
				return []string{"tenant-a"}
			}
			return []string{"tenant-a", "tenant-b"}
		},
		Interval: time.Hour,
	})

	r.sweep(context.Background())
	r.sweep(context.Background())

	calls := store.snapshot()
	// 第一轮 1 次 + 第二轮 2 次 = 3 次。
	if len(calls) != 3 {
		t.Fatalf("两轮扫描应共 3 次调用，实际 %d", len(calls))
	}
	if calls[2].namespace != "tenant-b" {
		t.Errorf("第二轮应扫描到新增的 tenant-b，实际 %s", calls[2].namespace)
	}
}

// TestReclaimerRunsImmediatelyAndStopsOnCancel 验证启动即跑一轮且 ctx 取消即退出。
func TestReclaimerRunsImmediatelyAndStopsOnCancel(t *testing.T) {
	store := &countingStore{}
	r := NewReclaimer(ReclaimerOptions{
		Store:      store,
		Log:        newTestLogger(),
		Namespaces: func() []string { return []string{"tenant-a"} },
		Interval:   10 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.Run(ctx)
		close(done)
	}()

	// 启动后应立即完成第一轮，不等第一个间隔。
	time.Sleep(100 * time.Millisecond)
	if len(store.snapshot()) == 0 {
		t.Errorf("启动时应立即跑一轮回收")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("ctx 取消后回收循环应退出")
	}
}

// TestNewReclaimerAppliesDefaults 验证缺省参数被正确填充。
func TestNewReclaimerAppliesDefaults(t *testing.T) {
	r := NewReclaimer(ReclaimerOptions{
		Store:      &countingStore{},
		Log:        newTestLogger(),
		Namespaces: func() []string { return nil },
	})

	if r.interval != 60*time.Second {
		t.Errorf("缺省扫描间隔应为 60s，实际 %v", r.interval)
	}
	if r.batchSize != 200 {
		t.Errorf("缺省单次条数应为 200，实际 %d", r.batchSize)
	}
	if r.ttl != 600 {
		t.Errorf("缺省桶存活秒数应为 600，实际 %d", r.ttl)
	}
}
