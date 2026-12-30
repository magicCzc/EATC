/**
 * 用量与成本合并页（P1 IA 重组：原「用量分析 / 成本明细 / 调用流水」3 页合一）。
 *
 * 结构设计：
 *   - 上半区：聚合视图——筛选条 + 汇总指标 + 趋势图 + 分模型明细表；
 *   - 下半区：流水视图——Tab 切换「调用流水 / 成本流水」两张分页表。
 *   - 数据源不变：/usage/stats、/requests/events、/cost/records。
 */

import { useEffect, useMemo, useState } from 'react'
import {
  fetchCostRecords,
  fetchRequestAttempts,
  fetchRequestEvents,
  fetchUsageStats,
} from '../api/manage'
import type { AttemptStep, CostRecord, RequestEvent } from '../api/types'
import { formatCents, formatNumber, formatTime, LineChart } from '../components/Charts'
import CollapsibleAlert from '../components/CollapsibleAlert'
import Pager from '../components/Pager'
import {
  TimeRangePicker,
  timeRangeParams,
  type TimeRangeKey,
} from '../components/TimeRangePicker'
import { useAsyncData, usePagedList } from '../hooks/useData'

/** PAGE_SIZE 是流水区每页条数。 */
const PAGE_SIZE = 50

/** FlowTab 是流水区的两个页签。 */
type FlowTab = 'requests' | 'costs'

/**
 * UsageCostPage 是用量与成本合并页组件。
 */
export default function UsageCostPage() {
  // ==== 聚合区状态 ====
  // range 时间范围档位：统一用 TimeRangePicker，粒度由档位自动决定。
  const [range, setRange] = useState<TimeRangeKey>('7d')
  const [model, setModel] = useState('')

  const rangeParams = useMemo(() => timeRangeParams(range), [range])

  const { data: stats, loading, error } = useAsyncData(
    () =>
      fetchUsageStats({
        interval: rangeParams.interval,
        model: model || undefined,
        from: rangeParams.from,
      }),
    [rangeParams.from, rangeParams.interval, model],
  )

  // 按时间桶聚合所有模型，得到整体趋势。
  const trend = useMemo(() => {
    if (!stats) {
      return { labels: [] as string[], tokens: [] as number[], errors: [] as number[] }
    }
    const map = new Map<string, { tokens: number; errors: number }>()
    stats.summary.forEach((row) => {
      const cur = map.get(row.bucket) ?? { tokens: 0, errors: 0 }
      cur.tokens += row.total_tokens
      cur.errors += row.error_count
      map.set(row.bucket, cur)
    })
    const entries = [...map.entries()].sort((a, b) => a[0].localeCompare(b[0]))
    return {
      labels: entries.map(([b]) => b),
      tokens: entries.map(([, v]) => v.tokens),
      errors: entries.map(([, v]) => v.errors),
    }
  }, [stats])

  // 模型筛选下拉：从统计结果里取去重后的模型名。
  const modelOptions = useMemo(() => {
    if (!stats) {
      return [] as string[]
    }
    return [...new Set(stats.summary.map((r) => r.model_slug))].filter(Boolean)
  }, [stats])

  // failedRequests 是当前时间范围内的失败请求总数。
  const failedRequests = useMemo(() => {
    if (!stats) {
      return 0
    }
    return stats.summary.reduce((sum, row) => sum + row.error_count, 0)
  }, [stats])

  // failedRatio 是失败率（百分比，整数）。
  //
  // WHY 用整数百分比：给用户看「失败 23%」比「失败 0.2314」有用，
  // 小数点后的精度是给机器看的，不是给人看的。
  const failedRatio = useMemo(() => {
    const total = stats?.total_requests ?? 0
    if (total === 0) {
      return 0
    }
    return Math.round((failedRequests / total) * 1000) / 10
  }, [stats, failedRequests])

  // topFailedModels 是失败最多的模型（最多 5 个），用于告警条明细。
  const topFailedModels = useMemo(() => {
    if (!stats) {
      return [] as { slug: string; failed: number; total: number }[]
    }
    const map = new Map<string, { slug: string; failed: number; total: number }>()
    stats.summary.forEach((row) => {
      const slug = row.model_slug || '(未指定)'
      const cur = map.get(slug) ?? { slug, failed: 0, total: 0 }
      cur.failed += row.error_count
      cur.total += row.request_count
      map.set(slug, cur)
    })
    return [...map.values()]
      .filter((m) => m.failed > 0)
      .sort((a, b) => b.failed - a.failed)
      .slice(0, 5)
  }, [stats])

  // ==== 流水区状态 ====
  const [flowTab, setFlowTab] = useState<FlowTab>('requests')

  // 调用流水的筛选：状态 + 模型名，点「查询」才生效。
  const [statusFilter, setStatusFilter] = useState('')
  const [modelFilter, setModelFilter] = useState('')
  const [appliedStatus, setAppliedStatus] = useState('')
  const [appliedModel, setAppliedModel] = useState('')

  const requestList = usePagedList<RequestEvent>(
    (limit, offset) =>
      // NOTE: 不传 tenant_id——后端按登录令牌锁定租户（P0 安全约定）。
      fetchRequestEvents({
        limit,
        offset,
        status: appliedStatus,
        model: appliedModel,
      }),
    PAGE_SIZE,
    [appliedStatus, appliedModel, flowTab],
  )

  const costList = usePagedList<CostRecord>(
    (limit, offset) => fetchCostRecords({ limit, offset }),
    PAGE_SIZE,
    [flowTab],
  )

  // ==== Fallback 降级链弹窗（P6-4）====
  // chainReq 是当前正在查看降级链的请求（null = 弹窗关闭）。
  const [chainReq, setChainReq] = useState<RequestEvent | null>(null)
  // chainSteps 是降级链明细；chainLoading/chainError 是拉取状态。
  const [chainSteps, setChainSteps] = useState<AttemptStep[]>([])
  const [chainLoading, setChainLoading] = useState(false)
  const [chainError, setChainError] = useState('')

  // openChain 打开降级链弹窗并拉取明细。
  //
  // 参数说明：
  //   - ev: [RequestEvent] 目标请求行
  //
  // 返回说明：
  //   - [void]
  //
  // 异常情况：
  //   - 拉取失败：chainError 展示错误文案，弹窗保持打开。
  const openChain = async (ev: RequestEvent) => {
    setChainReq(ev)
    setChainSteps([])
    setChainError('')
    setChainLoading(true)
    try {
      // NOTE: 与调用流水同源——后端按登录令牌锁定租户，不传 tenant_id。
      const steps = await fetchRequestAttempts(ev.request_id)
      setChainSteps(steps)
    } catch (e) {
      setChainError(e instanceof Error ? e.message : String(e))
    } finally {
      setChainLoading(false)
    }
  }

  // 本页成本合计只反映当前页，全量口径以对账页为准。
  const costTotal = costList.items.reduce(
    (sum, r) => sum + Number(r.cost_amount),
    0,
  )

  // hasLoaded 避免加载中时合计闪现 0。
  const [hasLoaded, setHasLoaded] = useState(false)
  useEffect(() => {
    if (!requestList.loading || !costList.loading) {
      setHasLoaded(true)
    }
  }, [requestList.loading, costList.loading])

  /**
   * applyFilter 应用流水筛选并回到第一页。
   */
  function applyFilter() {
    setAppliedStatus(statusFilter)
    setAppliedModel(modelFilter)
    requestList.setPage(1)
  }

  /**
   * statusTag 渲染调用状态标签。
   *
   * 参数说明：
   *   - status: [string] 事件状态
   *
   * 返回说明：
   *   - [JSX.Element] 标签元素
   */
  function statusTag(status: string) {
    if (status === 'success') {
      return <span className="tag ok">成功</span>
    }
    if (status === 'failed') {
      return <span className="tag danger">失败</span>
    }
    return <span className="tag warn">拒绝</span>
  }

  return (
    <div>
      <h1 className="page-title">用量与成本</h1>
      <p className="page-desc">
        每次调用花了多少 Token、多少钱，点表格能看单次明细。
      </p>

      {error && <div className="alert error">{error}</div>}

      {/* ===== 聚合区 ===== */}
      <div className="toolbar">
        {/* 统一时间范围选择器：粒度随档位自动切换（≤2 天按小时，否则按天）。 */}
        <TimeRangePicker value={range} onChange={setRange} />
        <div className="inline-form">
          <div className="field">
            <label htmlFor="model">模型</label>
            <select
              id="model"
              value={model}
              onChange={(e) => setModel(e.target.value)}
            >
              <option value="">全部模型</option>
              {modelOptions.map((m) => (
                <option key={m} value={m}>
                  {m}
                </option>
              ))}
            </select>
          </div>
        </div>
      </div>

      {loading ? (
        <div className="empty">加载中…</div>
      ) : (
        <>
          <div className="grid grid-stats">
            {/* KPI 分层：主指标（钱与量）用 primary 竖条标记，
                次要指标（Token 拆分）用普通样式。
                WHY：一屏 4 个同权重数字，用户不知道该先看哪个。 */}
            <div className="stat primary">
              <div className="stat-label">总请求数</div>
              <div className="stat-value">
                {formatNumber(stats?.total_requests ?? 0)}
              </div>
            </div>
            <div className="stat primary">
              <div className="stat-label">总成本</div>
              <div className="stat-value">
                {formatCents(stats?.total_cost_amount ?? 0)}
              </div>
            </div>
            <div className="stat">
              <div className="stat-label">输入 Token</div>
              <div className="stat-value">
                {formatNumber(stats?.total_input_tokens ?? 0)}
              </div>
            </div>
            <div className="stat">
              <div className="stat-label">输出 Token</div>
              <div className="stat-value">
                {formatNumber(stats?.total_output_tokens ?? 0)}
              </div>
            </div>
          </div>

          {/* ===== 问题 → 行动闭环 =====
              WHY：失败率高是「要处理的事」，不是「一个数字」。
              这里给结论 + 去哪查，否则用户只能自己盯着表格算比例。 */}
          {failedRequests > 0 && (
            <CollapsibleAlert
              tone={failedRatio >= 10 ? 'error' : 'warn'}
              title={`${formatNumber(failedRequests)} 次调用失败（占 ${failedRatio}%）`}
              detail="失败会照常计费，也会拖慢业务方。"
              action={{ label: '去查失败明细', href: '/analytics' }}
              items={topFailedModels.map(
                (m) => `${m.slug}：${m.failed} / ${m.total} 次失败`,
              )}
            />
          )}

          <div className="card" style={{ marginBottom: 18 }}>
            <div className="card-title">Token 与失败趋势</div>
            <LineChart
              labels={trend.labels}
              series={[
                { name: 'Token 数', color: '#8b5cf6', values: trend.tokens },
                { name: '失败数', color: '#f85149', values: trend.errors },
              ]}
            />
          </div>

          <div className="card" style={{ marginBottom: 18 }}>
            <div className="card-title">分模型明细</div>
            {!stats || stats.summary.length === 0 ? (
              <div className="empty">
                还没有用量数据。等业务方用密钥发过请求后，这里会显示每个模型花了多少 Token。
              </div>
            ) : (
              <div style={{ overflowX: 'auto' }}>
                <table>
                  <thead>
                    <tr>
                      <th>时间桶</th>
                      <th>模型</th>
                      <th>请求数</th>
                      <th>失败数</th>
                      <th>输入 Token</th>
                      <th>输出 Token</th>
                      <th>缓存 Token</th>
                      <th>平均延迟</th>
                      <th>P95 延迟</th>
                    </tr>
                  </thead>
                  <tbody>
                    {stats.summary.map((row, idx) => (
                      <tr key={`${row.bucket}-${row.model_slug}-${idx}`}>
                        <td className="mono">{row.bucket}</td>
                        <td>{row.model_slug || '-'}</td>
                        <td>{formatNumber(row.request_count)}</td>
                        <td>
                          {row.error_count > 0 ? (
                            <span className="tag danger">
                              {formatNumber(row.error_count)}
                            </span>
                          ) : (
                            '0'
                          )}
                        </td>
                        <td>{formatNumber(row.input_tokens)}</td>
                        <td>{formatNumber(row.output_tokens)}</td>
                        <td>{formatNumber(row.cached_tokens)}</td>
                        <td>{row.avg_latency_ms} ms</td>
                        <td>{row.p95_latency_ms} ms</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        </>
      )}

      {/* ===== 流水区：Tab 切换 ===== */}
      <div className="card">
        <div className="tabs">
          <button
            className={flowTab === 'requests' ? 'tab active' : 'tab'}
            onClick={() => setFlowTab('requests')}
          >
            调用流水
          </button>
          <button
            className={flowTab === 'costs' ? 'tab active' : 'tab'}
            onClick={() => setFlowTab('costs')}
          >
            成本流水
          </button>
        </div>

        {flowTab === 'requests' ? (
          <>
            <div className="toolbar">
              <select
                value={statusFilter}
                onChange={(e) => setStatusFilter(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter') {
                    applyFilter()
                  }
                }}
                style={{ width: 160 }}
              >
                <option value="">全部状态</option>
                <option value="success">成功</option>
                <option value="failed">失败</option>
                <option value="rejected">拒绝</option>
              </select>
              <input
                placeholder="模型名精确匹配，如 eatc-main"
                value={modelFilter}
                onChange={(e) => setModelFilter(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter') {
                    applyFilter()
                  }
                }}
                style={{ width: 260 }}
              />
              <button
                className="btn sm"
                disabled={requestList.loading}
                onClick={applyFilter}
              >
                查询
              </button>
            </div>

            {requestList.error && (
              <div className="alert error">{requestList.error}</div>
            )}
            {requestList.loading ? (
              <div className="empty">加载中…</div>
            ) : requestList.items.length === 0 ? (
              <div className="empty">
                没有符合条件的调用流水。换个时间范围或清空筛选条件试试。
              </div>
            ) : (
              <>
                <div className="table-wrap">
                  <table>
                    <thead>
                      <tr>
                        <th>时间</th>
                        <th>请求 ID</th>
                        <th>模型</th>
                        <th>状态</th>
                        <th>HTTP</th>
                        <th>延迟</th>
                        <th>首字延迟</th>
                        <th>尝试次数</th>
                        <th>错误码</th>
                      </tr>
                    </thead>
                    <tbody>
                      {requestList.items.map((e) => (
                        <tr
                          key={e.id}
                          className={e.attempt_count > 1 ? 'row-clickable' : ''}
                          title={e.attempt_count > 1 ? '点击查看 Fallback 降级链' : ''}
                          onClick={() => {
                            if (e.attempt_count > 1) {
                              openChain(e)
                            }
                          }}
                        >
                          <td>{formatTime(e.occurred_at)}</td>
                          <td className="mono">{e.request_id}</td>
                          <td>{e.model_slug || '-'}</td>
                          <td>{statusTag(e.status)}</td>
                          <td>{e.http_status || '-'}</td>
                          <td>{e.latency_ms} ms</td>
                          <td>{e.ttft_ms ? `${e.ttft_ms} ms` : '-'}</td>
                          <td>
                            {e.attempt_count > 1 ? (
                              <span className="chain-badge">{e.attempt_count} 次 ↓</span>
                            ) : (
                              e.attempt_count
                            )}
                          </td>
                          <td className="mono">{e.error_code || '-'}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
                <Pager
                  page={requestList.page}
                  pageSize={PAGE_SIZE}
                  hasMore={requestList.hasMore}
                  loading={requestList.loading}
                  onChange={requestList.setPage}
                />
              </>
            )}
          </>
        ) : (
          <>
            <div className="stat-hint" style={{ margin: '8px 0 14px' }}>
              本页 {costList.items.length} 条 · 本页合计 {formatCents(costTotal)}。
              全量合计以「成本对账」页为准。
            </div>
            {costList.error && <div className="alert error">{costList.error}</div>}
            {costList.loading && !hasLoaded ? (
              <div className="empty">加载中…</div>
            ) : costList.items.length === 0 ? (
              <div className="empty">
                还没有成本记录。成本是数据面按真实用量结算后写入的，
                等模型配好价格并发生调用后就会出现在这里。
              </div>
            ) : (
              <>
                <div className="table-wrap">
                  <table>
                    <thead>
                      <tr>
                        <th>时间</th>
                        <th>请求 ID</th>
                        <th>模型</th>
                        <th>价格版本</th>
                        <th>成本</th>
                        <th>币种</th>
                        <th>主体</th>
                      </tr>
                    </thead>
                    <tbody>
                      {costList.items.map((r) => (
                        <tr key={r.id}>
                          <td>{formatTime(r.occurred_at)}</td>
                          <td className="mono">{r.request_id}</td>
                          <td>{r.model_slug || '-'}</td>
                          <td>v{r.price_version}</td>
                          <td>{formatCents(Number(r.cost_amount))}</td>
                          <td>{r.currency}</td>
                          <td>
                            {r.subject_type || '-'}#{r.subject_id}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
                <Pager
                  page={costList.page}
                  pageSize={PAGE_SIZE}
                  hasMore={costList.hasMore}
                  loading={costList.loading}
                  onChange={costList.setPage}
                />
              </>
            )}
          </>
        )}
      </div>

      {chainReq && (
        <div className="modal-overlay" onClick={() => setChainReq(null)}>
          <div
            className="modal"
            style={{ minWidth: 720 }}
            onClick={(e) => e.stopPropagation()}
          >
            <div className="modal-title">Fallback 降级链 · {chainReq.request_id}</div>
            <div className="modal-message" style={{ textAlign: 'left' }}>
              <div style={{ marginBottom: 10, color: 'var(--muted, #888)' }}>
                请求模型 {chainReq.model_slug || '-'} · 最终状态{' '}
                {statusTag(chainReq.status)} · HTTP {chainReq.http_status || '-'} ·
                总延迟 {chainReq.latency_ms} ms · 共 {chainReq.attempt_count} 次尝试
              </div>
              {chainLoading && <div className="empty">加载中…</div>}
              {chainError && <div className="alert error">{chainError}</div>}
              {!chainLoading && !chainError && chainSteps.length === 0 && (
                <div className="empty">
                  没有尝试明细：这个请求可能刚到网关就被拒绝了（密钥无效或超出策略），压根没发往上游。
                </div>
              )}
              {chainSteps.length > 0 && (
                <div className="table-wrap">
                  <table>
                    <thead>
                      <tr>
                        <th>#</th>
                        <th>上游 / 部署</th>
                        <th>HTTP</th>
                        <th>错误码</th>
                        <th>耗时</th>
                        <th>Token（入/出/缓存）</th>
                        <th>结果</th>
                      </tr>
                    </thead>
                    <tbody>
                      {chainSteps.map((s, i) => {
                        // 最终步骤 = 链上最后一条；状态 2xx 且无错误码视为成功。
                        const ok =
                          s.http_status >= 200 &&
                          s.http_status < 300 &&
                          !s.error_code
                        const isLast = i === chainSteps.length - 1
                        return (
                          <tr key={s.attempt_id}>
                            <td>{i + 1}</td>
                            <td>
                              {s.deployment_name || '-'}
                              <span
                                className="mono"
                                style={{ marginLeft: 6, color: 'var(--muted, #888)' }}
                              >
                                {s.attempt_id}
                              </span>
                            </td>
                            <td className="mono">{s.http_status || '-'}</td>
                            <td className="mono">{s.error_code || '-'}</td>
                            <td>{s.latency_ms} ms</td>
                            <td className="mono">
                              {s.measurement_type === 'ACTUAL'
                                ? `${s.input_tokens}/${s.output_tokens}/${s.cached_tokens}`
                                : '-'}
                            </td>
                            <td>
                              {ok ? (
                                <span className="tag ok">成功</span>
                              ) : (
                                <span className="tag danger">
                                  {isLast ? '最终失败' : '降级'}
                                </span>
                              )}
                            </td>
                          </tr>
                        )
                      })}
                    </tbody>
                  </table>
                </div>
              )}
            </div>
            <div className="modal-actions">
              <button className="btn" onClick={() => setChainReq(null)}>
                关闭
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
