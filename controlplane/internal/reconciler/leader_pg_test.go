// 本文件是 leader 选举在真实 PostgreSQL 上的集成测试。
//
// 为什么必须有这层测试：
//
//	leader 选举的全部正确性都建立在两个 PostgreSQL 行为上：
//	  1. pg_try_advisory_lock 是会话级的，
//	     同一条物理连接重复调用返回 true，
//	     另一条连接调用返回 false；
//	  2. 连接关闭后锁被自动释放，下一个抢占者能立刻拿到。
//
//	这两条行为是 PostgreSQL 的语义承诺，不是我们的假设。
//	若行为与预期不符（比如换成了事务级锁，
//	或某个连接池实现偷偷复用了物理连接），
//	互斥就会静默失效——
//	表现是「对账被执行了 N 次，但日志看不出异常」，
//	属于最难排查的一类故障。
//
// 依赖：
//
//	需要 EATC_TEST_DATABASE_URL；未设置时自动跳过。
package reconciler

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// openTestPool 建立集成测试用的数据库连接池并执行迁移。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//
// 返回说明：
//   - [*store.DB] 数据库句柄
//
// 说明：
//
//	未设置 EATC_TEST_DATABASE_URL 时跳过，
//	保证在没有数据库的环境里 `go test ./...` 依然能跑通。
func openTestPool(t *testing.T) *store.DB {
	t.Helper()
	dsn := os.Getenv("EATC_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("未设置 EATC_TEST_DATABASE_URL，跳过集成测试")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := store.Open(ctx, dsn, 5, 1, 10*time.Second)
	if err != nil {
		t.Fatalf("连接数据库失败: %v", err)
	}
	t.Cleanup(db.Close)
	return db
}

// TestLeaderElector_真实数据库互斥 验证两个选举器只能有一个当选。
//
// 说明：
//
//	这是整个能力的地基断言：
//	在同一个真实 PostgreSQL 上，两个独立连接抢同一个 advisory lock，
//	必须恰好一个成功。
func TestLeaderElector_真实数据库互斥(t *testing.T) {
	db := openTestPool(t)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 使用独立的锁键，避免与其他测试互相干扰。
	lockKey := int64(0x454154435245434F)

	first := NewLeaderElector(db.Pool(), log, lockKey)
	defer first.Close()

	second := NewLeaderElector(db.Pool(), log, lockKey)
	defer second.Close()

	// 第一个抢锁应成功。
	acquired, err := first.TryAcquire(ctx)
	if err != nil {
		t.Fatalf("第一个选举器抢锁失败: %v", err)
	}
	if !acquired {
		t.Fatal("第一个选举器应抢到锁")
	}

	// 第二个抢锁应失败——这正是互斥的语义。
	acquired, err = second.TryAcquire(ctx)
	if err != nil {
		t.Fatalf("第二个选举器抢锁出错: %v", err)
	}
	if acquired {
		t.Fatal("第二个选举器不应抢到锁（互斥失效）")
	}
	if second.IsLeader() {
		t.Fatal("第二个选举器不应是领导者")
	}
}

// TestLeaderElector_真实数据库释放后可接管 验证释放后的接管。
//
// 说明：
//
//	模拟 leader 崩溃或主动让位后的接管场景。
func TestLeaderElector_真实数据库释放后可接管(t *testing.T) {
	db := openTestPool(t)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	lockKey := int64(0x454154435245434F)

	first := NewLeaderElector(db.Pool(), log, lockKey)
	defer first.Close()

	second := NewLeaderElector(db.Pool(), log, lockKey)
	defer second.Close()

	acquired, err := first.TryAcquire(ctx)
	if err != nil || !acquired {
		t.Fatalf("第一个选举器抢锁失败: acquired=%v err=%v", acquired, err)
	}

	// 第一个主动让位。
	if err := first.Release(ctx); err != nil {
		t.Fatalf("释放领导者锁失败: %v", err)
	}

	// 第二个应能立刻接管。
	acquired, err = second.TryAcquire(ctx)
	if err != nil {
		t.Fatalf("第二个选举器接管失败: %v", err)
	}
	if !acquired {
		t.Fatal("第一个释放后，第二个应能接管")
	}
}

// TestLeaderElector_真实数据库连接关闭后锁自动释放 验证崩溃接管语义。
//
// 说明：
//
//	这是「无需心跳」方案的关键：
//	持有者进程被 kill -9 时没有机会执行任何清理代码，
//	但 PostgreSQL 会在 TCP 连接断开时自动释放该会话的 advisory lock。
//
//	这里用「直接销毁底层连接」模拟进程崩溃。
func TestLeaderElector_真实数据库连接关闭后锁自动释放(t *testing.T) {
	db := openTestPool(t)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	lockKey := int64(0x454154435245434F)

	first := NewLeaderElector(db.Pool(), log, lockKey)
	second := NewLeaderElector(db.Pool(), log, lockKey)
	defer second.Close()

	acquired, err := first.TryAcquire(ctx)
	if err != nil || !acquired {
		t.Fatalf("第一个选举器抢锁失败: acquired=%v err=%v", acquired, err)
	}

	// 模拟进程崩溃：不执行任何解锁，直接销毁连接。
	first.Close()

	// 第二个应能接管。
	deadline := time.Now().Add(5 * time.Second)
	for {
		acquired, err = second.TryAcquire(ctx)
		if err != nil {
			t.Fatalf("第二个选举器接管失败: %v", err)
		}
		if acquired {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("连接销毁后锁未自动释放，第二个选举器无法接管")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestLeaderElector_真实数据库重复抢锁幂等 验证同一选举器重复竞选的稳定性。
//
// 说明：
//
//	同一连接重复调用 pg_try_advisory_lock 应当返回 true
//	（同一会话重复加锁是幂等的）。
func TestLeaderElector_真实数据库重复抢锁幂等(t *testing.T) {
	db := openTestPool(t)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	elector := NewLeaderElector(db.Pool(), log, int64(0x454154435245434F))
	defer elector.Close()

	for i := 0; i < 3; i++ {
		acquired, err := elector.TryAcquire(ctx)
		if err != nil {
			t.Fatalf("第 %d 次抢锁失败: %v", i, err)
		}
		if !acquired {
			t.Fatalf("第 %d 次抢锁应成功（同一会话幂等）", i)
		}
	}
}
