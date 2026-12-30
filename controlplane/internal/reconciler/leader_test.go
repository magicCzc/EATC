// 本文件是对账调度 leader 选举的单元测试。
//
// 重点覆盖选举状态机的关键语义：
//  1. 抢到锁 → 是领导者；抢不到 → 不是领导者；
//  2. 抢锁出错 → 必须返回错误，绝不能「假定自己是 leader」；
//  3. 已经是 leader 时重复调用 → 不重新抢锁；
//  4. 连接断开 → 锁已被数据库释放 → 必须重新竞选，
//     而不是继续假装自己是 leader；
//  5. 释放 → 显式解锁 + 销毁连接（绝不归还连接池）。
//
// 为什么用假后端而不是真数据库：
//
//	CI 的 controlplane 档位没有 PostgreSQL 服务容器，
//	真实 advisory lock 的行为无法在 CI 里验证。
//	把「与数据库交互」收敛到 lockBackend 接口后，
//	选举状态机的语义可以完全脱离数据库验证——
//	而真实 PG 侧的行为由 store 包的集成测试覆盖。
package reconciler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
)

// fakeSession 是测试用的假锁会话。
type fakeSession struct {
	// unlocked 记录 Unlock 被调用了几次。
	unlocked int
	// closed 记录 Close 被调用了几次。
	closed int
	// alive 表示底层连接是否仍然可用。
	alive bool
	// unlockErr 是 Unlock 返回的错误。
	unlockErr error
}

// Unlock 记录一次解锁调用。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [error] 预设的错误
func (s *fakeSession) Unlock(ctx context.Context) error {
	s.unlocked++
	return s.unlockErr
}

// Close 记录一次销毁调用。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [error] 永远为 nil
func (s *fakeSession) Close(ctx context.Context) error {
	s.closed++
	s.alive = false
	return nil
}

// IsAlive 返回底层连接是否可用。
//
// 返回说明：
//   - [bool] 预设的 alive 值
func (s *fakeSession) IsAlive() bool {
	return s.alive
}

// fakeBackend 是测试用的假锁后端。
type fakeBackend struct {
	// session 是抢到锁时返回的会话。
	session *fakeSession
	// acquired 控制是否抢到锁。
	acquired bool
	// err 是 Acquire 返回的错误。
	err error
	// acquireCount 记录 Acquire 被调用了几次。
	acquireCount int
}

// Acquire 按预设行为返回抢锁结果。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [lockSession] 预设的会话
//   - [bool] 预设的抢锁结果
//   - [error] 预设的错误
func (b *fakeBackend) Acquire(
	ctx context.Context,
) (lockSession, bool, error) {
	b.acquireCount++
	if b.err != nil {
		return nil, false, b.err
	}
	if !b.acquired {
		return nil, false, nil
	}
	return b.session, true, nil
}

// newTestLogger 创建一个丢弃输出的测试日志器。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - [*slog.Logger] 日志器
func newTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestLeaderElector_抢到锁当选领导者 验证正常竞选路径。
//
// 说明：
//
//	这是最基本也最重要的语义：只有真正抢到锁的副本才能执行调度。
func TestLeaderElector_抢到锁当选领导者(t *testing.T) {
	session := &fakeSession{alive: true}
	backend := &fakeBackend{session: session, acquired: true}
	elector := &LeaderElector{
		backend: backend,
		log:     newTestLogger(),
	}

	acquired, err := elector.TryAcquire(context.Background())
	if err != nil {
		t.Fatalf("竞选不应报错: %v", err)
	}
	if !acquired {
		t.Fatal("抢到锁时应返回 true")
	}
	if !elector.IsLeader() {
		t.Fatal("IsLeader 应返回 true")
	}
}

// TestLeaderElector_抢不到锁不是领导者 验证他人已当选时的行为。
func TestLeaderElector_抢不到锁不是领导者(t *testing.T) {
	backend := &fakeBackend{acquired: false}
	elector := &LeaderElector{
		backend: backend,
		log:     newTestLogger(),
	}

	acquired, err := elector.TryAcquire(context.Background())
	if err != nil {
		t.Fatalf("抢不到锁不应报错: %v", err)
	}
	if acquired {
		t.Fatal("抢不到锁时应返回 false")
	}
	if elector.IsLeader() {
		t.Fatal("抢不到锁时 IsLeader 应为 false")
	}
}

// TestLeaderElector_抢锁出错不得冒充领导者 验证错误路径的安全语义。
//
// 说明：
//
//	这是本文件最重要的断言。
//	如果抢锁失败（数据库不可达）却「当作自己是 leader」，
//	那等于完全没有互斥——
//	所有副本在数据库故障期间会同时执行调度，
//	比不做选举更糟（因为看起来有保护）。
func TestLeaderElector_抢锁出错不得冒充领导者(t *testing.T) {
	backend := &fakeBackend{err: errors.New("数据库不可达")}
	elector := &LeaderElector{
		backend: backend,
		log:     newTestLogger(),
	}

	acquired, err := elector.TryAcquire(context.Background())
	if err == nil {
		t.Fatal("抢锁出错时应返回错误")
	}
	if acquired {
		t.Fatal("抢锁出错时绝不能返回 true")
	}
	if elector.IsLeader() {
		t.Fatal("抢锁出错时 IsLeader 必须为 false")
	}
}

// TestLeaderElector_重复调用不重新抢锁 验证幂等性。
//
// 说明：
//
//	同一副本每 10 分钟竞选一次，
//	已经是 leader 时不该反复申请锁——
//	否则会白白占用连接。
func TestLeaderElector_重复调用不重新抢锁(t *testing.T) {
	session := &fakeSession{alive: true}
	backend := &fakeBackend{session: session, acquired: true}
	elector := &LeaderElector{
		backend: backend,
		log:     newTestLogger(),
	}

	for i := 0; i < 3; i++ {
		acquired, err := elector.TryAcquire(context.Background())
		if err != nil || !acquired {
			t.Fatalf("第 %d 次竞选应成功: acquired=%v err=%v", i, acquired, err)
		}
	}
	if backend.acquireCount != 1 {
		t.Fatalf("底层抢锁调用次数 = %d，期望 1 次", backend.acquireCount)
	}
}

// TestLeaderElector_连接断开后重新竞选 验证失效检测。
//
// 说明：
//
//	场景：leader 的数据库连接断了（比如数据库重启）。
//	此时锁早已被数据库自动释放，
//	别的副本随时可能接任。
//	若本副本仍「以为自己是 leader」，
//	就会出现两个执行者同时跑调度——
//	乐观锁能兜住同一条规则，但全局的互斥已经失效。
func TestLeaderElector_连接断开后重新竞选(t *testing.T) {
	session := &fakeSession{alive: true}
	backend := &fakeBackend{session: session, acquired: true}
	elector := &LeaderElector{
		backend: backend,
		log:     newTestLogger(),
	}

	if _, err := elector.TryAcquire(context.Background()); err != nil {
		t.Fatalf("首次竞选失败: %v", err)
	}

	// 模拟连接断开：锁已被数据库释放。
	session.alive = false

	// 再竞选：应重新走一遍后端，而不是直接返回 true。
	newSession := &fakeSession{alive: true}
	backend.session = newSession

	acquired, err := elector.TryAcquire(context.Background())
	if err != nil {
		t.Fatalf("重新竞选失败: %v", err)
	}
	if !acquired {
		t.Fatal("重新竞选应成功")
	}
	if backend.acquireCount != 2 {
		t.Fatalf("底层抢锁调用次数 = %d，期望 2 次", backend.acquireCount)
	}
	if session.closed != 1 {
		t.Fatalf("失效会话应被销毁 1 次，实际 %d 次", session.closed)
	}
}

// TestLeaderElector_释放会解锁并销毁连接 验证释放路径。
//
// 说明：
//
//	关键断言是「销毁」而不是「归还连接池」——
//	归还会让带锁的连接流入池中污染下一个使用者。
func TestLeaderElector_释放会解锁并销毁连接(t *testing.T) {
	session := &fakeSession{alive: true}
	backend := &fakeBackend{session: session, acquired: true}
	elector := &LeaderElector{
		backend: backend,
		log:     newTestLogger(),
	}

	if _, err := elector.TryAcquire(context.Background()); err != nil {
		t.Fatalf("竞选失败: %v", err)
	}

	if err := elector.Release(context.Background()); err != nil {
		t.Fatalf("释放失败: %v", err)
	}
	if session.unlocked != 1 {
		t.Fatalf("解锁次数 = %d，期望 1 次", session.unlocked)
	}
	if session.closed != 1 {
		t.Fatalf("销毁次数 = %d，期望 1 次", session.closed)
	}
	if elector.IsLeader() {
		t.Fatal("释放后 IsLeader 应为 false")
	}
}

// TestLeaderElector_释放后可重新竞选 验证让位后能重新接任。
func TestLeaderElector_释放后可重新竞选(t *testing.T) {
	session := &fakeSession{alive: true}
	backend := &fakeBackend{session: session, acquired: true}
	elector := &LeaderElector{
		backend: backend,
		log:     newTestLogger(),
	}

	if _, err := elector.TryAcquire(context.Background()); err != nil {
		t.Fatalf("首次竞选失败: %v", err)
	}
	if err := elector.Release(context.Background()); err != nil {
		t.Fatalf("释放失败: %v", err)
	}

	acquired, err := elector.TryAcquire(context.Background())
	if err != nil {
		t.Fatalf("重新竞选失败: %v", err)
	}
	if !acquired {
		t.Fatal("释放后应能重新竞选成功")
	}
	if backend.acquireCount != 2 {
		t.Fatalf("底层抢锁调用次数 = %d，期望 2 次", backend.acquireCount)
	}
}

// TestLeaderElector_未当选时释放不报错 验证释放的幂等性。
func TestLeaderElector_未当选时释放不报错(t *testing.T) {
	backend := &fakeBackend{acquired: false}
	elector := &LeaderElector{
		backend: backend,
		log:     newTestLogger(),
	}

	if _, err := elector.TryAcquire(context.Background()); err != nil {
		t.Fatalf("竞选失败: %v", err)
	}
	if err := elector.Release(context.Background()); err != nil {
		t.Fatalf("未当选时释放不应报错: %v", err)
	}
}

// TestLeaderElector_关闭销毁连接 验证进程退出路径。
func TestLeaderElector_关闭销毁连接(t *testing.T) {
	session := &fakeSession{alive: true}
	backend := &fakeBackend{session: session, acquired: true}
	elector := &LeaderElector{
		backend: backend,
		log:     newTestLogger(),
	}

	if _, err := elector.TryAcquire(context.Background()); err != nil {
		t.Fatalf("竞选失败: %v", err)
	}

	elector.Close()
	if session.closed != 1 {
		t.Fatalf("销毁次数 = %d，期望 1 次", session.closed)
	}
	if elector.IsLeader() {
		t.Fatal("关闭后 IsLeader 应为 false")
	}
}

// TestReconcileLockKey_全局唯一且稳定 验证锁键的约定。
//
// 说明：
//
//	所有副本必须用同一个键才能互斥；
//	键一旦变化，新旧副本就看不见对方的锁。
//	这个断言防止有人不小心把它改成随机值或按环境变化的值。
func TestReconcileLockKey_全局唯一且稳定(t *testing.T) {
	const want int64 = 0x454154435245434F
	if reconcileLockKey != want {
		t.Fatalf("reconcileLockKey = %d，期望 %d", reconcileLockKey, want)
	}
}
