/**
 * 对账报表页。
 *
 * 说明：
 *   - 两级视图：期间列表 → 期间详情（快照表 + 差异列表）。
 *   - 对账 = 将外部导入的上游供应商账单与本地 usage 记录逐模型比对。
 *   - IMPORTANT: 导入账单是唯一入口，账单文本由用户粘贴外部账单原文，
 *     页面绝不从本地 usage 生成账单（禁止自对账红线）。
 */

import { useEffect, useState } from 'react'
import {
  fetchReconciliationDetail,
  fetchReconciliationDiffs,
  fetchReconciliationPeriods,
  importUpstreamBill,
} from '../api/reconciliation'
import {
  createReconciliationSchedule,
  deleteReconciliationSchedule,
  exportReconciliationCSV,
  fetchReconciliationSchedules,
} from '../api/reconciliationExport'
import type {
  DiffPage,
  ImportBillResult,
  ReconciliationDetail,
  ReconciliationPeriod,
  ReconciliationSchedule,
} from '../api/types'
import { formatCents, formatNumber, formatTime } from '../components/Charts'
import { useAuth } from '../auth/AuthContext'

/** 差异类型的中文显示名。 */
const DIFF_TYPE_LABELS: Record<string, string> = {
  local_missing: '本地缺失',
  upstream_missing: '上游缺失',
  token_mismatch: 'Token 不一致',
  amount_mismatch: '金额不一致',
}

/** 周期状态的中文显示名。 */
const STATUS_LABELS: Record<string, string> = {
  pending: '待执行',
  running: '执行中',
  completed: '已完成',
  failed: '失败',
}

/**
 * 把「分」格式化成带正负号的金额文本。
 *
 * 参数说明：
 *   - fen: [number] 金额差额，单位「分」
 *
 * 返回说明：
 *   - [string] 如 "+¥1.20" / "-¥0.30" / "¥0.00"
 */
function formatSignedCents(fen: number): string {
  const sign = fen > 0 ? '+' : ''
  return `${sign}${formatCents(fen)}`
}

/**
 * 渲染周期状态标签。
 *
 * 参数说明：
 *   - status: [string] 周期状态
 *
 * 返回说明：
 *   - [JSX.Element] 标签元素
 */
function statusTag(status: string) {
  if (status === 'completed') {
    return <span className="tag ok">{STATUS_LABELS.completed}</span>
  }
  if (status === 'failed') {
    return <span className="tag danger">{STATUS_LABELS.failed}</span>
  }
  if (status === 'running') {
    return <span className="tag warn">{STATUS_LABELS.running}</span>
  }
  return <span className="tag">{STATUS_LABELS[status] ?? status}</span>
}

/**
 * 渲染差异类型标签。
 *
 * 参数说明：
 *   - diffType: [string] 差异类型
 *
 * 返回说明：
 *   - [JSX.Element] 标签元素
 */
function diffTypeTag(diffType: string) {
  const label = DIFF_TYPE_LABELS[diffType] ?? diffType
  if (diffType === 'local_missing' || diffType === 'amount_mismatch') {
    return <span className="tag danger">{label}</span>
  }
  if (diffType === 'token_mismatch') {
    return <span className="tag warn">{label}</span>
  }
  return <span className="tag">{label}</span>
}

/**
 * ReconciliationPage 是对账报表页组件。
 */
export default function ReconciliationPage() {
  const { hasPermission } = useAuth()
  const canWrite = hasPermission('cost:reconcile:write')

  // ---- 期间列表状态 ----
  const [periods, setPeriods] = useState<ReconciliationPeriod[]>([])
  const [listLoading, setListLoading] = useState(true)
  const [listError, setListError] = useState('')

  // ---- 期间详情状态（selectedId 非空即进入详情视图）----
  const [selectedId, setSelectedId] = useState<number | null>(null)
  const [detail, setDetail] = useState<ReconciliationDetail | null>(null)
  const [detailLoading, setDetailLoading] = useState(false)
  const [detailError, setDetailError] = useState('')

  // ---- 差异明细分页状态 ----
  const [diffPageData, setDiffPageData] = useState<DiffPage | null>(null)
  const [diffLoading, setDiffLoading] = useState(false)
  const [diffPage, setDiffPage] = useState(1)

  // ---- 导出状态 ----
  const [exporting, setExporting] = useState(false)

  // ---- 定时调度状态 ----
  const [schedules, setSchedules] = useState<ReconciliationSchedule[]>([])
  const [scheduleLoading, setScheduleLoading] = useState(true)
  const [showSchedule, setShowSchedule] = useState(false)
  const [savingSchedule, setSavingSchedule] = useState(false)
  const [formSchedule, setFormSchedule] = useState({
    name: '',
    period_offset_days: 0,
    day_of_month: 1,
    run_hour: 2,
    source_name: '',
    bill_source_url: '',
    bill_source_file: '',
  })

  // ---- 导入账单表单状态 ----
  const [showImport, setShowImport] = useState(false)
  const [formPeriodStart, setFormPeriodStart] = useState('')
  const [formPeriodEnd, setFormPeriodEnd] = useState('')
  const [formSourceName, setFormSourceName] = useState('')
  const [formBillContent, setFormBillContent] = useState('')
  const [formBillFormat, setFormBillFormat] = useState('')
  const [importing, setImporting] = useState(false)
  const [importResult, setImportResult] = useState<ImportBillResult | null>(
    null,
  )

  /**
   * 加载期间列表。
   */
  function loadPeriods() {
    setListLoading(true)
    setListError('')
    // NOTE: 不传租户——后端按登录令牌锁定租户（P0 安全约定）。
    fetchReconciliationPeriods(undefined, 100)
      .then((data) => setPeriods(data))
      .catch((err) => setListError((err as Error).message))
      .finally(() => setListLoading(false))
  }

  /**
   * 加载指定期间的详情与差异明细第一页。
   *
   * 参数说明：
   *   - periodId: [number] 对账周期 ID
   */
  function openDetail(periodId: number) {
    setSelectedId(periodId)
    setDetailLoading(true)
    setDetailError('')
    setDiffPage(1)
    fetchReconciliationDetail(periodId)
      .then((data) => setDetail(data))
      .catch((err) => {
        setDetail(null)
        setDetailError((err as Error).message)
      })
      .finally(() => setDetailLoading(false))
  }

  // 首次进入加载期间列表。
  useEffect(() => {
    let cancelled = false
    setListLoading(true)
    // NOTE: 不传租户——后端按登录令牌锁定租户（P0 安全约定）。
    fetchReconciliationPeriods(undefined, 100)
      .then((data) => {
        if (!cancelled) {
          setPeriods(data)
        }
      })
      .catch((err) => {
        if (!cancelled) {
          setListError((err as Error).message)
        }
      })
      .finally(() => {
        if (!cancelled) {
          setListLoading(false)
        }
      })
    return () => {
      cancelled = true
    }
  }, [])

  // 首次进入加载定时调度规则。
  useEffect(() => {
    loadSchedules()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  // 详情视图下，页码变化时重新拉取差异明细。
  useEffect(() => {
    if (selectedId === null) {
      return
    }
    let cancelled = false
    setDiffLoading(true)
    fetchReconciliationDiffs(selectedId, { page: diffPage, page_size: 20 })
      .then((data) => {
        if (!cancelled) {
          setDiffPageData(data)
        }
      })
      .catch((err) => {
        if (!cancelled) {
          setDetailError((err as Error).message)
        }
      })
      .finally(() => {
        if (!cancelled) {
          setDiffLoading(false)
        }
      })
    return () => {
      cancelled = true
    }
  }, [selectedId, diffPage])

  /**
   * 提交导入账单表单。
   *
   * 异常情况：
   *   - 表单校验失败：前端提示，不发请求
   *   - 后端 422（账单为空 / 解析失败）：展示后端错误信息
   */
  function submitImport() {
    if (!formPeriodStart || !formPeriodEnd || !formBillContent.trim()) {
      setImportResult(null)
      setListError('请填写周期起止时间，并粘贴外部账单原文（bill_content 必填）')
      return
    }
    setImporting(true)
    setListError('')
    setImportResult(null)
    importUpstreamBill({
      period_start: formPeriodStart,
      period_end: formPeriodEnd,
      source_name: formSourceName,
      bill_content: formBillContent,
      bill_format: formBillFormat || undefined,
    })
      .then((result) => {
        // 导入成功：展示结果并刷新期间列表，方便直接点开新周期。
        setImportResult(result)
        setFormBillContent('')
        setShowImport(false)
        loadPeriods()
      })
      .catch((err) => setListError((err as Error).message))
      .finally(() => setImporting(false))
  }

  /**
   * 加载定时调度规则列表。
   *
   * 异常情况：
   *   - 后端错误：写入 listError
   */
  function loadSchedules() {
    setScheduleLoading(true)
    // NOTE: 不传租户——后端按登录令牌锁定租户（P0 安全约定）。
    fetchReconciliationSchedules(undefined)
      .then((data) => setSchedules(data))
      .catch((err) => setListError((err as Error).message))
      .finally(() => setScheduleLoading(false))
  }

  /**
   * 提交新建定时调度规则。
   *
   * 异常情况：
   *   - 后端 422（字段越界）：展示后端错误信息
   */
  function submitSchedule() {
    setSavingSchedule(true)
    setListError('')
    createReconciliationSchedule(formSchedule)
      .then(() => {
        setShowSchedule(false)
        setFormSchedule({
          name: '',
          period_offset_days: 0,
          day_of_month: 1,
          run_hour: 2,
          source_name: '',
          bill_source_url: '',
          bill_source_file: '',
        })
        loadSchedules()
      })
      .catch((err) => setListError((err as Error).message))
      .finally(() => setSavingSchedule(false))
  }

  /**
   * 删除定时调度规则。
   *
   * 参数说明：
   *   - scheduleId: [number] 规则 ID
   */
  function removeSchedule(scheduleId: number) {
    setListError('')
    deleteReconciliationSchedule(scheduleId)
      .then(() => loadSchedules())
      .catch((err) => setListError((err as Error).message))
  }

  /**
   * 导出当前对账周期的报表 CSV。
   *
   * 参数说明：
   *   - section: [string] 导出区块：diffs / snapshot / all
   *
   * 异常情况：
   *   - 后端 403/404 等：展示后端错误信息
   */
  function doExport(section: string) {
    if (selectedId === null) {
      return
    }
    setExporting(true)
    setDetailError('')
    exportReconciliationCSV(selectedId, { section })
      .catch((err) => setDetailError((err as Error).message))
      .finally(() => setExporting(false))
  }

  // ---- 详情视图 ----
  if (selectedId !== null) {    return (
      <div>
        <h1 className="page-title">成本对账 · 期间详情</h1>
        <p className="page-desc">
          把上游账单和本地用量逐个模型比对，找出差异。
        </p>

        {detailError && <div className="alert error">{detailError}</div>}

        {detailLoading ? (
          <div className="empty">加载中…</div>
        ) : detail ? (
          <>
            <div className="grid grid-stats">
              <div className="stat">
                <div className="stat-label">周期</div>
                <div className="stat-value">
                  {formatTime(detail.period.period_start)} ~{' '}
                  {formatTime(detail.period.period_end)}
                </div>
              </div>
              <div className="stat">
                <div className="stat-label">状态</div>
                <div className="stat-value">
                  {statusTag(detail.period.status)}
                </div>
              </div>
              <div className="stat">
                <div className="stat-label">差异条数</div>
                <div className="stat-value">{detail.period.diff_count}</div>
              </div>
              <div className="stat">
                <div className="stat-label">金额差额（上游-本地）</div>
                <div className="stat-value">
                  {formatSignedCents(detail.period.amount_diff_fen)}
                </div>
              </div>
            </div>

            {/* 差异类型统计卡片 */}
            <div className="grid grid-stats">
              {Object.entries(detail.diff_stats).map(([type, count]) => (
                <div className="stat" key={type}>
                  <div className="stat-label">
                    {DIFF_TYPE_LABELS[type] ?? type}
                  </div>
                  <div className="stat-value">{count}</div>
                </div>
              ))}
            </div>

            <div className="card">
              <div className="card-title">每个模型的账对得怎么样</div>
              {detail.snapshots.length === 0 ? (
                <div className="empty">
                  这个周期没有留下模型快照。通常是导入账单时本地还没有对应的调用记录，
                  或者这个周期根本没跑过对账。
                </div>
              ) : (
                <div style={{ overflowX: 'auto' }}>
                  <table>
                    <thead>
                      <tr>
                        <th>模型</th>
                        <th>本地条数</th>
                        <th>上游条数</th>
                        <th>本地 Token</th>
                        <th>上游 Token</th>
                        <th>本地金额</th>
                        <th>上游金额</th>
                        <th>Token 差</th>
                        <th>金额差</th>
                      </tr>
                    </thead>
                    <tbody>
                      {detail.snapshots.map((s) => (
                        <tr key={s.model_slug}>
                          <td>{s.model_slug}</td>
                          <td>{s.local_count}</td>
                          <td>{s.upstream_count}</td>
                          <td>{formatNumber(s.local_tokens)}</td>
                          <td>{formatNumber(s.upstream_tokens)}</td>
                          <td>{formatCents(s.local_amount_fen)}</td>
                          <td>{formatCents(s.upstream_amount_fen)}</td>
                          <td>{s.token_diff}</td>
                          <td>{formatSignedCents(s.amount_diff_fen)}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </div>

            <div className="card">
              <div className="card-title">
                差异明细（共 {diffPageData?.total ?? 0} 条）
              </div>
              {diffLoading ? (
                <div className="empty">加载中…</div>
              ) : !diffPageData || diffPageData.items.length === 0 ? (
                <div className="empty">
                  没有差异明细——这一期上游账单和本地用量完全对得上，账是准的。
                </div>
              ) : (
                <>
                  <div style={{ overflowX: 'auto' }}>
                    <table>
                      <thead>
                        <tr>
                          <th>类型</th>
                          <th>模型</th>
                          <th>请求 ID</th>
                          <th>本地 Token</th>
                          <th>上游 Token</th>
                          <th>金额差</th>
                          <th>说明</th>
                        </tr>
                      </thead>
                      <tbody>
                        {diffPageData.items.map((d) => (
                          <tr key={d.id}>
                            <td>{diffTypeTag(d.diff_type)}</td>
                            <td>{d.model_slug || '-'}</td>
                            <td className="mono">
                              {d.request_id || '-'}
                            </td>
                            <td>{formatNumber(d.local_tokens)}</td>
                            <td>{formatNumber(d.upstream_tokens)}</td>
                            <td>{formatSignedCents(d.amount_diff_fen)}</td>
                            <td>{d.detail}</td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                  {/* 分页控件：与总条数换算总页数 */}
                  <div style={{ marginTop: 8, display: 'flex', gap: 8 }}>
                    <button
                      className="btn sm"
                      disabled={diffPage <= 1 || diffLoading}
                      onClick={() => setDiffPage(diffPage - 1)}
                    >
                      上一页
                    </button>
                    <span>
                      第 {diffPageData.page} /{' '}
                      {Math.max(
                        1,
                        Math.ceil(diffPageData.total / diffPageData.page_size),
                      )}{' '}
                      页
                    </span>
                    <button
                      className="btn sm"
                      disabled={
                        diffPage >=
                          Math.ceil(
                            diffPageData.total / diffPageData.page_size,
                          ) || diffLoading
                      }
                      onClick={() => setDiffPage(diffPage + 1)}
                    >
                      下一页
                    </button>
                  </div>
                </>
              )}
            </div>

            {/* 导出区：导出的是全量数据，不受页面分页上限约束 */}
            <div className="card">
              <div className="card-title">
                导出报表
                <span className="card-title-sub">
                  导出为 CSV，可直接用 Excel 打开核账
                </span>
              </div>
              <div className="stat-hint" style={{ marginBottom: 12 }}>
                导出是全量的，不受下方差异明细分页（每页 20 条）限制——
                财务核账少一条差异就意味着少核销一笔账。
              </div>
              <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
                <button
                  className="btn"
                  disabled={exporting}
                  onClick={() => doExport('diffs')}
                >
                  {exporting ? '导出中…' : '导出差异明细 CSV'}
                </button>
                <button
                  className="btn"
                  disabled={exporting}
                  onClick={() => doExport('snapshot')}
                >
                  导出模型汇总 CSV
                </button>
                <button
                  className="btn primary"
                  disabled={exporting}
                  onClick={() => doExport('all')}
                >
                  导出完整报表 CSV
                </button>
              </div>
            </div>

            <button
              className="btn"
              onClick={() => {
                // 返回列表：清空详情状态，避免残留旧数据闪现。
                setSelectedId(null)
                setDetail(null)
                setDiffPageData(null)
                setDetailError('')
              }}
            >
              返回期间列表
            </button>
          </>
        ) : (
          <div className="empty">
            找不到这个对账周期了——它可能已被删除。点「返回期间列表」重新选一个。
          </div>
        )}
      </div>
    )
  }

  // ---- 期间列表视图 ----
  return (
    <div>
      <h1 className="page-title">成本对账</h1>
      <p className="page-desc">
        把上游账单和本地用量逐个模型比对，找出差异。
      </p>

      {listError && <div className="alert error">{listError}</div>}

      {/* 导入结果提示：仅在有结果且无错误时展示 */}
      {importResult && !listError && (
        <div className="alert">
          对账完成：解析 {importResult.parsed_count} 条账单，发现{' '}
          {importResult.diff_count} 条差异，金额差额{' '}
          {formatSignedCents(importResult.amount_diff_fen)}。
          {importResult.unparsed_count > 0 && (
            <> 有 {importResult.unparsed_count} 行未能解析。</>
          )}
        </div>
      )}

      {canWrite && (
        <div style={{ marginBottom: 12 }}>
          {!showImport ? (
            <button className="btn" onClick={() => setShowImport(true)}>
              导入上游账单
            </button>
          ) : (
            <div className="card">
              <div className="card-title">导入上游账单并触发对账</div>
              {/* IMPORTANT: 账单内容必须来自外部导入，禁止从本地 usage 生成 */}
              <div style={{ display: 'grid', gap: 8, maxWidth: 560 }}>
                <label>
                  周期起始（含）
                  <input
                    type="date"
                    value={formPeriodStart}
                    onChange={(e) => setFormPeriodStart(e.target.value)}
                  />
                </label>
                <label>
                  周期结束（不含）
                  <input
                    type="date"
                    value={formPeriodEnd}
                    onChange={(e) => setFormPeriodEnd(e.target.value)}
                  />
                </label>
                <label>
                  账单来源标识（如：供应商A-12月账单）
                  <input
                    type="text"
                    value={formSourceName}
                    onChange={(e) => setFormSourceName(e.target.value)}
                  />
                </label>
                <label>
                  账单格式（留空自动识别）
                  <select
                    value={formBillFormat}
                    onChange={(e) => setFormBillFormat(e.target.value)}
                  >
                    <option value="">自动识别</option>
                    <option value="csv">CSV</option>
                    <option value="json">JSON</option>
                  </select>
                </label>
                <label>
                  账单原文（从供应商账单文件粘贴，必填）
                  <textarea
                    rows={8}
                    value={formBillContent}
                    onChange={(e) => setFormBillContent(e.target.value)}
                    placeholder={'model,request_id,timestamp,input_tokens,...\ndoubao-pro,req-001,2026-12-01T00:00:00Z,1200,...'}
                  />
                </label>
              </div>
              <div style={{ marginTop: 12, display: 'flex', gap: 8 }}>
                <button
                  className="btn"
                  disabled={importing}
                  onClick={submitImport}
                >
                  {importing ? '对账中…' : '提交并对账'}
                </button>
                <button
                  className="btn sm"
                  disabled={importing}
                  onClick={() => setShowImport(false)}
                >
                  取消
                </button>
              </div>
            </div>
          )}
        </div>
      )}

      <div className="card">
        <div className="card-title">对账期间（{periods.length}）</div>
        {listLoading ? (
          <div className="empty">加载中…</div>
        ) : periods.length === 0 ? (
          <div className="empty">
            还没有对账周期。点上方「导入上游账单」导入一份账单，
            系统会自动建周期并完成首次对账。
          </div>
        ) : (
          <div style={{ overflowX: 'auto' }}>
            <table>
              <thead>
                <tr>
                  <th>周期</th>
                  <th>状态</th>
                  <th>来源</th>
                  <th>本地条数</th>
                  <th>上游条数</th>
                  <th>Token 差（上游-本地）</th>
                  <th>金额差（上游-本地）</th>
                  <th>差异计数</th>
                  <th>完成时间</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                {periods.map((p) => (
                  <tr key={p.id}>
                    <td>
                      {formatTime(p.period_start)} ~ {formatTime(p.period_end)}
                    </td>
                    <td>{statusTag(p.status)}</td>
                    <td>{p.source_name || '-'}</td>
                    <td>{p.local_count}</td>
                    <td>{p.upstream_count}</td>
                    <td>{p.token_diff}</td>
                    <td>{formatSignedCents(p.amount_diff_fen)}</td>
                    <td>{p.diff_count}</td>
                    <td>{formatTime(p.completed_at)}</td>
                    <td>
                      <button
                        className="btn sm"
                        onClick={() => openDetail(p.id)}
                      >
                        查看
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>
      <div className="card" style={{ marginTop: 18 }}>
        <div className="card-title">
          自动对账计划（{schedules.length}）
          <span className="card-title-sub">
            到点自动拉外部账单并对账
          </span>
        </div>
        {/* IMPORTANT: 调度器绝不用本地 usage 生成账单——那叫自对账，
            自己跟自己核对永远对得上，对账就失去意义。
            没配账单来源时，调度器只标记待对账，等人工上传。 */}
        <div className="stat-hint" style={{ marginBottom: 12 }}>
          账单得从外部来（填账单链接，或上传本地账单文件）。
          没填账单来源时，到点只会把这个账期标成「待对账」，等你手工上传账单。
        </div>

        {canWrite && (
          <div style={{ marginBottom: 12 }}>
            {!showSchedule ? (
              <button
                className="btn"
                onClick={() => setShowSchedule(true)}
              >
                新建定时调度
              </button>
            ) : (
              <div className="card">
                <div className="card-title">新建定时调度</div>
                <div
                  style={{
                    display: 'grid',
                    gap: 8,
                    maxWidth: 560,
                  }}
                >
                  <label>
                    规则名称
                    <input
                      type="text"
                      placeholder="如：供应商A-月度对账"
                      value={formSchedule.name}
                      onChange={(e) =>
                        setFormSchedule({ ...formSchedule, name: e.target.value })
                      }
                    />
                  </label>
                  <label>
                    账期偏移（0 = 上个月，1 = 上上个月）
                    <input
                      type="number"
                      min={0}
                      max={12}
                      value={formSchedule.period_offset_days}
                      onChange={(e) =>
                        setFormSchedule({
                          ...formSchedule,
                          period_offset_days: Number(e.target.value),
                        })
                      }
                    />
                  </label>
                  <label>
                    每月触发日（1-28）
                    <input
                      type="number"
                      min={1}
                      max={28}
                      value={formSchedule.day_of_month}
                      onChange={(e) =>
                        setFormSchedule({
                          ...formSchedule,
                          day_of_month: Number(e.target.value),
                        })
                      }
                    />
                  </label>
                  <label>
                    触发时刻（0-23 点）
                    <input
                      type="number"
                      min={0}
                      max={23}
                      value={formSchedule.run_hour}
                      onChange={(e) =>
                        setFormSchedule({
                          ...formSchedule,
                          run_hour: Number(e.target.value),
                        })
                      }
                    />
                  </label>
                  <label>
                    账单来源标识
                    <input
                      type="text"
                      placeholder="如：供应商A-月度账单"
                      value={formSchedule.source_name}
                      onChange={(e) =>
                        setFormSchedule({
                          ...formSchedule,
                          source_name: e.target.value,
                        })
                      }
                    />
                  </label>
                  <label>
                    外部账单 URL（可选）
                    <input
                      type="text"
                      placeholder="https://supplier.example.com/bill.csv"
                      value={formSchedule.bill_source_url}
                      onChange={(e) =>
                        setFormSchedule({
                          ...formSchedule,
                          bill_source_url: e.target.value,
                        })
                      }
                    />
                  </label>
                  <label>
                    本地账单文件路径（可选）
                    <input
                      type="text"
                      placeholder="/data/bills/supplier-a-2026-12.csv"
                      value={formSchedule.bill_source_file}
                      onChange={(e) =>
                        setFormSchedule({
                          ...formSchedule,
                          bill_source_file: e.target.value,
                        })
                      }
                    />
                  </label>
                </div>
                <div style={{ marginTop: 12, display: 'flex', gap: 8 }}>
                  <button
                    className="btn primary"
                    disabled={savingSchedule}
                    onClick={submitSchedule}
                  >
                    {savingSchedule ? '保存中…' : '保存规则'}
                  </button>
                  <button
                    className="btn sm"
                    disabled={savingSchedule}
                    onClick={() => setShowSchedule(false)}
                  >
                    取消
                  </button>
                </div>
              </div>
            )}
          </div>
        )}

        {scheduleLoading ? (
          <div className="empty">加载中…</div>
        ) : schedules.length === 0 ? (
          <div className="empty">
            还没有定时调度规则。加一条就能让系统按月自动拉账单、自动对账，不用手动导入。
          </div>
        ) : (
          <div style={{ overflowX: 'auto' }}>
            <table>
              <thead>
                <tr>
                  <th>名称</th>
                  <th>账期</th>
                  <th>触发时刻</th>
                  <th>账单来源</th>
                  <th>状态</th>
                  <th>上次执行</th>
                  <th>下次执行</th>
                  {canWrite && <th>操作</th>}
                </tr>
              </thead>
              <tbody>
                {schedules.map((s) => (
                  <tr key={s.id}>
                    <td>{s.name || `规则 ${s.id}`}</td>
                    <td>
                      {s.period_offset_days === 0
                        ? '上个月'
                        : `往前 ${s.period_offset_days} 个月`}
                    </td>                    <td>
                      每月 {s.day_of_month} 日 {String(s.run_hour).padStart(2, '0')}:00
                    </td>
                    <td>
                      {s.bill_source_url ? (
                        <span className="mono">{s.bill_source_url}</span>
                      ) : s.bill_source_file ? (
                        <span className="mono">{s.bill_source_file}</span>
                      ) : (
                        <span className="tag warn">人工上传</span>
                      )}
                    </td>
                    <td>
                      {s.enabled ? (
                        <span className="tag ok">启用</span>
                      ) : (
                        <span className="tag">已停用</span>
                      )}
                    </td>
                    <td>
                      {s.last_status
                        ? `${s.last_status}${
                            s.last_error ? `（${s.last_error}）` : ''
                          }`
                        : '未执行'}
                    </td>
                    <td>{formatTime(s.next_run_at)}</td>
                    {canWrite && (
                      <td>
                        <button
                          className="btn sm danger"
                          onClick={() => removeSchedule(s.id)}
                        >
                          删除
                        </button>
                      </td>
                    )}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>
    </div>
  )
}
