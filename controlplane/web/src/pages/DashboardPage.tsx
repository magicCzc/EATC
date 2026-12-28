/**
 * 总览看板。
 *
 * 说明：
 *   - 数据全部来自 /api/v1/overview 与 /api/v1/usage/stats 真实接口。
 *   - 请求与竞态处理由 useAsyncData 统一承担。
 *   - 加载中展示骨架屏，替代纯文字提示。
 */

import { useMemo, useState } from 'react'
import {
  fetchModelPrices,
  fetchModels,
  fetchOverview,
  fetchUsageStats,
} from '../api/manage'
import type { Overview, UsageStats } from '../api/types'
import {
  BarChart,
  formatCents,
  formatNumber,
  LineChart,
} from '../components/Charts'
import { useAsyncData } from '../hooks/useData'
import { useAuth } from '../auth/AuthContext'
import {
  TimeRangePicker,
  presetByKey,
  timeRangeParams,
  type TimeRangeKey,
} from '../components/TimeRangePicker'

/**
 * DashboardPage 是总览看板组件。
 */
export default function DashboardPage() {
  const { isPlatformAdmin } = useAuth()
  // range 时间范围档位：驱动下方趋势图与模型排行的时间窗口。
  // NOTE: 顶部四张 KPI 卡片走的是 /overview 接口，契约固定为 24 小时口径，
  // 不随此处变化——卡片标签里写明了「24 小时」，避免口径混淆。
  const [range, setRange] = useState<TimeRangeKey>('7d')
  const rangeParams = useMemo(() => timeRangeParams(range), [range])

  // 两个接口并发拉取：任一失败都整体报错，避免半截数据误导。
  // NOTE: 均不传 tenant_id——后端按登录令牌锁定租户（P0 安全约定），
  // 平台管理员不传参即为全平台视图，租户主体则自动限定本企业。
  const { data, loading, error } = useAsyncData(
    () =>
      Promise.all([
        fetchOverview(),
        fetchUsageStats({
          interval: rangeParams.interval,
          from: rangeParams.from,
        }),
      ]),
    [rangeParams.from, rangeParams.interval],
  )
  const overview = data?.[0] as Overview | null
  const usage = data?.[1] as UsageStats | null

  // 未配价模型探测：只对平台管理员生效——租户主体没有模型目录权限，
  // 看了也改不了；平台管理员看到黄条应去「模型与供给」页补配价格。
  const { data: priceProbe } = useAsyncData(
    async () => {
      if (!isPlatformAdmin) {
        return null
      }
      const [models, prices] = await Promise.all([
        fetchModels(),
        fetchModelPrices(),
      ])
      const pricedSlugs = new Set(prices.map((p) => p.model_slug))
      return models.filter((m) => !pricedSlugs.has(m.slug)).map((m) => m.slug)
    },
    [isPlatformAdmin],
  )
  const unpricedModels = priceProbe ?? []

  // 按时间桶聚合：把所有模型合并到同一桶，得到总请求与总 Token 趋势。
  const trend = useMemo(() => {
    if (!usage || usage.summary.length === 0) {
      return {
        labels: [] as string[],
        requests: [] as number[],
        tokens: [] as number[],
      }
    }
    const bucketMap = new Map<string, { requests: number; tokens: number }>()
    usage.summary.forEach((row) => {
      const cur = bucketMap.get(row.bucket) ?? { requests: 0, tokens: 0 }
      cur.requests += row.request_count
      cur.tokens += row.total_tokens
      bucketMap.set(row.bucket, cur)
    })
    const entries = [...bucketMap.entries()].sort((a, b) =>
      a[0].localeCompare(b[0]),
    )
    return {
      labels: entries.map(([bucket]) => bucket),
      requests: entries.map(([, v]) => v.requests),
      tokens: entries.map(([, v]) => v.tokens),
    }
  }, [usage])

  // 模型维度排行。
  const modelRank = useMemo(() => {
    if (!usage) {
      return []
    }
    const map = new Map<string, number>()
    usage.summary.forEach((row) => {
      map.set(
        row.model_slug,
        (map.get(row.model_slug) ?? 0) + row.request_count,
      )
    })
    return [...map.entries()]
      .sort((a, b) => b[1] - a[1])
      .slice(0, 8)
      .map(([slug, count]) => ({ slug, count }))
  }, [usage])

  if (loading) {
    return (
      <div>
        <h1 className="page-title">总览看板</h1>
        <p className="page-desc">
          企业级 AI 流量中心的实时运行视图，所有指标来自网关侧真实埋点数据。
        </p>
        <div className="grid grid-stats">
          {Array.from({ length: 6 }, (_, i) => (
            <div className="stat" key={i}>
              <div className="skeleton" style={{ width: 96 }} />
              <div className="skeleton stat-value" />
            </div>
          ))}
        </div>
        <div className="grid grid-2">
          <div className="card">
            <div className="card-title">请求趋势</div>
            <div className="skeleton chart" />
          </div>
          <div className="card">
            <div className="card-title">模型调用排行</div>
            <div className="skeleton chart" />
          </div>
        </div>
      </div>
    )
  }

  if (error) {
    return <div className="alert error">{error}</div>
  }

  const successRate =
    overview && overview.request_count_24h > 0
      ? ((overview.request_count_24h - overview.error_count_24h) /
          overview.request_count_24h) *
        100
      : 0

  return (
    <div>
      <h1 className="page-title">总览看板</h1>
      <p className="page-desc">
        企业级 AI 流量中心的实时运行视图，所有指标来自网关侧真实埋点数据。
      </p>

      {/* 未配价模型黄条：成本核算断链的第一现场提醒 */}
      {isPlatformAdmin && unpricedModels.length > 0 && (
        <div className="alert" style={{ marginBottom: 16 }}>
          <strong>⚠ {unpricedModels.length} 个模型尚未配置价格：</strong>
          {unpricedModels.join('、')}
          。这些模型的调用成本无法核算——
          <a href="/supply">前往「模型与供给」补配价格版本</a>。
        </div>
      )}

      {/* 时间范围选择器：只作用于下方趋势图与模型排行，KPI 卡片仍为 24 小时口径。 */}
      <div className="toolbar">
        <TimeRangePicker value={range} onChange={setRange} />
        <div className="spacer" />
        <span className="page-desc" style={{ margin: 0 }}>
          下方趋势与排行：{presetByKey(range).desc}
        </span>
      </div>

      <div className="grid grid-stats">
        <div className="stat">
          <div className="stat-label">24 小时请求数</div>
          <div className="stat-value">
            {formatNumber(overview?.request_count_24h ?? 0)}
          </div>
          <div className="stat-hint">
            失败 {formatNumber(overview?.error_count_24h ?? 0)} 次 · 成功率{' '}
            {successRate.toFixed(1)}%
          </div>
        </div>

        <div className="stat">
          <div className="stat-label">24 小时 Token 总量</div>
          <div className="stat-value">
            {formatNumber(overview?.token_count_24h ?? 0)}
          </div>
          <div className="stat-hint">
            平均延迟 {overview?.avg_latency_ms_24h ?? 0} ms
          </div>
        </div>

        <div className="stat">
          <div className="stat-label">24 小时成本</div>
          <div className="stat-value">
            {formatCents(overview?.cost_amount_24h ?? 0)}
          </div>
          <div className="stat-hint">按已落库的价格版本核算</div>
        </div>

        <div className="stat">
          <div className="stat-label">企业 / 用户</div>
          <div className="stat-value">
            {overview?.tenant_count ?? 0}
            <span className="stat-unit">家</span>
          </div>
          <div className="stat-hint">注册用户 {overview?.user_count ?? 0} 人</div>
        </div>

        <div className="stat">
          <div className="stat-label">策略 / 已发布</div>
          <div className="stat-value">
            {overview?.policy_count ?? 0}
            <span className="stat-unit">条</span>
          </div>
          <div className="stat-hint">
            已发布 {overview?.published_policy_count ?? 0} 条
          </div>
        </div>

        <div className="stat">
          <div className="stat-label">模型 / 部署实例</div>
          <div className="stat-value">
            {overview?.model_count ?? 0}
            <span className="stat-unit">个</span>
          </div>
          <div className="stat-hint">
            部署实例 {overview?.deployment_count ?? 0} 个
          </div>
        </div>
      </div>

      <div className="grid grid-2">
        <div className="card">
          <div className="card-title">请求趋势</div>
          <LineChart
            labels={trend.labels}
            series={[
              { name: '请求数', color: '#8b5cf6', values: trend.requests },
              { name: 'Token 数', color: '#22d3ee', values: trend.tokens },
            ]}
          />
        </div>

        <div className="card">
          <div className="card-title">模型调用排行</div>
          {modelRank.length === 0 ? (
            <div className="empty">暂无调用数据</div>
          ) : (
            <BarChart
              labels={modelRank.map((m) => m.slug || '(未指定)')}
              values={modelRank.map((m) => m.count)}
              color="#6366f1"
            />
          )}
        </div>
      </div>
    </div>
  )
}
