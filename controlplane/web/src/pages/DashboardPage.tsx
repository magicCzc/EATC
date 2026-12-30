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
import CollapsibleAlert from '../components/CollapsibleAlert'
import { useAsyncData } from '../hooks/useData'
import { useAuth } from '../auth/AuthContext'
import {
  TimeRangePicker,
  presetByKey,
  timeRangeParams,
  type TimeRangeKey,
} from '../components/TimeRangePicker'

/**
 * DashboardPage 是概览看板组件。
 */
export default function DashboardPage() {
  const { isPlatformAdmin } = useAuth()
  // range 时间范围档位：驱动下方趋势图与模型排行的时间窗口。
  //
  // IMPORTANT 口径纪律（避免用户看不懂数字对应哪段时间）：
  //   顶部 KPI 卡片走 /overview 接口，契约固定为「最近 24 小时」，
  //   不随此处变化。因此：
  //   1. 卡片标题统一写「最近 24 小时 …」，不再混用「24 小时」与「最近 7 天」；
  //   2. 时间选择器移到趋势图卡片内部标题行——
  //      它只作用于趋势与排行，放在页面顶部会让人误以为也改了上面的数字。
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
        <h1 className="page-title">概览看板</h1>
        <p className="page-desc">
          先看请求数与成功率，再看钱花在哪——数字全部来自网关真实调用记录。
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
      <h1 className="page-title">概览看板</h1>
      <p className="page-desc">
        先看请求数与成功率，再看钱花在哪——数字全部来自网关真实调用记录。
      </p>

      {/* 未配价模型告警：结论先行，明细折叠，一键直达处理入口。
          WHY 要折叠：17 个模型 ID 平铺出来是一坨乱码，
          反而把「有 17 件事要做」这个结论淹没了。 */}
      {isPlatformAdmin && unpricedModels.length > 0 && (
        <CollapsibleAlert
          tone="warn"
          title={`${unpricedModels.length} 个模型尚未配置价格`}
          detail="这些模型的调用成本无法核算，账单会偏低。"
          action={{ label: '前往补配价格', href: '/supply' }}
          items={unpricedModels}
        />
      )}

      {/* KPI 分两层：上排是「今天怎么样」（业务指标，主），
          下排是「有多少资源」（资产盘点，次）。
          WHY 要分层：原来 6 张卡同权重，
          「部署实例 0 个」和「请求数 110」看起来一样重要，用户抓不到重点。 */}
      <div className="stat-section">
        <div className="stat-section-title">今天的经营状况（最近 24 小时）</div>
        <div className="grid grid-stats">
          <div className="stat primary">
            <div className="stat-label">请求数</div>
            <div className="stat-value">
              {formatNumber(overview?.request_count_24h ?? 0)}
            </div>
            <div className="stat-hint">
              失败 {formatNumber(overview?.error_count_24h ?? 0)} 次 · 成功率{' '}
              {successRate.toFixed(1)}%
            </div>
          </div>

          <div className="stat primary">
            <div className="stat-label">花费</div>
            <div className="stat-value">
              {formatCents(overview?.cost_amount_24h ?? 0)}
            </div>
            <div className="stat-hint">按已落库的价格版本核算</div>
          </div>

          <div className="stat primary">
            <div className="stat-label">Token 消耗</div>
            <div className="stat-value">
              {formatNumber(overview?.token_count_24h ?? 0)}
            </div>
            <div className="stat-hint">
              平均延迟 {overview?.avg_latency_ms_24h ?? 0} ms
            </div>
          </div>
        </div>
      </div>

      <div className="stat-section">
        <div className="stat-section-title">已接入的资源规模</div>
        <div className="grid grid-stats">
          <div className="stat">
            <div className="stat-label">接入的企业</div>
            <div className="stat-value">
              {overview?.tenant_count ?? 0}
              <span className="stat-unit">家</span>
            </div>
            <div className="stat-hint">注册用户 {overview?.user_count ?? 0} 人</div>
          </div>

          <div className="stat">
            <div className="stat-label">已生效的访问策略</div>
            <div className="stat-value">
              {overview?.policy_count ?? 0}
              <span className="stat-unit">条</span>
            </div>
            <div className="stat-hint">
              其中已发布 {overview?.published_policy_count ?? 0} 条
            </div>
          </div>

          <div className="stat">
            <div className="stat-label">已接入的模型</div>
            <div className="stat-value">
              {overview?.model_count ?? 0}
              <span className="stat-unit">个</span>
            </div>
            <div className="stat-hint">
              部署实例 {overview?.deployment_count ?? 0} 个
            </div>
          </div>
        </div>
      </div>

      {/* 趋势与排行：时间选择器放在这两张卡片的标题行里。
          WHY 放这里：它只影响这两张图，放在页面顶部会让人
          误以为上面的 KPI 数字也跟着变——这就是原来「三套时间口径同屏」的根源。 */}
      <div className="grid grid-2">
        <div className="card">
          <div className="card-title-row">
            <div className="card-title">请求趋势</div>
            <TimeRangePicker value={range} onChange={setRange} />
          </div>
          <div className="card-subtitle">
            {presetByKey(range).desc} · 每日一个数据点
          </div>
          <LineChart
            labels={trend.labels}
            series={[
              { name: '请求数', color: '#2f5fe0', values: trend.requests },
              { name: 'Token 数', color: '#0e9488', values: trend.tokens },
            ]}
          />
        </div>

        <div className="card">
          <div className="card-title-row">
            <div className="card-title">哪些模型被调用得最多</div>
          </div>
          <div className="card-subtitle">
            同一时间窗口内，按调用次数排序
          </div>
          {modelRank.length === 0 ? (
            <div className="empty">
              还没有调用记录。等业务方用密钥发过请求后，这里会显示排名。
            </div>
          ) : (
            <BarChart
              labels={modelRank.map((m) => m.slug || '(未指定)')}
              values={modelRank.map((m) => m.count)}
              color="#2f5fe0"
            />
          )}
        </div>
      </div>
    </div>
  )
}
