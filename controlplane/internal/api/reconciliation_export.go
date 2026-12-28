// 本文件实现对账报表的 CSV 导出接口。
//
// 说明：
//
//	CSV 导出与其他对账接口有两个关键差异：
//	  1. 响应不走 writeOK 包装——writeOK 会把内容包成 JSON，
//	     而文件下载需要直接写响应头与响应体，
//	     否则浏览器拿到的是一段 JSON 文本而不是文件；
//	  2. 用 encoding/csv 而不是手工拼字符串——
//	     差异说明里可能带逗号、引号甚至换行，
//	     手工拼接会让财务用 Excel 打开时整个表格串行。
package api

import (
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// csvFilenameTimestamp 是导出文件名里的时间戳格式。
//
// 说明：
//
//	文件名带时间戳，避免同一天多次导出互相覆盖。
const csvFilenameTimestamp = "20060102-150405"

// 导出报表的三个区块标识。
const (
	// exportSectionDiffs 是差异明细区块。
	exportSectionDiffs = "diffs"
	// exportSectionSnapshot 是按模型汇总区块。
	exportSectionSnapshot = "snapshot"
	// exportSectionAll 是两个区块都导出。
	exportSectionAll = "all"
)

// handleExportPeriod 导出对账周期报表（CSV）。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - period_id: [int64] 对账周期 ID
//
// 查询参数：
//   - section: [string] 导出区块：diffs（差异明细，默认）/ snapshot（模型汇总）/ all（全部）
//   - diff_type: [string] 差异类型过滤，空表示不限
//   - model: [string] 模型标识过滤，空表示不限
//   - tenant_id: [int64] 仅平台管理员可显式指定
//
// 返回说明：
//   - [200] CSV 文件（Content-Type: text/csv）
//   - [401] 未认证；[403] 权限不足或越权租户
//   - [422] 路径参数不合法；[500] 服务内部错误
//
// 使用示例：
//
//	>>> GET /api/v1/reconciliation/periods/12/export?section=all
//	>>> Content-Disposition: attachment; filename="reconciliation-12-all-20261225-101500.csv"
//
// 说明：
//
//	导出是全量的，不受页面分页上限（200 条）约束——
//	财务核账少一条差异就意味着少核销一笔账，漏数据比慢更严重。
func (h *reconciliationHandler) handleExportPeriod(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	periodID, err := strconv.ParseInt(r.PathValue("period_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 period_id 不是合法整数", requestID)
		return
	}

	// 租户边界校验与页面查询保持同一硬边界。
	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权访问该企业数据", requestID)
		return
	}

	q := r.URL.Query()
	section := q.Get("section")
	if section == "" {
		section = exportSectionDiffs
	}
	if section != exportSectionDiffs && section != exportSectionSnapshot &&
		section != exportSectionAll {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"section 只支持 diffs / snapshot / all", requestID)
		return
	}

	// 差异类型过滤只对差异明细区块有意义。
	diffType := q.Get("diff_type")
	if section == exportSectionSnapshot {
		diffType = ""
	}

	// 先确认周期存在且属于当前可访问范围，
	// 否则会导出一个空文件，用户误以为「没有差异」。
	detail, err := h.db.GetReconciliationPeriod(r.Context(), periodID, tenantID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, CodeNotFound,
				"对账周期不存在", requestID)
			return
		}
		h.log.Error("查询对账周期失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	period := detail.Period

	var diffs []store.ReconciliationDiff
	var snapshots []store.ReconciliationSnapshot
	if section == exportSectionDiffs || section == exportSectionAll {
		diffs, err = h.db.ExportReconciliationDiffs(r.Context(), periodID,
			tenantID, diffType, q.Get("model"))
		if err != nil {
			h.log.Error("导出对账差异明细失败", "error", err)
			writeError(w, http.StatusInternalServerError, CodeInternal,
				"服务内部错误", requestID)
			return
		}
	}
	if section == exportSectionSnapshot || section == exportSectionAll {
		snapshots, err = h.db.ExportReconciliationSnapshots(r.Context(),
			periodID, tenantID)
		if err != nil {
			h.log.Error("导出对账快照失败", "error", err)
			writeError(w, http.StatusInternalServerError, CodeInternal,
				"服务内部错误", requestID)
			return
		}
	}

	// 先写响应头再写内容：一旦开始写 body 就不能改头。
	filename := fmt.Sprintf("reconciliation-%d-%s-%s.csv",
		periodID, section, time.Now().Format(csvFilenameTimestamp))
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf("attachment; filename=%q", filename))
	// IMPORTANT: 必须写 UTF-8 BOM，否则 Excel 打开中文会乱码。
	// 这是财务场景的硬要求——导出的表格是给人用 Excel 核账的。
	if _, err := w.Write([]byte{0xEF, 0xBB, 0xBF}); err != nil {
		h.log.Warn("写入 CSV BOM 失败", "error", err)
		return
	}

	writer := csv.NewWriter(w)
	if err := writeReconciliationCSV(writer, period, section, diffs, snapshots); err != nil {
		// NOTE: 写到这里响应头已经发出去了，
		// 不能再改状态码，只能记日志——此时客户端拿到的是不完整文件。
		h.log.Error("写出对账 CSV 失败", "error", err)
		return
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		h.log.Error("刷新对账 CSV 失败", "error", err)
		return
	}

	h.log.Info("对账报表已导出",
		"period_id", periodID, "section", section,
		"diff_rows", len(diffs), "snapshot_rows", len(snapshots),
		"tenant_id", tenantID, "operator", p.Username)

	// 导出属于数据出域动作，留审计痕迹。
	h.auditReconciliation(r, p, tenantID,
		"reconciliation.export_csv", "reconciliation_period",
		strconv.FormatInt(periodID, 10),
		fmt.Sprintf("导出对账报表 section=%s diff_rows=%d snapshot_rows=%d",
			section, len(diffs), len(snapshots)))
}

// writeReconciliationCSV 把对账数据写成 CSV。
//
// 参数说明：
//   - writer: [*csv.Writer] CSV 写入器
//   - period: [store.ReconciliationPeriod] 周期信息（写在文件头）
//   - section: [string] 导出区块
//   - diffs: [[]store.ReconciliationDiff] 差异明细
//   - snapshots: [[]store.ReconciliationSnapshot] 模型汇总
//
// 返回说明：
//   - [error] 写入失败时的错误
//
// 说明：
//
//	文件结构：先是周期信息表头（人看的元信息），
//	然后是各数据区块的表头 + 数据行。
//	金额统一用「元」输出（保留两位小数），比「分」更符合财务阅读习惯；
//	内部仍用整数分计算，避免浮点误差。
func writeReconciliationCSV(
	writer *csv.Writer,
	period store.ReconciliationPeriod,
	section string,
	diffs []store.ReconciliationDiff,
	snapshots []store.ReconciliationSnapshot,
) error {
	// ---- 周期信息表头 ----
	header := [][]string{
		{"对账周期报表"},
		{"周期ID", strconv.FormatInt(period.ID, 10)},
		{"账期起", formatExportTime(period.PeriodStart)},
		{"账期止", formatExportTime(period.PeriodEnd)},
		{"状态", period.Status},
		{"来源", period.SourceName},
		{"币种", period.Currency},
		{"本地条数", strconv.Itoa(period.LocalCount)},
		{"上游条数", strconv.Itoa(period.UpstreamCount)},
		{"Token差", strconv.FormatInt(period.TokenDiff, 10)},
		{"金额差(元)", fenToYuan(period.AmountDiffFen)},
		{"差异条数", strconv.Itoa(period.DiffCount)},
		{"导出时间", time.Now().Format("2006-01-02 15:04:05")},
		{},
	}
	for _, row := range header {
		if err := writer.Write(row); err != nil {
			return fmt.Errorf("写周期表头失败: %w", err)
		}
	}

	// ---- 模型汇总区块 ----
	if section == exportSectionSnapshot || section == exportSectionAll {
		snapshotHeader := []string{
			"模型", "本地条数", "本地Token", "本地金额(元)",
			"上游条数", "上游Token", "上游金额(元)",
			"Token差", "金额差(元)", "币种",
		}
		if err := writer.Write(snapshotHeader); err != nil {
			return fmt.Errorf("写模型汇总表头失败: %w", err)
		}
		for _, s := range snapshots {
			row := []string{
				s.ModelSlug,
				strconv.Itoa(s.LocalCount),
				strconv.FormatInt(s.LocalTokens, 10),
				fenToYuan(s.LocalAmountFen),
				strconv.Itoa(s.UpstreamCount),
				strconv.FormatInt(s.UpstreamTokens, 10),
				fenToYuan(s.UpstreamAmountFen),
				strconv.FormatInt(s.TokenDiff, 10),
				fenToYuan(s.AmountDiffFen),
				s.Currency,
			}
			if err := writer.Write(row); err != nil {
				return fmt.Errorf("写模型汇总行失败: %w", err)
			}
		}
		if err := writer.Write([]string{}); err != nil {
			return fmt.Errorf("写空行失败: %w", err)
		}
	}

	// ---- 差异明细区块 ----
	if section == exportSectionDiffs || section == exportSectionAll {
		diffHeader := []string{
			"差异类型", "模型", "请求号", "本地用量ID",
			"本地Token", "本地金额(元)",
			"上游Token", "上游金额(元)",
			"Token差", "金额差(元)", "币种", "差异说明",
		}
		if err := writer.Write(diffHeader); err != nil {
			return fmt.Errorf("写差异明细表头失败: %w", err)
		}
		for _, diff := range diffs {
			row := []string{
				diff.DiffType,
				diff.ModelSlug,
				diff.RequestID,
				strconv.FormatInt(diff.UsageID, 10),
				strconv.FormatInt(diff.LocalTokens, 10),
				fenToYuan(diff.LocalAmountFen),
				strconv.FormatInt(diff.UpstreamTokens, 10),
				fenToYuan(diff.UpstreamAmountFen),
				strconv.FormatInt(diff.TokenDiff, 10),
				fenToYuan(diff.AmountDiffFen),
				diff.Currency,
				diff.Detail,
			}
			if err := writer.Write(row); err != nil {
				return fmt.Errorf("写差异明细行失败: %w", err)
			}
		}
	}

	return nil
}

// fenToYuan 把「分」换算成「元」文本。
//
// 参数说明：
//   - fen: [int64] 金额，单位「分」
//
// 返回说明：
//   - [string] 元金额文本，保留两位小数
//
// 说明：
//
//	用整数运算而非浮点数除法，避免 0.1 元这类金额出现
//	0.10000000000000001 这样的尾巴。
func fenToYuan(fen int64) string {
	sign := ""
	if fen < 0 {
		sign = "-"
		fen = -fen
	}
	return fmt.Sprintf("%s%d.%02d", sign, fen/100, fen%100)
}

// formatExportTime 把时间格式化成导出用的文本。
//
// 参数说明：
//   - t: [time.Time] 时间
//
// 返回说明：
//   - [string] 格式化后的时间文本
func formatExportTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("2006-01-02 15:04:05")
}
