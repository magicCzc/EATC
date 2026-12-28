package quota

import (
	"context"
	"log/slog"
	"time"
)

// Reclaimer 是悬挂预占的后台回收任务。
//
// 【问题背景】
//
// 请求路径上会先「预占」额度（冻结），转发成功后再按真实用量「结算」。
// 但存在若干中断路径，额度被预占却永远不会结算：
//
//   - 网关进程崩溃 / 被 kill（容器滚动更新、OOM）
//   - 上游返回成功但响应体里没有 usage 字段（部分供应商会这样）
//   - 结算请求本身失败（Redis 抖动）
//
// 这些预占会一直挂在「reserved」状态，桶里的 used 只增不减。
// 后果是租户的可用预算被凭空冻结，且**只增不减**——
// 用得越久，额度泄漏越多，最终该租户彻底无法通过预算校验。
//
// 【为什么不能靠调用方释放】
//
// Release 只能释放「本次请求自己预占的那一笔」。
// 进程崩溃后根本没有调用方了，泄漏无从触发归还。
// 必须有一个独立于请求生命周期的后台任务按时间扫描。
//
// 【回收口径】
//
// 按预占记录的截止时间（deadline）扫描，而不是按「创建时间 + 固定时长」：
// deadline 已经包含上游真实耗时的信息，
// 慢请求不会在还在处理时被误回收。
//
// 扫描用 ZRANGEBYSCORE（按 score 窗口取），
// 复杂度 O(log N + limit)，与库内总 key 数无关。
type Reclaimer struct {
	// store 是额度存储。
	store Store
	// log 是日志器。
	log *slog.Logger
	// namespaces 是待回收的命名空间列表提供者。
	//
	// 说明：命名空间来自租户规则（多租户）或静态配置（单租户）。
	// 每次扫描时重新取，保证规则热更新后新增租户也能被覆盖。
	namespaces func() []string
	// interval 是扫描间隔。
	interval time.Duration
	// batchSize 是单次扫描处理的最大条数。
	batchSize int64
	// ttl 是桶的存活秒数，用于续期已回收的桶。
	ttl int64
}

// ReclaimerOptions 是回收任务的构造参数。
type ReclaimerOptions struct {
	// Store 是额度存储，必填。
	Store Store
	// Log 是日志器，必填。
	Log *slog.Logger
	// Namespaces 返回待回收的命名空间列表，必填。
	//
	// 说明：每次扫描时调用一次，因此可以直接返回注册表的当前快照，
	// 规则热更新后新增的租户会在下一轮被覆盖。
	Namespaces func() []string
	// Interval 是扫描间隔，<= 0 时取 60 秒。
	Interval time.Duration
	// BatchSize 是单次扫描处理的最大条数，<= 0 时取 200。
	BatchSize int64
	// TTL 是桶存活秒数，<= 0 时取 600。
	TTL int64
}

// NewReclaimer 创建回收任务。
//
// 参数说明：
//   - opts: 构造参数
//
// 返回说明：
//   - *Reclaimer: 回收任务实例
func NewReclaimer(opts ReclaimerOptions) *Reclaimer {
	interval := opts.Interval
	if interval <= 0 {
		interval = 60 * time.Second
	}
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = 200
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = 600
	}
	return &Reclaimer{
		store:      opts.Store,
		log:        opts.Log,
		namespaces: opts.Namespaces,
		interval:   interval,
		batchSize:  batchSize,
		ttl:        ttl,
	}
}

// Run 启动回收循环，直到 ctx 被取消。
//
// 参数说明：
//   - ctx: 上下文，取消时循环退出
//
// 返回说明：
//   - 无
//
// 说明：
//
//	启动时立即跑一轮，不等第一个间隔。
//	网关重启后，之前崩溃遗留的悬挂预占应该尽快归还，
//	而不是再等一个周期。
//
// 使用示例：
//
//	go reclaimer.Run(ctx)
func (r *Reclaimer) Run(ctx context.Context) {
	r.sweep(ctx)

	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.sweep(ctx)
		}
	}
}

// sweep 执行一轮扫描。
//
// 参数说明：
//   - ctx: 上下文
//
// 返回说明：
//   - 无
func (r *Reclaimer) sweep(ctx context.Context) {
	namespaces := r.namespaces()
	for _, ns := range namespaces {
		if ns == "" {
			continue
		}
		// 单个命名空间失败不影响其他命名空间——
		// 否则一个租户的 Redis 异常会拖垮全局回收。
		count, refund, err := r.store.ReclaimNamespace(ctx, ns, r.batchSize, r.ttl)
		if err != nil {
			// 回收失败是可观测但不致命的：
			// 额度只是暂时没归还，下一轮还会再试。
			r.log.Warn("悬挂预占回收失败",
				"namespace", ns, "error", err)
			continue
		}
		if count > 0 {
			r.log.Info("已回收悬挂预占",
				"namespace", ns, "count", count, "refund", refund)
		}
	}
}
