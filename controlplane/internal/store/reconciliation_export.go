// 本文件实现对账报表的导出数据访问层。
//
// 说明：
//
//	对账差异明细的 CSV 导出与页面查询共用同一张表，
//	但两者在「条数上限」上的语义完全不同：
//	  - 页面查询是给人看的，分页是对的（一次只看一页）；
//	  - 导出是给财务对账用的，必须拿到全量——
//	    少一条差异就意味着少核销一笔账，漏数据比慢更严重。
//	所以这里单独提供不分页的查询，而不是复用 ListReconciliationDiffs
//	再循环翻页（那样既有 200 条上限的语义歧义，也多打很多次数据库）。
package store

import (
	"context"
	"fmt"
)

// ExportReconciliationDiffs 导出对账差异明细（全量，不分页）。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - periodID: [int64] 对账周期 ID
//   - tenantID: [int64] 租户 ID，0 表示不限
//   - diffType: [string] 差异类型过滤，空表示不限
//   - modelSlug: [string] 模型标识过滤，空表示不限
//
// 返回说明：
//   - [error] 执行失败时的错误
//
// 说明：
//
//	租户过滤沿用页面查询的折叠写法：
//	($2 = 0 OR tenant_id = $2)——平台级周期的 tenant_id 为 NULL，
//	写成 tenant_id = $2 会让平台级周期永远查不到。
func (d *DB) ExportReconciliationDiffs(
	ctx context.Context,
	periodID, tenantID int64,
	diffType, modelSlug string,
) ([]ReconciliationDiff, error) {
	const listQuery = `
SELECT id, diff_type, model_slug, request_id, usage_id,
       local_tokens, local_amount, upstream_tokens, upstream_amount,
       token_diff, amount_diff, currency, detail
FROM reconciliation_diffs
WHERE period_id = $1
  AND ($2 = 0 OR tenant_id = $2)
  AND ($3 = '' OR diff_type = $3)
  AND ($4 = '' OR model_slug = $4)
ORDER BY id`

	rows, err := d.pool.Query(ctx, listQuery, periodID, tenantID,
		diffType, modelSlug)
	if err != nil {
		return nil, fmt.Errorf("导出对账差异明细失败: %w", err)
	}
	defer rows.Close()

	out := make([]ReconciliationDiff, 0, 256)
	for rows.Next() {
		var diff ReconciliationDiff
		var localAmount, upstreamAmount, amountDiff float64
		if err := rows.Scan(&diff.ID, &diff.DiffType, &diff.ModelSlug,
			&diff.RequestID, &diff.UsageID, &diff.LocalTokens, &localAmount,
			&diff.UpstreamTokens, &upstreamAmount, &diff.TokenDiff,
			&amountDiff, &diff.Currency, &diff.Detail); err != nil {
			return nil, fmt.Errorf("扫描对账差异明细失败: %w", err)
		}
		// 金额统一换算成「分」整数，避免导出时丢精度。
		diff.LocalAmountFen = fenFromNumeric(localAmount)
		diff.UpstreamAmountFen = fenFromNumeric(upstreamAmount)
		diff.AmountDiffFen = fenFromNumeric(amountDiff)
		out = append(out, diff)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历对账差异明细失败: %w", err)
	}
	return out, nil
}

// ExportReconciliationSnapshots 导出对账快照（按模型汇总，全量）。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - periodID: [int64] 对账周期 ID
//   - tenantID: [int64] 租户 ID，0 表示不限
//
// 返回说明：
//   - [error] 执行失败时的错误
func (d *DB) ExportReconciliationSnapshots(
	ctx context.Context,
	periodID, tenantID int64,
) ([]ReconciliationSnapshot, error) {
	const listQuery = `
SELECT model_slug, local_count, local_tokens, local_amount,
       upstream_count, upstream_tokens, upstream_amount,
       token_diff, amount_diff, currency
FROM reconciliation_snapshots
WHERE period_id = $1
  AND ($2 = 0 OR tenant_id = $2)
ORDER BY model_slug`

	rows, err := d.pool.Query(ctx, listQuery, periodID, tenantID)
	if err != nil {
		return nil, fmt.Errorf("导出对账快照失败: %w", err)
	}
	defer rows.Close()

	out := make([]ReconciliationSnapshot, 0, 64)
	for rows.Next() {
		var snap ReconciliationSnapshot
		var localAmount, upstreamAmount, amountDiff float64
		if err := rows.Scan(&snap.ModelSlug, &snap.LocalCount,
			&snap.LocalTokens, &localAmount, &snap.UpstreamCount,
			&snap.UpstreamTokens, &upstreamAmount, &snap.TokenDiff,
			&amountDiff, &snap.Currency); err != nil {
			return nil, fmt.Errorf("扫描对账快照失败: %w", err)
		}
		snap.LocalAmountFen = fenFromNumeric(localAmount)
		snap.UpstreamAmountFen = fenFromNumeric(upstreamAmount)
		snap.AmountDiffFen = fenFromNumeric(amountDiff)
		out = append(out, snap)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历对账快照失败: %w", err)
	}
	return out, nil
}
