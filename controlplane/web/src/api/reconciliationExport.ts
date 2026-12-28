/**
 * 对账报表导出与定时调度的 API 调用。
 *
 * 说明：
 *   - CSV 下载不能走 apiFetch：apiFetch 强制把响应体当 JSON 解析，
 *     遇到 CSV 会抛「响应解析失败」。所以这里用裸 fetch + blob 下载；
 *   - 定时调度规则管的是「每月几号自动对账哪个账期」，
 *     账单内容仍必须来自外部来源（URL / 本地文件 / 人工上传）。
 */

import { apiFetch, getAccessToken, queryString } from './client'
import type { ReconciliationSchedule } from './types'

/**
 * 导出对账周期报表（CSV）并触发浏览器下载。
 *
 * 参数说明：
 *   - periodId: [number] 对账周期 ID
 *   - params: [object] 查询条件
 *     - section: [string] 导出区块：diffs（默认）/ snapshot / all
 *     - diff_type: [string] 差异类型过滤，空表示不限
 *     - model: [string] 模型标识过滤，空表示不限
 *     - tenant_id: [number] 仅平台管理员可显式指定
 *
 * 返回说明：
 *   - [Promise<void>] 下载触发完成
 *
 * 使用示例：
 *   await exportReconciliationCSV(12, { section: 'all' })
 *
 * 异常情况：
 *   - 401：令牌过期，提示重新登录
 *   - 403：越权租户
 *   - 404：对账周期不存在
 *
 * 说明：
 *
 *   导出是全量的，不受页面分页上限（200 条）约束——
 *   财务核账少一条差异就意味着少核销一笔账。
 */
export async function exportReconciliationCSV(
  periodId: number,
  params: {
    section?: string
    diff_type?: string
    model?: string
    tenant_id?: number
  } = {},
): Promise<void> {
  const query = queryString({
    section: params.section,
    diff_type: params.diff_type,
    model: params.model,
    tenant_id: params.tenant_id,
  })
  const path = `/api/v1/reconciliation/periods/${periodId}/export${query}`

  const token = getAccessToken()
  const headers: Record<string, string> = {}
  if (token) {
    headers.Authorization = `Bearer ${token}`
  }

  const resp = await fetch(path, { headers })
  if (!resp.ok) {
    // 错误响应仍是 JSON 包装体，尝试读出后端给的消息。
    let message = `导出失败（HTTP ${resp.status}）`
    try {
      const payload = (await resp.json()) as { message?: string }
      if (payload.message) {
        message = payload.message
      }
    } catch {
      // 响应体不是 JSON，保留默认消息。
    }
    throw new Error(message)
  }

  // 从 Content-Disposition 取后端给的文件名；
  // 取不到时用前端拼的名字，保证用户至少拿到一个可辨识的文件。
  const disposition = resp.headers.get('Content-Disposition') ?? ''
  const matched = /filename="([^"]+)"/.exec(disposition)
  const filename = matched ? matched[1] : `reconciliation-${periodId}.csv`

  const blob = await resp.blob()
  const url = URL.createObjectURL(blob)
  const anchor = document.createElement('a')
  anchor.href = url
  anchor.download = filename
  document.body.appendChild(anchor)
  anchor.click()
  document.body.removeChild(anchor)
  // NOTE: 必须 revoke，否则 blob 会一直占着内存直到页面刷新。
  URL.revokeObjectURL(url)
}

/**
 * 查询对账定时调度规则列表。
 *
 * 参数说明：
 *   - tenantId: [number] 可选租户 ID；不传由后端按登录令牌锁定
 *
 * 返回说明：
 *   - [Promise<ReconciliationSchedule[]] 规则列表
 */
export function fetchReconciliationSchedules(
  tenantId?: number,
): Promise<ReconciliationSchedule[]> {
  return apiFetch<ReconciliationSchedule[]>(
    `/api/v1/reconciliation/schedules${queryString({ tenant_id: tenantId })}`,
  )
}

/**
 * 创建对账定时调度规则。
 *
 * 参数说明：
 *   - params: [object] 规则内容
 *
 * 返回说明：
 *   - [Promise<ReconciliationSchedule>] 创建后的规则
 */
export function createReconciliationSchedule(params: {
  tenant_id?: number
  name: string
  period_offset_days: number
  day_of_month: number
  run_hour: number
  bill_source_url?: string
  bill_source_file?: string
  source_name?: string
  currency?: string
  enabled?: boolean
}): Promise<ReconciliationSchedule> {
  return apiFetch<ReconciliationSchedule>('/api/v1/reconciliation/schedules', {
    method: 'POST',
    body: JSON.stringify(params),
  })
}

/**
 * 更新对账定时调度规则。
 *
 * 参数说明：
 *   - scheduleId: [number] 规则 ID
 *   - params: [object] 规则内容
 *
 * 返回说明：
 *   - [Promise<ReconciliationSchedule>] 更新后的规则
 */
export function updateReconciliationSchedule(
  scheduleId: number,
  params: {
    name: string
    period_offset_days: number
    day_of_month: number
    run_hour: number
    bill_source_url?: string
    bill_source_file?: string
    source_name?: string
    currency?: string
    enabled?: boolean
  },
): Promise<ReconciliationSchedule> {
  return apiFetch<ReconciliationSchedule>(
    `/api/v1/reconciliation/schedules/${scheduleId}`,
    { method: 'PATCH', body: JSON.stringify(params) },
  )
}

/**
 * 删除对账定时调度规则。
 *
 * 参数说明：
 *   - scheduleId: [number] 规则 ID
 *
 * 返回说明：
 *   - [Promise<unknown>] 删除结果
 */
export function deleteReconciliationSchedule(
  scheduleId: number,
): Promise<unknown> {
  return apiFetch<unknown>(
    `/api/v1/reconciliation/schedules/${scheduleId}`,
    { method: 'DELETE' },
  )
}
