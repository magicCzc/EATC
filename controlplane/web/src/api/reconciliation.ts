/**
 * 对账报表 API 调用。
 *
 * 说明：
 *   - 对账 = 把外部导入的上游供应商账单与本地 usage 记录逐模型比对。
 *   - 账单必须由调用方提交（bill_content 文本），服务端绝不代生成。
 */

import { apiFetch, queryString } from './client'
import type {
  DiffPage,
  ImportBillResult,
  ReconciliationDetail,
  ReconciliationPeriod,
} from './types'

/**
 * 导入上游账单并触发对账。
 *
 * 参数说明：
 *   - params: [object] 请求参数
 *     - tenant_id: [number] 租户 ID，0 表示平台级
 *     - period_start: [string] 周期起始（含），RFC3339 或 YYYY-MM-DD
 *     - period_end: [string] 周期结束（不含），RFC3339 或 YYYY-MM-DD
 *     - source_name: [string] 账单来源标识（如供应商名 + 账期）
 *     - bill_content: [string] 账单文件原始文本（CSV 或 JSON），必填
 *     - bill_format: [string] 账单格式：csv / json，缺省自动识别
 *     - currency: [string] 结算币种，缺省 CNY
 *
 * 返回说明：
 *   - [Promise<ImportBillResult>] 对账完成结果
 *
 * 使用示例：
 *   const result = await importUpstreamBill({
 *     tenant_id: 0,
 *     period_start: '2026-12-01',
 *     period_end: '2026-12-02',
 *     source_name: '供应商A-12月账单',
 *     bill_content: 'model,request_id,timestamp,...\n...',
 *   })
 *
 * 异常情况：
 *   - bill_content 为空：后端返回 422（禁止自对账红线）
 *   - 账单解析失败：后端返回 422，不落任何数据
 */
export function importUpstreamBill(params: {
  tenant_id?: number
  period_start: string
  period_end: string
  source_name: string
  bill_content: string
  bill_format?: string
  currency?: string
}): Promise<ImportBillResult> {
  return apiFetch<ImportBillResult>('/api/v1/reconciliation/bills', {
    method: 'POST',
    body: JSON.stringify({
      tenant_id: params.tenant_id,
      period_start: params.period_start,
      period_end: params.period_end,
      source_name: params.source_name,
      bill_content: params.bill_content,
      bill_format: params.bill_format || undefined,
      currency: params.currency || undefined,
    }),
  })
}

/**
 * 分页列出对账期间。
 *
 * 参数说明：
 *   - tenantId: [number] 可选租户 ID；不传由后端按登录令牌锁定，
 *     仅平台管理员可显式指定（P0 安全约定：租户主体传参会被拒绝）
 *   - limit: [number] 行数上限（服务端封顶 200）
 *
 * 返回说明：
 *   - [Promise<ReconciliationPeriod[]>] 周期列表
 */
export function fetchReconciliationPeriods(
  tenantId?: number,
  limit = 50,
): Promise<ReconciliationPeriod[]> {
  return apiFetch<ReconciliationPeriod[]>(
    `/api/v1/reconciliation/periods${queryString({
      tenant_id: tenantId,
      limit,
    })}`,
  )
}

/**
 * 读取单个对账期间详情（含快照与差异统计）。
 *
 * 参数说明：
 *   - periodId: [number] 对账周期 ID
 *   - tenantId: [number] 租户 ID，0 表示全平台
 *
 * 返回说明：
 *   - [Promise<ReconciliationDetail>] 周期详情
 *
 * 异常情况：
 *   - 周期不存在或越权：ApiError（404/403）
 */
export function fetchReconciliationDetail(
  periodId: number,
  tenantId = 0,
): Promise<ReconciliationDetail> {
  return apiFetch<ReconciliationDetail>(
    `/api/v1/reconciliation/periods/${periodId}${queryString({
      tenant_id: tenantId,
    })}`,
  )
}

/**
 * 分页列出指定周期的差异明细。
 *
 * 参数说明：
 *   - periodId: [number] 对账周期 ID
 *   - params: [object] 过滤与分页参数
 *     - diff_type: [string] 差异类型过滤，空表示不限
 *     - model: [string] 模型标识过滤，空表示不限
 *     - page: [number] 页码，从 1 开始
 *     - page_size: [number] 每页条数（服务端封顶 200）
 *   - tenantId: [number] 租户 ID，0 表示全平台
 *
 * 返回说明：
 *   - [Promise<DiffPage>] 差异明细分页
 */
export function fetchReconciliationDiffs(
  periodId: number,
  params: {
    diff_type?: string
    model?: string
    page?: number
    page_size?: number
  },
  tenantId = 0,
): Promise<DiffPage> {
  return apiFetch<DiffPage>(
    `/api/v1/reconciliation/periods/${periodId}/diffs${queryString({
      tenant_id: tenantId,
      diff_type: params.diff_type,
      model: params.model,
      page: params.page,
      page_size: params.page_size,
    })}`,
  )
}
