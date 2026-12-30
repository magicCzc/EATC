// Package reconciler 的 leader 选举实现。
//
// 本文件解决「多副本控制面重复执行对账」的问题。
//
// 问题（能力空转的典型样本）：
//
//	对账调度器此前没有任何互斥机制。
//	N 个控制面副本同时运行，每 10 分钟每条到期规则会被跑 N 次：
//	  - 外部账单被重复下载（上游账单接口往往有速率限制，
//	    重复拉取甚至可能被判定为异常流量）；
//	  - 数据库写入压力放大 N 倍；
//	  - 日志与状态混乱——「最后写入者胜」，
//	    表面结果正确，但排查问题时完全看不出发生过 N 次。
//
//	现有的「唯一索引覆盖写」只是数据层的巧合，不是互斥。
//	它保证最终数据只有一行，但不保证「只执行了一次」。
//
// 解决思路（用「值班表」比喻理解）：
//
//	商场有多个收银员，但「今日值班负责人」只有一个。
//	值班表上写清楚了谁值班，别人就不会重复做同一件事。
//	关键在于：
//	  - 谁能当值班员是动态的——空缺时自动有人顶上；
//	  - 值班员临时离场（崩溃/重启）时，表要能被自动接管。
//
//	本实现用 PostgreSQL 的 advisory lock（咨询锁）充当这张值班表：
//	  - 抢锁成功 = 当选本轮值班员；
//	  - 抢锁失败 = 本轮跳过，交给别人；
//	  - 连接断开时锁由数据库自动释放 = 崩溃后自动接管。
//
// 为什么选 advisory lock 而不是「租约表 + 心跳」：
//
//  1. 无需迁移：不需要新增表，部署无侵入。
//  2. 无需心跳：租约方案要持续续租，
//     一旦续租失败（网络抖动、GC 停顿）就可能双主。
//     advisory lock 没有这个失败模式。
//  3. 无时钟偏移问题：租约方案依赖各副本的本地时钟，
//     机器时间不准就会误判「租约已过期」。
//  4. 崩溃即释放：进程被 kill -9 时，TCP 连接断开，
//     PostgreSQL 立即释放该会话持有的所有 advisory lock。
//
// 但 advisory lock 有一个重要前提，必须讲清楚：
//
//	PostgreSQL 的 advisory lock 是「会话级」的，
//	它绑定在一条**物理连接**上，不绑定在事务上。
//	若用连接池，事务提交后连接会归还池中，
//	锁仍留在那条物理连接上——下次别人拿到这条连接就带着别人的锁。
//
//	所以本实现采用「独占一条物理连接」的方式：
//	用 pgxpool.Acquire() 取出一条连接并长期持有，
//	锁与连接同生共死；释放时销毁连接（而非归还池中）。
//
// 使用示例：
//
//	elector := reconciler.NewLeaderElector(db, log, "eatc:reconcile")
//	defer elector.Close()
//	if elector.TryAcquire(ctx) {
//	    // 本副本当选，可以执行本轮调度。
//	}
package reconciler

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// lockSession 是持有领导者锁的会话。
//
// 说明：
//
//	抽象出来是为了让选举状态机可以脱离真实数据库测试。
type lockSession interface {
	// Unlock 释放会话持有的 advisory lock。
	Unlock(ctx context.Context) error
	// Close 销毁底层物理连接。
	Close(ctx context.Context) error
	// IsAlive 判断底层连接是否仍然可用。
	IsAlive() bool
}

// lockBackend 是领导者锁的后端，负责与数据库交互。
//
// 说明：
//
//	抽象出来是为了让选举状态机可以脱离真实数据库测试。
type lockBackend interface {
	// Acquire 在一条独占物理连接上尝试获取锁。
	//
	// 参数说明：
	//   - ctx: [context.Context] 上下文
	//
	// 返回说明：
	//   - [lockSession] 持有锁的会话（未抢到锁时为 nil）
	//   - [bool] 是否抢到锁
	//   - [error] 数据库不可用等错误
	Acquire(ctx context.Context) (lockSession, bool, error)
}

// pgxLockBackend 是基于 pgx 的锁后端实现。
type pgxLockBackend struct {
	// connConfig 是独立连接的连接配置。
	//
	// 说明：
	//
	//	刻意不使用连接池，理由有三：
	//	  - advisory lock 是会话级的，绑定在物理连接上，
	//	    而池会在借还之间复用物理连接——
	//	    带锁的连接一旦归还池中，
	//	    下个借用者会莫名其妙带着别人的锁，
	//	    而 PostgreSQL 只知道「这条连接持有锁」，不会报错；
	//	  - 池的 Close 会阻塞等待所有借出连接归还，
	//	    leader 长期占着池内连接会导致进程退出时挂死；
	//	  - 独立连接的生死与业务连接解耦，
	//	    leader 换人不会牵动池的状态。
	connConfig *pgx.ConnConfig
	// lockKey 是 advisory lock 的键。
	lockKey int64
}

// Acquire 尝试获取领导者锁。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [lockSession] 持有锁的会话
//   - [bool] 是否抢到锁
//   - [error] 数据库错误
//
// 说明：
//
//	使用 pg_try_advisory_lock：
//	它是非阻塞版本，抢不到立即返回 false，不排队等待。
//	「排队等待」在这里没有意义——
//	调度是周期性任务，等下一轮再来就好，
//	排队反而会让副本卡在连接上。
func (b *pgxLockBackend) Acquire(
	ctx context.Context,
) (lockSession, bool, error) {
	// 关键：新建一条完全独立的物理连接并长期持有。
	conn, err := pgx.ConnectConfig(ctx, b.connConfig)
	if err != nil {
		return nil, false, fmt.Errorf("创建领导者锁的数据库连接失败: %w", err)
	}

	var acquired bool
	if err := conn.QueryRow(ctx,
		"SELECT pg_try_advisory_lock($1)", b.lockKey).Scan(&acquired); err != nil {
		// IMPORTANT: 抢锁失败必须关闭连接。
		//   连接上有残留的锁状态会让下一个使用者行为异常。
		_ = conn.Close(ctx)
		return nil, false, fmt.Errorf("尝试获取领导者锁失败: %w", err)
	}

	if !acquired {
		// 他人已当选：干净地关掉这条连接，不持有任何锁。
		_ = conn.Close(ctx)
		return nil, false, nil
	}

	// 当选：独占持有这条连接，直到释放时销毁。
	return &pgxLockSession{conn: conn, lockKey: b.lockKey}, true, nil
}

// pgxLockSession 是基于 pgx 的锁会话实现。
type pgxLockSession struct {
	// conn 是持有锁的独占连接。
	conn *pgx.Conn
	// lockKey 是本会话持有的 advisory lock 键。
	lockKey int64
}

// Unlock 释放会话持有的 advisory lock。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [error] 解锁失败时的错误
func (s *pgxLockSession) Unlock(ctx context.Context) error {
	// 显式解锁：让锁立刻回到「无锁」状态。
	//
	// NOTE: 即便这里失败，随后销毁连接时数据库也会自动释放锁。
	//   但显式解锁能让状态变更立刻生效，不必等连接真正关闭。
	_, err := s.conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", s.lockKey)
	return err
}

// IsAlive 判断底层连接是否仍然可用。
//
// 返回说明：
//   - [bool] true 表示连接仍然可用
//
// 说明：
//
//	连接断了意味着锁已经被数据库自动释放，
//	此时本副本已经不是 leader 了，必须重新竞选。
func (s *pgxLockSession) IsAlive() bool {
	return s.conn != nil && !s.conn.IsClosed() && !s.conn.PgConn().IsClosed()
}

// Close 销毁持有锁的物理连接。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [error] 关闭失败时的错误
//
// 说明：
//
//	关闭连接会真正断开 TCP，
//	PostgreSQL 随即自动释放该会话持有的 advisory lock。
func (s *pgxLockSession) Close(ctx context.Context) error {
	if s.conn == nil {
		return nil
	}
	conn := s.conn
	s.conn = nil
	return conn.Close(ctx)
}

// LeaderElector 是基于 PostgreSQL advisory lock 的领导者选举器。
//
// 说明：
//
//	生命周期与进程一致：启动时抢锁，抢不到就安静等待，
//	抢到才开始执行调度任务。
type LeaderElector struct {
	// backend 是锁后端。
	backend lockBackend
	// log 是结构化日志器。
	log *slog.Logger
	// session 是当前持有的锁会话，nil 表示不是领导者。
	session lockSession
	// mu 保护 session 字段的并发访问。
	mu sync.Mutex
}

// NewLeaderElector 创建领导者选举器。
//
// 参数说明：
//   - pool: [*pgxpool.Pool] 数据库连接池（仅用于取连接配置）
//   - log: [*slog.Logger] 结构化日志器
//   - lockKey: [int64] advisory lock 的键（必须全局唯一且稳定）
//
// 返回说明：
//   - [*LeaderElector] 选举器实例
//
// 说明：
//
//	锁连接独立于连接池新建，
//	因此这里只需要池的连接配置（DSN 等），不需要池本身。
func NewLeaderElector(
	pool *pgxpool.Pool, log *slog.Logger, lockKey int64,
) *LeaderElector {
	return &LeaderElector{
		backend: &pgxLockBackend{
			connConfig: pool.Config().ConnConfig,
			lockKey:    lockKey,
		},
		log: log,
	}
}

// TryAcquire 尝试获取领导者锁。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [bool] true 表示本副本已当选领导者；false 表示他人已当选
//   - [error] 数据库不可用等错误
//
// 异常情况：
//   - 数据库不可达：返回错误，调用方应记录日志并跳过本轮
//     （绝不能因为抢锁失败就「假定自己是 leader」——
//     那等于没有互斥）。
//
// 说明：
//
//	若上一轮持有的连接已断开（数据库重启、网络中断），
//	锁早已被数据库自动释放，
//	此时会丢弃旧会话并重新竞选——
//	否则本副本会误以为自己还是 leader，实际已无人互斥。
func (e *LeaderElector) TryAcquire(ctx context.Context) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	// 已经是 leader：直接返回，不重复抢锁。
	if e.session != nil {
		// 连接已断：锁已被数据库释放，必须重新竞选。
		if e.session.IsAlive() {
			return true, nil
		}
		e.log.Warn("领导者锁连接已断开，重新竞选")
		_ = e.session.Close(ctx)
		e.session = nil
	}

	session, acquired, err := e.backend.Acquire(ctx)
	if err != nil {
		return false, err
	}
	if !acquired {
		// 他人已当选：本轮什么都不做。
		//
		// NOTE: 这里刻意不记 Info 级日志——
		//   非 leader 副本每 10 分钟都会走到这里，
		//   记日志会淹没真正的调度日志。
		return false, nil
	}

	e.session = session
	e.log.Info("已获得对账调度领导者锁")
	return true, nil
}

// IsLeader 判断当前副本是否为领导者。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - [bool] true 表示本副本持有领导者锁
func (e *LeaderElector) IsLeader() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.session != nil
}

// Release 主动释放领导者锁。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [error] 释放失败时的错误
//
// 说明：
//
//	释放后本副本不再是 leader。
//	它仍可在下一轮重新竞选——
//	这让「leader 临时让位」成为可能（比如要下线维护）。
func (e *LeaderElector) Release(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.session == nil {
		return nil
	}

	session := e.session
	e.session = nil

	// 先显式解锁，让接管立即生效。
	if err := session.Unlock(ctx); err != nil {
		e.log.Warn("释放领导者锁失败，将通过销毁连接释放", "error", err)
	}
	// 再销毁连接：绝不能归还池中。
	if err := session.Close(ctx); err != nil {
		return fmt.Errorf("销毁持有领导者锁的连接失败: %w", err)
	}

	e.log.Info("已释放对账调度领导者锁")
	return nil
}

// Close 关闭选举器并释放领导者锁。
//
// 参数说明：
//   - 无
//
// 说明：
//
//	进程退出时调用。
//	即便不调用，进程退出时 TCP 连接断开，
//	PostgreSQL 也会自动释放该会话持有的 advisory lock。
func (e *LeaderElector) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.session == nil {
		return
	}
	// 销毁连接：进程退出时 TCP 连接断开，
	// PostgreSQL 也会自动释放该会话持有的 advisory lock，
	// 但显式销毁更干净——不把带锁状态的连接留给池子。
	_ = e.session.Close(context.Background())
	e.session = nil
}
