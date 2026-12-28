/**
 * 分析洞察相关的 API 调用。
 */

import { apiFetch, queryString } from './client'

/** AnalyticsSummary 是分析总览指标。 */
export interface AnalyticsSummary {
  /** total_requests 是区间内逻辑请求总数。 */
  total_requests: number
  /** success_requests 是成功请求数。 */
  success_requests: number
  /** failed_requests 是失败请求数。 */
  failed_requests: number
  /** rejected_requests 是被网关拒绝的请求数。 */
  rejected_requests: number
  /** cache_hit_requests 是缓存命中请求数。 */
  cache_hit_requests: number
  /** cache_hit_rate 是缓存命中率（0-1）。 */
  cache_hit_rate: number
  /** fallback_requests 是发生过重试的请求数。 */
  fallback_requests: number
  /** fallback_rate 是重试请求占比（0-1）。 */
  fallback_rate: number
  /** avg_latency_ms 是平均延迟。 */
  avg_latency_ms: number
  /** p95_latency_ms 是 P95 延迟。 */
  p95_latency_ms: number
  /** total_input_tokens 是输入 Token 总量。 */
  total_input_tokens: number
  /** total_output_tokens 是输出 Token 总量。 */
  total_output_tokens: number
  /** total_cached_tokens 是缓存命中 Token 总量。 */
  total_cached_tokens: number
  /** total_cost_amount 是总成本，单位「分」。 */
  total_cost_amount: number
}

/** AnalyticsBucket 是按时间桶聚合的一行。 */
export interface AnalyticsBucket {
  /** bucket 是时间桶标签。 */
  bucket: string
  /** requests 是该桶的请求数。 */
  requests: number
  /** errors 是该桶的失败请求数。 */
  errors: number
  /** fallback_requests 是该桶发生过重试的请求数。 */
  fallback_requests: number
  /** cache_hits 是该桶的缓存命中请求数。 */
  cache_hits: number
  /** input_tokens 是该桶的输入 Token。 */
  input_tokens: number
  /** output_tokens 是该桶的输出 Token。 */
  output_tokens: number
  /** cached_tokens 是该桶的缓存 Token。 */
  cached_tokens: number
  /** avg_latency_ms 是该桶的平均延迟。 */
  avg_latency_ms: number
  /** p95_latency_ms 是该桶的 P95 延迟。 */
  p95_latency_ms: number
}

/** ErrorDistribution 是错误码分布的一行。 */
export interface ErrorDistribution {
  /** error_code 是错误码。 */
  error_code: string
  /** count 是出现次数。 */
  count: number
  /** ratio 是占失败请求的比例（0-1）。 */
  ratio: number
}

/** ModelHealth 是单个模型的健康度指标。 */
export interface ModelHealth {
  /** model_slug 是模型标识。 */
  model_slug: string
  /** requests 是请求数。 */
  requests: number
  /** errors 是失败请求数。 */
  errors: number
  /** error_rate 是失败率（0-1）。 */
  error_rate: number
  /** avg_latency_ms 是平均延迟。 */
  avg_latency_ms: number
  /** p95_latency_ms 是 P95 延迟。 */
  p95_latency_ms: number
  /** cache_hit_rate 是缓存命中率（0-1）。 */
  cache_hit_rate: number
  /** cache_hit_requests 是缓存命中请求数。 */
  cache_hit_requests: number
  /** cost_amount 是成本金额，单位「分」。 */
  cost_amount: number
  /** health_score 是健康度评分（0-100）。 */
  health_score: number
}

/** AnalyticsOverview 是分析洞察的完整响应。 */
export interface AnalyticsOverview {
  /** summary 是总览指标。 */
  summary: AnalyticsSummary
  /** trend 是按时间桶的指标序列。 */
  trend: AnalyticsBucket[]
  /** error_distribution 是错误码分布。 */
  error_distribution: ErrorDistribution[]
  /** model_health 是各模型的健康度。 */
  model_health: ModelHealth[]
}

/**
 * 查询分析洞察数据。
 *
 * 参数说明：
 *   - params: [object] 查询条件
 *     - tenant_id: [number] 租户 ID（可选）
 *     - model: [string] 模型标识（可选，空表示不限）
 *     - from: [string] 起始时间 RFC3339（可选）
 *     - to: [string] 结束时间 RFC3339（可选）
 *     - interval: ['hour'|'day'] 时间桶粒度（可选）
 *
 * 返回说明：
 *   - [Promise<AnalyticsOverview>] 分析结果
 *
 * 使用示例：
 *
 *	const data = await fetchAnalyticsOverview({
 *	  from: new Date(Date.now() - 86400000).toISOString(),
 *	  interval: 'hour',
 *	})
 */
export function fetchAnalyticsOverview(params: {
  tenant_id?: number
  model?: string
  from?: string
  to?: string
  interval?: 'hour' | 'day'
}): Promise<AnalyticsOverview> {
  return apiFetch<AnalyticsOverview>(
    `/api/v1/analytics/overview${queryString({
      tenant_id: params.tenant_id,
      model: params.model,
      from: params.from,
      to: params.to,
      interval: params.interval,
    })}`,
  )
}
