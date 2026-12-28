// Package alerter 提供控制面侧的告警评估后台任务。
//
// 说明：
//
//	当前实现预算用量阈值预警（budget_usage）：
//	周期比对「主体当日加权 Token 用量」与「预算合并限额」，
//	超过规则阈值时写入 alerts 表（同规则同日去重）。
package alerter

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// alertEvalInterval 是预算预警评估周期。
//
// 说明：
//
//	5 分钟一轮对「预算用量 80% 预警」场景足够及时；
//	同规则同日由数据库唯一索引去重，周期短不会刷屏。
const alertEvalInterval = 5 * time.Minute

// StartAlertEvaluator 启动预算阈值评估后台任务。
//
// 参数说明：
//   - db: [*store.DB] 数据库句柄
//   - log: [*slog.Logger] 日志器
//   - notifier: [Notifier] 外部通知器，为 nil 时只落库不外发
//
// 返回说明：
//   - [func()] 停止函数，调用后终止评估循环（进程退出时同步等待收尾）
//
// 使用示例：
//
//	>>> stop := alerter.StartAlertEvaluator(db, log, nil)
//	>>> defer stop()
//
// 说明：
//
//	模式对齐 gateway 的 ticker 后台任务（httpsource）：
//	  - 独立 goroutine + time.NewTicker，失败仅记日志不退出；
//	  - 服务关闭时通过 ctx 取消，done 通道同步等待收尾。
//	评估口径见 store.LoadBudgetEvalRows 的注释：
//	控制面按「当日累计加权 Token / 预算合并限额」做提前量预警，
//	硬拒绝仍由数据面 Redis 桶（约 20 分钟滚动窗口、per-class）执行。
func StartAlertEvaluator(db *store.DB, log *slog.Logger, notifier Notifier) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)
		ticker := time.NewTicker(alertEvalInterval)
		defer ticker.Stop()

		// 启动即先跑一轮，避免最长等 5 分钟才产生第一批告警。
		evaluateBudgetAlerts(ctx, db, log, notifier)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				evaluateBudgetAlerts(ctx, db, log, notifier)
			}
		}
	}()

	return func() {
		cancel()
		<-done
	}
}

// evaluateBudgetAlerts 执行一轮预算阈值评估。
//
// 参数说明：
//   - ctx: [context.Context] 上下文（取消时中断本轮评估）
//   - db: [*store.DB] 数据库句柄
//   - log: [*slog.Logger] 日志器
//   - notifier: [Notifier] 外部通知器，为 nil 时只落库不外发
//
// 处理流程：
//
//  1. 加载全部启用的 budget_usage 规则（含预算合并限额与计价权重）；
//  2. 逐规则查询主体当日原始 Token 用量；
//  3. 加权用量 / 限额 >= 阈值% 时写入告警事件（同规则同日去重），
//     新写入的事件再推送到外部 Webhook。
//
// 异常情况：
//
//	单条规则失败只记 Warn 并继续下一条，
//	一条坏数据不应让整轮评估停摆。
func evaluateBudgetAlerts(ctx context.Context, db *store.DB, log *slog.Logger, notifier Notifier) {
	rows, err := db.LoadBudgetEvalRows(ctx)
	if err != nil {
		log.Warn("预算预警评估失败：加载规则出错", "error", err)
		return
	}
	if len(rows) == 0 {
		return
	}

	// dayKey 是当天标记（本地时区），写入 alerts.day_key 做同日去重。
	dayKey := time.Now().Format("20060102")
	fired := 0
	for _, r := range rows {
		// 限额为 0 表示该主体没有有效限额（或全部预算为不限额），
		// 除零保护：跳过评估。
		if r.LimitSum <= 0 {
			continue
		}

		usage, err := db.LoadDayUsage(ctx, r.TenantID, r.SubjectType, r.SubjectID)
		if err != nil {
			log.Warn("预算预警评估失败：查询用量出错",
				"rule_id", r.RuleID, "error", err)
			continue
		}

		// 加权口径对齐 budgets.weights：
		//   weighted = input*wInput + output*wOutput + cached*wCached
		// 权重缺省时回退 1/1/0（与 0003 的 weights 默认值一致）。
		wInput := weightOf(r.Weights, "input", 1)
		wOutput := weightOf(r.Weights, "output", 1)
		wCached := weightOf(r.Weights, "cached", 0)
		weighted := usage.InputTokens*wInput + usage.OutputTokens*wOutput +
			usage.CachedTokens*wCached

		// 触发条件：加权用量达到 阈值% × 合并限额。
		// 全程 int64 运算，先乘后除避免浮点误差。
		threshold := r.LimitSum * int64(r.ThresholdPct) / 100
		if weighted < threshold {
			continue
		}

		detail := map[string]any{
			"subject_type":   r.SubjectType,
			"subject_id":     r.SubjectID,
			"threshold_pct":  r.ThresholdPct,
			"limit_amount":   r.LimitSum,
			"input_tokens":   usage.InputTokens,
			"output_tokens":  usage.OutputTokens,
			"cached_tokens":  usage.CachedTokens,
			"weighted_usage": weighted,
			"usage_pct":      int(weighted * 100 / r.LimitSum),
		}
		inserted, err := db.RecordAlertEvent(ctx, r.RuleID, r.TenantID,
			fmt.Sprintf("预算用量达到 %d%%", r.ThresholdPct),
			r.Severity, detail, dayKey)
		if err != nil {
			log.Warn("预算预警评估失败：写入告警出错",
				"rule_id", r.RuleID, "error", err)
			continue
		}
		if inserted {
			fired++
			log.Info("预算阈值告警已触发",
				"rule_id", r.RuleID,
				"tenant_id", r.TenantID,
				"subject", fmt.Sprintf("%s/%d", r.SubjectType, r.SubjectID),
				"usage_pct", detail["usage_pct"])

			// 推送外部通知。
			//
			// IMPORTANT: 只在「新写入」时推送——
			// 同规则同日去重，若去重命中仍推送，
			// 收告警的群会在一整天里收到几十条重复消息。
			//
			// 外发失败只记 Warn：告警已经在库里，
			// 通知渠道故障不应影响评估流程继续运行。
			if notifier != nil {
				// usagePct 从 detail 取值并做类型断言保护：
				// detail 是 map[string]any，断言失败不应让整轮评估崩掉。
				usagePct, _ := detail["usage_pct"].(int)
				payload := WebhookPayload{
					Title: fmt.Sprintf("预算用量达到 %d%%", r.ThresholdPct),
					Content: fmt.Sprintf("租户 %d 的 %s/%d 用量已达限额的 %d%%",
						r.TenantID, r.SubjectType, r.SubjectID, usagePct),
					Severity:  r.Severity,
					TenantID:  r.TenantID,
					RuleID:    r.RuleID,
					Subject:   fmt.Sprintf("%s/%d", r.SubjectType, r.SubjectID),
					UsagePct:  usagePct,
					Timestamp: time.Now().Format(time.RFC3339),
				}
				if err := notifier.Notify(ctx, payload); err != nil {
					log.Warn("告警外发失败", "rule_id", r.RuleID, "error", err)
				}
			}
		}
	}
	if fired > 0 {
		log.Info("本轮预算预警评估完成", "rules", len(rows), "fired", fired)
	}
}

// weightOf 从权重集合取指定键的整数值。
//
// 参数说明：
//   - weights: [map[string]any] 权重集合（来自 budgets.weights JSONB）
//   - key: [string] 键名（input/output/cached）
//   - fallback: [int64] 键缺失或类型不符时的回退值
//
// 返回说明：
//   - [int64] 权重值
//
// 说明：
//
//	JSONB 反序列化后数字统一是 float64，
//	这里统一转 int64，异常输入静默回退，不让一条脏权重中断评估。
func weightOf(weights map[string]any, key string, fallback int64) int64 {
	v, ok := weights[key]
	if !ok {
		return fallback
	}
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	default:
		return fallback
	}
}
