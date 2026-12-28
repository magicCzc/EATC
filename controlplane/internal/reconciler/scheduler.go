// Package reconciler 提供控制面侧的对账定时调度后台任务。
//
// 说明：
//
//	调度器做的事只有一件：到点了，把「该对账的账期」标记为待对账，
//	并在能取到外部账单时自动完成比对。
//
//	IMPORTANT: 严禁在这里用本地 usage_records 聚合出账单再对账——
//	那叫「自对账」，自己跟自己核对永远对得上，
//	对账的价值恰恰在于发现本地账本与上游账单之间的差异。
//	所以取不到外部账单时，调度器只标记待对账状态，
//	等待人工上传账单，绝不代造数据。
package reconciler

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// defaultTickInterval 是调度器扫描周期。
//
// 说明：
//
//	10 分钟一轮足够——对账本身是月度动作，
//	扫描太频繁只是徒增数据库压力。
const defaultTickInterval = 10 * time.Minute

// maxBillSize 是外部账单文件的最大字节数（64 MB）。
//
// 说明：
//
//	防御性上限：账单解析会把整个文件读进内存，
//	不设上限可能被超大响应拖垮控制面。
const maxBillSize = 64 << 20

// Scheduler 是对账定时调度器。
type Scheduler struct {
	// db 是数据库句柄。
	db *store.DB
	// log 是结构化日志器。
	log *slog.Logger
	// interval 是扫描周期。
	interval time.Duration
	// httpClient 是取外部账单用的客户端。
	httpClient *http.Client
}

// NewScheduler 创建对账调度器。
//
// 参数说明：
//   - db: [*store.DB] 数据库句柄
//   - log: [*slog.Logger] 日志器
//   - interval: [time.Duration] 扫描周期，小于等于 0 时用默认值
//
// 返回说明：
//   - [*Scheduler] 调度器实例
func NewScheduler(
	db *store.DB, log *slog.Logger, interval time.Duration,
) *Scheduler {
	if interval <= 0 {
		interval = defaultTickInterval
	}
	return &Scheduler{
		db:       db,
		log:      log,
		interval: interval,
		httpClient: &http.Client{
			// 取账单设超时：外部服务不可达时不能一直挂着。
			Timeout: 60 * time.Second,
		},
	}
}

// Start 启动调度器后台任务。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - [func()] 停止函数，调用后终止调度循环（进程退出时同步等待收尾）
//
// 使用示例：
//
//	>>> scheduler := reconciler.NewScheduler(db, log, 0)
//	>>> stop := scheduler.Start()
//	>>> defer stop()
//
// 说明：
//
//	模式对齐 alerter.StartAlertEvaluator：
//	独立 goroutine + time.NewTicker，失败仅记日志不退出；
//	服务关闭时通过 ctx 取消，done 通道同步等待收尾。
func (s *Scheduler) Start() func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)
		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()

		// 启动即先跑一轮，避免重启后白等一个周期。
		s.runOnce(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.runOnce(ctx)
			}
		}
	}()

	return func() {
		cancel()
		<-done
	}
}

// runOnce 执行一轮调度扫描。
//
// 参数说明：
//   - ctx: [context.Context] 上下文（取消时中断本轮）
//
// 处理流程：
//
//  1. 加载全部启用的调度规则；
//  2. 逐条判断是否到期（next_run_at 已过）；
//  3. 到期的规则按其账期偏移算出目标账期，
//     能取到外部账单就跑对账，取不到就标记待对账。
//
// 异常情况：
//
//	单条规则失败只记 Warn 并继续下一条，
//	一条坏数据不应让整轮调度停摆。
func (s *Scheduler) runOnce(ctx context.Context) {
	rules, err := s.db.ListReconciliationSchedules(ctx, 0)
	if err != nil {
		s.log.Warn("对账调度扫描失败：加载规则出错", "error", err)
		return
	}
	if len(rules) == 0 {
		return
	}

	now := time.Now()
	for i := range rules {
		rule := rules[i]
		if !rule.Enabled || rule.NextRunAt == nil {
			continue
		}
		if rule.NextRunAt.After(now) {
			continue
		}
		s.executeRule(ctx, &rule, now)
	}
}

// executeRule 执行一条到期的调度规则。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - rule: *[store.ReconciliationSchedule] 到期的规则
//   - now: [time.Time] 当前时间
//
// 说明：
//
//	无论成功失败，都会把 next_run_at 推到下一个月——
//	避免一条坏规则每个周期都重试刷日志。
func (s *Scheduler) executeRule(
	ctx context.Context, rule *store.ReconciliationSchedule, now time.Time,
) {
	periodStart, periodEnd := resolveSchedulePeriod(rule, now)

	// 先把 next_run_at 推进去，保证即使本次失败也不会死循环重试。
	nextRun := computeNextRun(rule, now)
	rule.NextRunAt = &nextRun
	rule.LastRunAt = &now

	// 取外部账单：两个来源都没配时只标记待对账。
	content, err := s.fetchBill(ctx, rule)
	if err != nil {
		rule.LastStatus = "skipped"
		rule.LastError = fmt.Sprintf("未取到外部账单，等待人工上传：%v", err)
		s.log.Info("对账调度：未取到外部账单，已标记待对账",
			"schedule_id", rule.ID, "period_start", periodStart,
			"period_end", periodEnd, "reason", err)
		if err := s.db.UpdateReconciliationSchedule(ctx, rule); err != nil {
			s.log.Warn("更新对账调度状态失败", "error", err,
				"schedule_id", rule.ID)
		}
		return
	}

	// 走与人工导入完全相同的对账入口，保证两条路径口径一致。
	result, err := s.db.ImportBillAndReconcile(ctx, &store.ImportBillRequest{
		TenantID:    rule.TenantID,
		PeriodStart: periodStart,
		PeriodEnd:   periodEnd,
		SourceName:  rule.SourceName,
		TriggerType: "scheduled",
		Currency:    rule.Currency,
		Content:     content,
	})
	if err != nil {
		rule.LastStatus = "failed"
		rule.LastError = err.Error()
		s.log.Warn("对账调度：自动对账失败", "error", err,
			"schedule_id", rule.ID, "period_start", periodStart)
	} else {
		rule.LastStatus = "success"
		rule.LastError = ""
		s.log.Info("对账调度：自动对账完成",
			"schedule_id", rule.ID, "period_id", result.PeriodID,
			"parsed_count", result.ParsedCount, "diff_count", result.DiffCount)
	}

	if err := s.db.UpdateReconciliationSchedule(ctx, rule); err != nil {
		s.log.Warn("更新对账调度状态失败", "error", err,
			"schedule_id", rule.ID)
	}
}

// fetchBill 取外部账单内容。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - rule: *[store.ReconciliationSchedule] 调度规则
//
// 返回说明：
//   - [[]byte] 账单原始内容
//   - [error] 取不到时的错误
//
// 说明：
//
//	两个来源都不配时返回错误——
//	这不是故障，而是「账单需要人工上传」的正常状态。
func (s *Scheduler) fetchBill(
	ctx context.Context, rule *store.ReconciliationSchedule,
) ([]byte, error) {
	switch {
	case strings.TrimSpace(rule.BillSourceURL) != "":
		return s.fetchBillFromURL(ctx, rule.BillSourceURL)
	case strings.TrimSpace(rule.BillSourceFile) != "":
		return s.fetchBillFromFile(rule.BillSourceFile)
	default:
		return nil, fmt.Errorf("未配置外部账单来源（bill_source_url / bill_source_file）")
	}
}

// fetchBillFromURL 从外部地址下载账单。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - url: [string] 账单地址
//
// 返回说明：
//   - [[]byte] 账单原始内容
//   - [error] 下载失败时的错误
//
// 异常情况：
//   - HTTP 状态非 2xx：返回错误
//   - 内容超过 maxBillSize：返回错误，防止超大响应拖垮控制面
func (s *Scheduler) fetchBillFromURL(
	ctx context.Context, url string,
) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("构造账单请求失败: %w", err)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载账单失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("下载账单失败：HTTP %d", resp.StatusCode)
	}
	// 限制读取上限：超出即报错，不把超大响应读进内存。
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBillSize+1))
	if err != nil {
		return nil, fmt.Errorf("读取账单内容失败: %w", err)
	}
	if len(data) > maxBillSize {
		return nil, fmt.Errorf("账单内容超过上限 %d 字节", maxBillSize)
	}
	return data, nil
}

// fetchBillFromFile 从本地文件读取账单。
//
// 参数说明：
//   - path: [string] 文件路径
//
// 返回说明：
//   - [[]byte] 账单原始内容
//   - [error] 读取失败时的错误
func (s *Scheduler) fetchBillFromFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("读取账单文件失败: %w", err)
	}
	if info.Size() > maxBillSize {
		return nil, fmt.Errorf("账单文件超过上限 %d 字节", maxBillSize)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取账单文件失败: %w", err)
	}
	return data, nil
}

// resolveSchedulePeriod 计算规则对应的账期区间。
//
// 参数说明：
//   - rule: [*store.ReconciliationSchedule] 调度规则
//   - now: [time.Time] 当前时间
//
// 返回说明：
//   - [time.Time] 账期起始（月初，含）
//   - [time.Time] 账期结束（下月初，不含）
//
// 说明：
//
//	账期是自然月。period_offset_days 为 0 表示「上个月」，
//	1 表示「上上个月」，用于上游账单延迟到达的场景。
func resolveSchedulePeriod(
	rule *store.ReconciliationSchedule, now time.Time,
) (time.Time, time.Time) {
	// 取当月 1 号，再回退 (offset+1) 个月即为目标账期的起始月。
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	offsetMonths := rule.PeriodOffsetDays + 1
	periodStart := monthStart.AddDate(0, -offsetMonths, 0)
	periodEnd := periodStart.AddDate(0, 1, 0)
	return periodStart, periodEnd
}

// computeNextRun 计算下次触发时间。
//
// 参数说明：
//   - rule: [*store.ReconciliationSchedule] 调度规则
//   - now: [time.Time] 当前时间
//
// 返回说明：
//   - [time.Time] 下次触发时间
//
// 说明：
//
//	取「下个月的 day_of_month/run_hour」；
//	若该时刻已过（说明本月就该跑但错过了），顺延到再下个月。
func computeNextRun(
	rule *store.ReconciliationSchedule, now time.Time,
) time.Time {
	next := time.Date(now.Year(), now.Month(), rule.DayOfMonth,
		rule.RunHour, 0, 0, 0, now.Location())
	if !next.After(now) {
		next = next.AddDate(0, 1, 0)
	}
	return next
}
