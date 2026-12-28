/**
 * 统一时间范围选择器。
 *
 * 说明：
 *   - 全站页面的时间维度都用这一个组件，避免每页各写一套下拉框
 *   - 选中的范围同时给出「后端查询参数」与「显示文案」，
 *     页面拿参数去请求、拿文案做副标题，两边永远一致
 *
 * 设计要点：
 *
 *	1. 预设档位而不是自由日期选择——
 *	   企业用户更常问「最近 24 小时怎么样」而不是「某年某月某日」，
 *	   预设档位一步到位，交互成本最低。
//	2. 粒度随范围自动切换：范围 ≤ 2 天用小时桶，否则用天桶。
//	   否则 7 天按小时分桶会有 168 个点，图表挤成一团。
 */

import { useMemo } from 'react'

/** TimeRangeKey 是时间范围档位标识。 */
export type TimeRangeKey = '1h' | '24h' | '7d' | '30d'

/** TimeRangePreset 是一个时间范围档位的定义。 */
export interface TimeRangePreset {
  /** key 是档位标识。 */
  key: TimeRangeKey
  /** label 是按钮文案。 */
  label: string
  /** hours 是覆盖的小时数，0 表示不限（全部历史）。 */
  hours: number
  /** interval 是后端时间桶粒度。 */
  interval: 'hour' | 'day'
  /** desc 是页面副标题用的说明文案。 */
  desc: string
}

/** TIME_RANGE_PRESETS 是全部预设档位。 */
export const TIME_RANGE_PRESETS: TimeRangePreset[] = [
  {
    key: '1h',
    label: '1 小时',
    hours: 1,
    interval: 'hour',
    desc: '最近 1 小时',
  },
  {
    key: '24h',
    label: '24 小时',
    hours: 24,
    interval: 'hour',
    desc: '最近 24 小时',
  },
  {
    key: '7d',
    label: '7 天',
    hours: 24 * 7,
    interval: 'day',
    desc: '最近 7 天',
  },
  {
    key: '30d',
    label: '30 天',
    hours: 24 * 30,
    interval: 'day',
    desc: '最近 30 天',
  },
]

/**
 * presetByKey 按标识取预设档位。
 *
 * 参数说明：
 *   - key: [TimeRangeKey] 档位标识
 *
 * 返回说明：
 *   - [TimeRangePreset] 预设定义；未识别时回退到 24 小时档
 */
export function presetByKey(key: TimeRangeKey): TimeRangePreset {
  return (
    TIME_RANGE_PRESETS.find((p) => p.key === key) ??
    TIME_RANGE_PRESETS[1]
  )
}

/**
 * timeRangeParams 把时间范围换算成后端查询参数。
 *
 * 参数说明：
 *   - key: [TimeRangeKey] 档位标识
 *
 * 返回说明：
 *   - [object] 含 from（RFC3339）、interval（粒度）的查询参数对象
 *
 * 使用示例：
 *
 *	const params = timeRangeParams('24h')
 *	fetchUsageStats({ ...params })
 */
export function timeRangeParams(key: TimeRangeKey): {
  from: string
  interval: 'hour' | 'day'
} {
  const preset = presetByKey(key)
  const from = new Date(Date.now() - preset.hours * 3600 * 1000)
  return {
    from: from.toISOString(),
    interval: preset.interval,
  }
}

/** TimeRangePickerProps 是时间范围选择器属性。 */
export interface TimeRangePickerProps {
  /** value 是当前选中的档位。 */
  value: TimeRangeKey
  /** onChange 是档位变化回调。 */
  onChange: (key: TimeRangeKey) => void
  /** className 是附加的 CSS 类名（可选）。 */
  className?: string
}

/**
 * TimeRangePicker 时间范围选择器。
 *
 * 参数说明：
 *   - value: [TimeRangeKey] 当前档位
 *   - onChange: [(key: TimeRangeKey) => void] 变化回调
 *   - className: [string] 附加类名
 *
 * 返回说明：
 *   - JSX 元素
 */
export function TimeRangePicker({
  value,
  onChange,
  className = '',
}: TimeRangePickerProps) {
  const items = useMemo(() => TIME_RANGE_PRESETS, [])
  return (
    <div className={`time-range ${className}`.trim()}>
      {items.map((p) => (
        <button
          key={p.key}
          type="button"
          className={`time-range-btn ${p.key === value ? 'active' : ''}`}
          onClick={() => onChange(p.key)}
        >
          {p.label}
        </button>
      ))}
    </div>
  )
}
