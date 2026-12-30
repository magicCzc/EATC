/**
 * 分析洞察页。
 *
 * 说明：
 *   - 把已落库的调用事件与用量数据聚合成「能直接指导运维决策」的视图：
 *     缓存收益、错误根因、模型健康度、Token 构成
 *   - 数据全部来自既有事实表（request_events / usage_records），
 *     只读不写，不引入新的埋点或落库链路
 *
 * 结构设计：
 *   - 顶部：时间范围选择器 + 模型下钻
 *   - 第一行：6 张核心指标卡（请求量/成功率/缓存命中率/重试率/P95 延迟/成本）
 *   - 第二行：Token 构成（环形）+ 错误码分布（横向条形）
 *   - 第三行：请求与延迟趋势（堆叠面积 + 折线）
 *   - 第四行：模型健康度表（按健康度排序，可点行下钻）
 */

import { useMemo, useState } from 'react'
import {
  fetchAnalyticsOverview,
  type AnalyticsOverview,
} from '../api/analytics'
import { usePlatformView } from '../App'
import { useAuth } from '../auth/AuthContext'
import {
  DonutChart,
  formatCents,
  formatNumber,
  HorizontalBarChart,
  LineChart,
  StackedAreaChart,
} from '../components/Charts'
import {
  presetByKey,
  TimeRangePicker,
  timeRangeParams,
  type TimeRangeKey,
} from '../components/TimeRangePicker'
import { useAsyncData } from '../hooks/useData'

/** 环形图与条形图的配色（与全局设计令牌保持一致的冷色系）。 */
const PALETTE = [
  '#6366f1',
  '#22d3ee',
  '#f472b6',
  '#34d399',
  '#fbbf24',
  '#a78bfa',
  '#fb7185',
  '#38bdf8',
]

/**
 * scoreColor 按健康度评分取色。
 *
 * 参数说明：
 *   - score: [number] 健康度评分（0-100）
 *
 * 返回说明：
 *   - [string] 颜色值
 *
 * 说明：
 *
 *	用红/黄/绿三档直观表达风险，
 *	比让用户去解读一个数字更快做出判断。
 */
function scoreColor(score: number): string {
  if (score >= 90) {
    return '#34d399'
  }
  if (score >= 70) {
    return '#fbbf24'
  }
  return '#fb7185'
}

/**
 * AnalyticsPage 是分析洞察页组件。
 */
export default function AnalyticsPage() {
  const { isPlatformAdmin } = useAuth()
  const [range, setRange] = useState<TimeRangeKey>('24h')
  // selectedModel 是下钻选中的模型，空表示不限。
  const [selectedModel, setSelectedModel] = useState('')

  // 租户作用域：
  //   - 租户主体：后端按令牌自动锁定本企业，不传 tenant_id
  //   - 平台管理员停在平台视图：不传（全平台）
  //   - 平台管理员切到企业视图并代入企业：传该企业 ID
  // IMPORTANT: 不传 tenant_id 对平台管理员意味着「全平台」，
  // 企业视图下若漏传就会把全平台数据展示成某企业的——租户越权。
  let queryTenantId: number | undefined
  let scopeLabel = ''
  try {
    const view = usePlatformView()
    if (isPlatformAdmin) {
      if (view.platformView) {
        scopeLabel = '全平台'
      } else if (view.activeTenantId > 0) {
        queryTenantId = view.activeTenantId
        scopeLabel = '已代入企业'
      } else {
        scopeLabel = '全平台'
      }
    } else {
      scopeLabel = '本企业'
    }
  } catch {
    // Provider 外渲染时按登录会话的租户处理（后端会自行锁定）。
    scopeLabel = '本企业'
  }

  const params = useMemo(() => timeRangeParams(range), [range])

  const { data, loading, error } = useAsyncData<AnalyticsOverview>(
    () =>
      fetchAnalyticsOverview({
        tenant_id: queryTenantId,
        from: params.from,
        interval: params.interval,
        model: selectedModel || undefined,
      }),
    [queryTenantId, params.from, params.interval, selectedModel],
  )

  const preset = presetByKey(range)

  // 模型下拉选项：从当前结果里的模型健康度列表提取。
  const modelOptions = useMemo(
    () => (data?.model_health ?? []).map((m) => m.model_slug),
    [data],
  )

  // Token 构成：输入 / 输出 / 缓存三部分。
  const tokenSlices = useMemo(() => {
    if (!data) {
      return []
    }
    const s = data.summary
    return [
      { name: '输入 Token', value: s.total_input_tokens, color: PALETTE[0] },
      { name: '输出 Token', value: s.total_output_tokens, color: PALETTE[1] },
      { name: '缓存 Token', value: s.total_cached_tokens, color: PALETTE[2] },
    ]
  }, [data])

  // 错误码分布：横向条形图。
  const errorBars = useMemo(
    () =>
      (data?.error_distribution ?? []).map((e) => ({
        name: e.error_code,
        value: e.count,
        extra: `（${(e.ratio * 100).toFixed(1)}%）`,
      })),
    [data],
  )

  // 趋势：堆叠面积图（请求构成）+ 延迟折线。
  const trend = useMemo(() => {
    const rows = data?.trend ?? []
    return {
      labels: rows.map((r) => r.bucket),
      requests: rows.map((r) => r.requests),
      errors: rows.map((r) => r.errors),
      cacheHits: rows.map((r) => r.cache_hits),
      p95: rows.map((r) => r.p95_latency_ms),
      avg: rows.map((r) => r.avg_latency_ms),
    }
  }, [data])

  const summary = data?.summary
  const successRate =
    summary && summary.total_requests > 0
      ? (summary.success_requests / summary.total_requests) * 100
      : 0

  if (error) {
    return <div className="alert error">{error}</div>
  }

  return (
    <div>
      <div className="page-head">
        <div>
          <h1 className="page-title">效率分析</h1>
          <p className="page-desc">
            缓存省了多少、错在哪、哪个模型最慢。
          </p>
        </div>
      </div>

      <div className="toolbar">
        <TimeRangePicker value={range} onChange={setRange} />
        <select
          className="input"
          value={selectedModel}
          onChange={(e) => setSelectedModel(e.target.value)}
          style={{ width: 180 }}
        >
          <option value="">全部模型</option>
          {modelOptions.map((m) => (
            <option key={m} value={m}>
              {m}
            </option>
          ))}
        </select>
        {selectedModel && (
          <button
            className="btn"
            onClick={() => setSelectedModel('')}
            type="button"
          >
            清除下钻
          </button>
        )}
        <div className="spacer" />
        <span className="page-desc">
          当前范围：{preset.desc}
          {scopeLabel && ` · ${scopeLabel}`}
          {selectedModel && ` · ${selectedModel}`}
        </span>
      </div>

      {loading && !data ? (
        <div className="empty">加载中…</div>
      ) : !summary || summary.total_requests === 0 ? (
        <div className="empty">
          这段时间里还没有调用记录。换长一点的时间范围试试，
          或者等业务方用密钥发过请求后再回来看。
        </div>
      ) : (
        <>
          {/* 核心指标卡：六张卡的排列顺序按「量 → 率 → 时延 → 钱」 */}
          <div className="grid grid-stats">
            <div className="stat">
              <div className="stat-label">请求总数</div>
              <div className="stat-value">{formatNumber(summary.total_requests)}</div>
              <div className="stat-hint">
                成功 {formatNumber(summary.success_requests)} · 失败{' '}
                {formatNumber(summary.failed_requests)} · 拒绝{' '}
                {formatNumber(summary.rejected_requests)}
              </div>
            </div>
            <div className="stat">
              <div className="stat-label">成功率</div>
              <div className="stat-value">{successRate.toFixed(1)}%</div>
              <div className="stat-hint">
                平均延迟 {formatNumber(summary.avg_latency_ms)} ms
              </div>
            </div>
            <div className="stat">
              <div className="stat-label">缓存命中率</div>
              <div className="stat-value">
                {(summary.cache_hit_rate * 100).toFixed(1)}%
              </div>
              <div className="stat-hint">
                命中 {formatNumber(summary.cache_hit_requests)} 次 · 节省{' '}
                {formatNumber(summary.total_cached_tokens)} Token
              </div>
            </div>
            <div className="stat">
              <div className="stat-label">降级重试率</div>
              <div className="stat-value">
                {(summary.fallback_rate * 100).toFixed(1)}%
              </div>
              <div className="stat-hint">
                {formatNumber(summary.fallback_requests)} 个请求触发过重试
              </div>
            </div>
            <div className="stat">
              <div className="stat-label">P95 延迟</div>
              <div className="stat-value">
                {formatNumber(summary.p95_latency_ms)}
                <span className="stat-unit"> ms</span>
              </div>
              <div className="stat-hint">尾延迟，决定用户体感</div>
            </div>
            <div className="stat">
              <div className="stat-label">总成本</div>
              <div className="stat-value">
                {formatCents(summary.total_cost_amount)}
              </div>
              <div className="stat-hint">按已落库的价格版本核算</div>
            </div>
          </div>

          {/* Token 构成 + 错误码分布 */}
          <div className="grid-2">
            <div className="card">
              <div className="card-title">Token 构成</div>
              {tokenSlices.every((s) => s.value <= 0) ? (
                <div className="empty">
                  这段时间的调用没有消耗 Token——通常是被网关直接拒绝了，没真正发到上游。
                </div>
              ) : (
                <DonutChart
                  slices={tokenSlices}
                  centerValue={formatNumber(
                    summary.total_input_tokens +
                      summary.total_output_tokens,
                  )}
                  centerLabel="Token 总量"
                />
              )}
            </div>
            <div className="card">
              <div className="card-title">错误码分布</div>
              {errorBars.length === 0 ? (
                <div className="empty">
                  这段时间没有失败请求——好消息，说明调用都跑通了。
                </div>
              ) : (
                <HorizontalBarChart items={errorBars} color="#fb7185" unit=" 次" />
              )}
            </div>
          </div>

          {/* 趋势：请求构成 + 延迟 */}
          <div className="card">
            <div className="card-title">
              请求构成趋势
              <span className="card-title-sub">
                按 {preset.interval === 'hour' ? '小时' : '天'}聚合
              </span>
            </div>
            <StackedAreaChart
              labels={trend.labels}
              series={[
                {
                  name: '成功请求',
                  color: PALETTE[0],
                  values: trend.requests.map((v, i) => v - trend.errors[i]),
                },
                { name: '失败请求', color: '#fb7185', values: trend.errors },
                { name: '缓存命中', color: PALETTE[2], values: trend.cacheHits },
              ]}
              unit="次"
            />
          </div>

          <div className="card">
            <div className="card-title">延迟趋势</div>
            <LineChart
              labels={trend.labels}
              series={[
                { name: 'P95 延迟', color: PALETTE[1], values: trend.p95 },
                { name: '平均延迟', color: PALETTE[0], values: trend.avg },
              ]}
              unit="ms"
            />
          </div>

          {/* 模型健康度 */}
          <div className="card">
            <div className="card-title">
              各模型跑得怎么样
              <span className="card-title-sub">
                点击行可下钻到该模型
              </span>
            </div>
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    <th>模型</th>
                    <th>请求数</th>
                    <th>失败率</th>
                    <th>缓存命中率</th>
                    <th>平均延迟</th>
                    <th>P95 延迟</th>
                    <th>成本</th>
                    <th>健康分</th>
                  </tr>
                </thead>
                <tbody>
                  {(data?.model_health ?? []).map((m) => (
                    <tr
                      key={m.model_slug}
                      className={
                        selectedModel === m.model_slug ? 'row-active' : ''
                      }
                      onClick={() =>
                        setSelectedModel(
                          selectedModel === m.model_slug ? '' : m.model_slug,
                        )
                      }
                      style={{ cursor: 'pointer' }}
                    >
                      <td>{m.model_slug}</td>
                      <td>{formatNumber(m.requests)}</td>
                      <td>{(m.error_rate * 100).toFixed(1)}%</td>
                      <td>{(m.cache_hit_rate * 100).toFixed(1)}%</td>
                      <td>{formatNumber(m.avg_latency_ms)} ms</td>
                      <td>{formatNumber(m.p95_latency_ms)} ms</td>
                      <td>{formatCents(m.cost_amount)}</td>
                      <td>
                        <span
                          className="health-score"
                          style={{ color: scoreColor(m.health_score) }}
                        >
                          {m.health_score.toFixed(0)}
                        </span>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </div>
        </>
      )}
    </div>
  )
}
