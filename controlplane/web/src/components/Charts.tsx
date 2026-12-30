/**
 * 轻量 SVG 图表组件。
 *
 * 说明：
 *   - 纯 SVG 手绘，不引入图表库，构建产物更小。
 *   - 所有数据来自后端真实接口，不做任何模拟。
 *   - 配色跟随 AI 设计令牌：靛/青为主，网格线低对比。
 */

// CHART_COLORS 是图表默认系列色，与 CSS 极光色板对齐。
const CHART_COLORS = {
  grid: 'rgba(255, 255, 255, 0.08)',
  text: '#8e8ea3',
  accent: '#8b5cf6',
  accent2: '#22d3ee',
  ok: '#34d399',
} as const

/** Series 是一条数据系列。 */
export interface Series {
  /** name 是系列名，显示在图例里。 */
  name: string
  /** color 是线条/柱子的颜色。 */
  color: string
  /** values 是各时间桶的数值，与 labels 等长。 */
  values: number[]
}

/** LineChartProps 是折线图属性。 */
export interface LineChartProps {
  /** labels 是 X 轴标签。 */
  labels: string[]
  /** series 是数据系列。 */
  series: Series[]
  /** height 是图表高度（像素）。 */
  height?: number
  /** unit 是数值单位后缀。 */
  unit?: string
}

/**
 * 折线图。
 *
 * 参数说明：
 *   - labels: [string[]] X 轴标签
 *   - series: [Series[]] 数据系列
 *   - height: [number] 高度，默认 220
 *   - unit: [string] 单位，默认空串
 */
export function LineChart({
  labels,
  series,
  height = 220,
  unit = '',
}: LineChartProps) {
  const width = 720
  const padLeft = 48
  const padRight = 16
  const padTop = 12
  const padBottom = 28

  if (labels.length === 0 || series.length === 0) {
    return <div className="empty">还没有可展示的数据——所选范围内没有产生记录，换个时间范围试试。</div>
  }

  const allValues = series.flatMap((s) => s.values)
  const max = Math.max(...allValues, 1)
  const innerW = width - padLeft - padRight
  const innerH = height - padTop - padBottom
  const stepX = labels.length > 1 ? innerW / (labels.length - 1) : 0

  /**
   * 计算纵坐标。
   *
   * 参数说明：
   *   - value: [number] 数值
   *
   * 返回说明：
   *   - [number] SVG 的 y 坐标
   */
  const toY = (value: number) =>
    padTop + innerH - (value / max) * innerH

  // Y 轴刻度：0 / 50% / 100%。
  const ticks = [0, 0.5, 1].map((ratio) => ({
    y: padTop + innerH - ratio * innerH,
    label: formatNumber(max * ratio),
  }))

  return (
    <div>
      <svg
        className="chart"
        viewBox={`0 0 ${width} ${height}`}
        preserveAspectRatio="xMidYMid meet"
        role="img"
      >
        {ticks.map((tick) => (
          <g key={tick.y}>
            <line
              x1={padLeft}
              y1={tick.y}
              x2={width - padRight}
              y2={tick.y}
              stroke={CHART_COLORS.grid}
              strokeDasharray="3 3"
            />
            <text
              x={padLeft - 6}
              y={tick.y + 3}
              fill={CHART_COLORS.text}
              fontSize="10"
              textAnchor="end"
            >
              {tick.label}
            </text>
          </g>
        ))}

        {series.map((s) => {
          const points = s.values
            .map((v, i) => `${padLeft + i * stepX},${toY(v)}`)
            .join(' ')
          return (
            <polyline
              key={s.name}
              points={points}
              fill="none"
              stroke={s.color}
              strokeWidth="2"
              strokeLinejoin="round"
              strokeLinecap="round"
            />
          )
        })}

        {labels.map((label, i) => {
          // 标签过多时隔位显示，避免文字重叠。
          const skip = labels.length > 8 ? Math.ceil(labels.length / 8) : 1
          if (i % skip !== 0 && i !== labels.length - 1) {
            return null
          }
          return (
            <text
              key={`${label}-${i}`}
              x={padLeft + i * stepX}
              y={height - 8}
              fill={CHART_COLORS.text}
              fontSize="10"
              textAnchor="middle"
            >
              {label}
            </text>
          )
        })}
      </svg>

      <div className="chart-legend">
        {series.map((s) => (
          <span key={s.name}>
            <span
              className="legend-dot"
              style={{ background: s.color }}
            />
            {s.name}
            {unit && `（${unit}）`}
          </span>
        ))}
      </div>
    </div>
  )
}

/** BarChartProps 是柱状图属性。 */
export interface BarChartProps {
  /** labels 是 X 轴标签。 */
  labels: string[]
  /** values 是各柱的数值。 */
  values: number[]
  /** color 是柱子颜色。 */
  color?: string
  /** height 是图表高度（像素）。 */
  height?: number
  /** unit 是数值单位后缀。 */
  unit?: string
}

/**
 * 柱状图。
 *
 * 参数说明：
 *   - labels: [string[]] X 轴标签
 *   - values: [number[]] 各柱数值
 *   - color: [string] 柱子颜色，默认蓝色
 *   - height: [number] 高度，默认 220
 *   - unit: [string] 单位，默认空串
 */
export function BarChart({
  labels,
  values,
  color = CHART_COLORS.accent,
  height = 220,
  unit = '',
}: BarChartProps) {
  const width = 720
  const padLeft = 48
  const padRight = 16
  const padTop = 12
  const padBottom = 28

  if (labels.length === 0 || values.length === 0) {
    return <div className="empty">还没有可展示的数据——所选范围内没有产生记录，换个时间范围试试。</div>
  }

  const max = Math.max(...values, 1)
  const innerW = width - padLeft - padRight
  const innerH = height - padTop - padBottom
  const slot = innerW / values.length
  const barW = Math.max(4, Math.min(38, slot * 0.6))

  const ticks = [0, 0.5, 1].map((ratio) => ({
    y: padTop + innerH - ratio * innerH,
    label: formatNumber(max * ratio),
  }))

  return (
    <div>
      <svg
        className="chart"
        viewBox={`0 0 ${width} ${height}`}
        preserveAspectRatio="xMidYMid meet"
        role="img"
      >
        {ticks.map((tick) => (
          <g key={tick.y}>
            <line
              x1={padLeft}
              y1={tick.y}
              x2={width - padRight}
              y2={tick.y}
              stroke={CHART_COLORS.grid}
              strokeDasharray="3 3"
            />
            <text
              x={padLeft - 6}
              y={tick.y + 3}
              fill={CHART_COLORS.text}
              fontSize="10"
              textAnchor="end"
            >
              {tick.label}
            </text>
          </g>
        ))}

        {values.map((v, i) => {
          const h = max === 0 ? 0 : (v / max) * innerH
          const x = padLeft + slot * i + (slot - barW) / 2
          const y = padTop + innerH - h
          return (
            <g key={`${labels[i]}-${i}`}>
              <rect
                x={x}
                y={y}
                width={barW}
                height={Math.max(h, v > 0 ? 1 : 0)}
                rx="3"
                fill={color}
              >
                <title>
                  {`${labels[i]}：${formatNumber(v)}${unit}`}
                </title>
              </rect>
            </g>
          )
        })}

        {labels.map((label, i) => {
          const skip = labels.length > 10 ? Math.ceil(labels.length / 10) : 1
          if (i % skip !== 0 && i !== labels.length - 1) {
            return null
          }
          return (
            <text
              key={`${label}-${i}`}
              x={padLeft + slot * i + slot / 2}
              y={height - 8}
              fill={CHART_COLORS.text}
              fontSize="10"
              textAnchor="middle"
            >
              {label}
            </text>
          )
        })}
      </svg>
    </div>
  )
}

/**
 * 格式化数字：千分位 + 大数缩写。
 *
 * 参数说明：
 *   - value: [number] 数值
 *
 * 返回说明：
 *   - [string] 格式化后的文本
 */
export function formatNumber(value: number): string {
  if (!isFinite(value)) {
    return '0'
  }
  if (Math.abs(value) >= 1000000) {
    return `${(value / 1000000).toFixed(2)}M`
  }
  if (Math.abs(value) >= 1000) {
    return `${(value / 1000).toFixed(1)}K`
  }
  return value.toLocaleString('zh-CN')
}

/**
 * 格式化金额（单位「分」→ 元）。
 *
 * 参数说明：
 *   - cents: [number] 金额，单位「分」
 *
 * 返回说明：
 *   - [string] 格式化后的文本
 */
export function formatCents(cents: number): string {
  return `¥${(cents / 100).toFixed(2)}`
}

/**
 * 格式化时间。
 *
 * 参数说明：
 *   - raw: [string] RFC3339 时间串
 *
 * 返回说明：
 *   - [string] 本地时间文本
 */
export function formatTime(raw: string | null): string {
  if (!raw) {
    return '-'
  }
  const d = new Date(raw)
  if (Number.isNaN(d.getTime())) {
    return raw
  }
  return d.toLocaleString('zh-CN', { hour12: false })
}

/**
 * DonutSlice 是环形图的一个扇区。
 */
export interface DonutSlice {
  /** name 是扇区名称。 */
  name: string
  /** value 是扇区数值。 */
  value: number
  /** color 是扇区颜色。 */
  color: string
}

/**
 * DonutChartProps 是环形图属性。
 */
export interface DonutChartProps {
  /** slices 是各扇区数据。 */
  slices: DonutSlice[]
  /** height 是图表高度（像素）。 */
  height?: number
  /** centerLabel 是圆心主标签。 */
  centerLabel?: string
  /** centerValue 是圆心主数值。 */
  centerValue?: string
}

/**
 * DonutChart 环形图。
 *
 * 参数说明：
 *   - slices: [DonutSlice[]] 扇区数据
 *   - height: [number] 高度，默认 200
 *   - centerLabel / centerValue: [string] 圆心文案
 *
 * 返回说明：
 *   - JSX 元素
 *
 * 说明：
 *
 *	用 SVG stroke-dasharray 画环，不引入图表库。
 *	适合表达「构成占比」——例如 Token 构成、错误码分布。
 *	圆心可放主指标（如总 Token 数），让图一眼可读。
 */
export function DonutChart({
  slices,
  height = 200,
  centerLabel = '',
  centerValue = '',
}: DonutChartProps) {
  const total = slices.reduce((sum, s) => sum + s.value, 0)
  if (total <= 0) {
    return <div className="empty">还没有可展示的数据——所选范围内没有产生记录，换个时间范围试试。</div>
  }

  const size = height
  const cx = size / 2
  const cy = size / 2
  const radius = size / 2 - 14
  const circumference = 2 * Math.PI * radius

  // 逐段计算 dash 偏移：起点按累计角度顺时针推进。
  let offset = 0
  const arcs = slices
    .filter((s) => s.value > 0)
    .map((s) => {
      const ratio = s.value / total
      const dash = ratio * circumference
      const arc = {
        ...s,
        dash,
        offset,
        ratio,
      }
      offset += dash
      return arc
    })

  return (
    <div className="donut-wrap">
      <svg
        className="donut"
        viewBox={`0 0 ${size} ${size}`}
        preserveAspectRatio="xMidYMid meet"
        role="img"
      >
        {arcs.map((a) => (
          <circle
            key={a.name}
            cx={cx}
            cy={cy}
            r={radius}
            fill="none"
            stroke={a.color}
            strokeWidth={16}
            strokeDasharray={`${a.dash} ${circumference - a.dash}`}
            strokeDashoffset={-a.offset}
            transform={`rotate(-90 ${cx} ${cy})`}
          >
            <title>{`${a.name}：${formatNumber(a.value)}（${(a.ratio * 100).toFixed(1)}%）`}</title>
          </circle>
        ))}
        {centerValue && (
          <>
            <text
              x={cx}
              y={cy - 2}
              fill="#f4f4f8"
              fontSize="20"
              fontWeight="600"
              textAnchor="middle"
            >
              {centerValue}
            </text>
            <text
              x={cx}
              y={cy + 16}
              fill="#8e8ea3"
              fontSize="11"
              textAnchor="middle"
            >
              {centerLabel}
            </text>
          </>
        )}
      </svg>
      <div className="donut-legend">
        {arcs.map((a) => (
          <span key={a.name}>
            <span className="legend-dot" style={{ background: a.color }} />
            {a.name}
            <span className="donut-legend-value">
              {(a.ratio * 100).toFixed(1)}%
            </span>
          </span>
        ))}
      </div>
    </div>
  )
}

/**
 * StackedAreaSeries 是堆叠面积图的一个层。
 */
export interface StackedAreaSeries {
  /** name 是系列名。 */
  name: string
  /** color 是填充色。 */
  color: string
  /** values 是各时间桶的数值，与 labels 等长。 */
  values: number[]
}

/**
 * StackedAreaChartProps 是堆叠面积图属性。
 */
export interface StackedAreaChartProps {
  /** labels 是 X 轴标签。 */
  labels: string[]
  /** series 是各层数据，从下往上堆叠。 */
  series: StackedAreaSeries[]
  /** height 是图表高度（像素）。 */
  height?: number
  /** unit 是数值单位后缀。 */
  unit?: string
}

/**
 * StackedAreaChart 堆叠面积图。
 *
 * 参数说明：
 *   - labels: [string[]] X 轴标签
 *   - series: [StackedAreaSeries[]] 各层数据
 *   - height: [number] 高度，默认 220
 *   - unit: [string] 单位后缀
 *
 * 返回说明：
 *   - JSX 元素
 *
 * 说明：
 *
 *	表达「随时间变化的构成」——例如 Token 的输入/输出/缓存三部分占比。
 *	每层是累计值（底层 + 上层），因此适合看「总量 + 结构」的组合，
 *	而普通多线图在系列多时会互相遮挡。
 */
export function StackedAreaChart({
  labels,
  series,
  height = 220,
  unit = '',
}: StackedAreaChartProps) {
  const width = 720
  const padLeft = 48
  const padRight = 16
  const padTop = 12
  const padBottom = 28

  if (labels.length === 0 || series.length === 0) {
    return <div className="empty">还没有可展示的数据——所选范围内没有产生记录，换个时间范围试试。</div>
  }

  // 累计值：第 i 层的高度 = 前 i 层之和。
  const stacked = series.map((_, idx) => {
    const acc = new Array<number>(labels.length).fill(0)
    for (let i = 0; i < idx; i += 1) {
      for (let j = 0; j < labels.length; j += 1) {
        acc[j] += series[i].values[j] ?? 0
      }
    }
    return acc
  })

  const totals = labels.map((_, j) =>
    series.reduce((sum, s) => sum + (s.values[j] ?? 0), 0),
  )
  const max = Math.max(...totals, 1)
  const innerW = width - padLeft - padRight
  const innerH = height - padTop - padBottom
  const stepX = labels.length > 1 ? innerW / (labels.length - 1) : 0

  const toY = (value: number) =>
    padTop + innerH - (value / max) * innerH

  const ticks = [0, 0.5, 1].map((ratio) => ({
    y: padTop + innerH - ratio * innerH,
    label: formatNumber(max * ratio),
  }))

  return (
    <div>
      <svg
        className="chart"
        viewBox={`0 0 ${width} ${height}`}
        preserveAspectRatio="xMidYMid meet"
        role="img"
      >
        {ticks.map((tick) => (
          <g key={tick.y}>
            <line
              x1={padLeft}
              y1={tick.y}
              x2={width - padRight}
              y2={tick.y}
              stroke={CHART_COLORS.grid}
              strokeDasharray="3 3"
            />
            <text
              x={padLeft - 6}
              y={tick.y + 3}
              fill={CHART_COLORS.text}
              fontSize="10"
              textAnchor="end"
            >
              {tick.label}
            </text>
          </g>
        ))}

        {series.map((s, idx) => {
          const lower = stacked[idx]
          const upper = stacked[idx].map(
            (v, j) => v + (s.values[j] ?? 0),
          )
          const upperPts = upper
            .map((v, i) => `${padLeft + i * stepX},${toY(v)}`)
            .join(' ')
          const lowerPts = lower
            .slice()
            .reverse()
            .map((v, ri) => {
              const i = lower.length - 1 - ri
              return `${padLeft + i * stepX},${toY(v)}`
            })
            .join(' ')
          return (
            <g key={s.name}>
              <polygon
                points={`${upperPts} ${lowerPts}`}
                fill={s.color}
                fillOpacity={0.55}
                stroke={s.color}
                strokeWidth={1.5}
                strokeLinejoin="round"
              />
              <polyline
                points={upperPts}
                fill="none"
                stroke={s.color}
                strokeWidth={2}
                strokeLinejoin="round"
                strokeLinecap="round"
              />
            </g>
          )
        })}

        {labels.map((label, i) => {
          const skip = labels.length > 8 ? Math.ceil(labels.length / 8) : 1
          if (i % skip !== 0 && i !== labels.length - 1) {
            return null
          }
          return (
            <text
              key={`${label}-${i}`}
              x={padLeft + i * stepX}
              y={height - 8}
              fill={CHART_COLORS.text}
              fontSize="10"
              textAnchor="middle"
            >
              {label}
            </text>
          )
        })}
      </svg>

      <div className="chart-legend">
        {series.map((s) => (
          <span key={s.name}>
            <span className="legend-dot" style={{ background: s.color }} />
            {s.name}
            {unit && `（${unit}）`}
          </span>
        ))}
      </div>
    </div>
  )
}

/**
 * HorizontalBarChartProps 是横向条形图属性。
 */
export interface HorizontalBarChartProps {
  /** items 是条目数据。 */
  items: { name: string; value: number; extra?: string }[]
  /** color 是条形颜色。 */
  color?: string
  /** unit 是数值单位后缀。 */
  unit?: string
}

/**
 * HorizontalBarChart 横向条形图。
 *
 * 参数说明：
 *   - items: [{name, value, extra}] 条目数据，按传入顺序排列
 *   - color: [string] 条形颜色，默认靛色
 *   - unit: [string] 单位后缀
 *
 * 返回说明：
 *   - JSX 元素
 *
 * 说明：
 *
 *	标签较长的场景（如模型名、错误码）用横向条形更易读——
 *	竖排柱状图会把标签挤成斜排的小字。
 */
export function HorizontalBarChart({
  items,
  color = CHART_COLORS.accent,
  unit = '',
}: HorizontalBarChartProps) {
  if (items.length === 0) {
    return <div className="empty">还没有可展示的数据——所选范围内没有产生记录，换个时间范围试试。</div>
  }

  const max = Math.max(...items.map((i) => i.value), 1)

  return (
    <div className="hbar">
      {items.map((item) => {
        const pct = (item.value / max) * 100
        return (
          <div className="hbar-row" key={item.name}>
            <div className="hbar-label" title={item.name}>
              {item.name}
            </div>
            <div className="hbar-track">
              <div
                className="hbar-fill"
                style={{ width: `${pct}%`, background: color }}
              />
            </div>
            <div className="hbar-value">
              {formatNumber(item.value)}
              {unit}
              {item.extra && (
                <span className="hbar-extra">{item.extra}</span>
              )}
            </div>
          </div>
        )
      })}
    </div>
  )
}
