/**
 * Pager：通用「上一页 / 下一页」分页条。
 *
 * 说明：
 *   - 三个流水页（调用流水 / 成本明细 / 审计日志）共用，
 *     后端不带 total（用 limit+1 探测是否有下一页），
 *     因此只提供前进/后退，不显示总页数。
 *   - offset 语义：page 从 1 开始，offset = (page-1) * pageSize。
 */

/**
 * Pager 组件属性。
 */
interface PagerProps {
  // page 当前页码，从 1 开始。
  page: number
  // pageSize 每页条数。
  pageSize: number
  // hasMore 是否还有下一页（由调用方用 limit+1 探测）。
  hasMore: boolean
  // loading 数据加载中时禁用按钮。
  loading: boolean
  // onChange 页码变化回调（传入新页码）。
  onChange: (page: number) => void
}

/**
 * Pager 渲染分页条。
 *
 * 参数说明：
 *   - props: [PagerProps] 见接口注释
 *
 * 返回说明：
 *   - [JSX.Element] 分页条元素
 */
export default function Pager({
  page,
  pageSize,
  hasMore,
  loading,
  onChange,
}: PagerProps) {
  return (
    <div className="pager">
      <button
        className="btn sm"
        disabled={page <= 1 || loading}
        onClick={() => onChange(page - 1)}
      >
        ← 上一页
      </button>
      <span className="pager-info">
        第 <b>{page}</b> 页 · 每页 {pageSize} 条
      </span>
      <button
        className="btn sm"
        disabled={!hasMore || loading}
        onClick={() => onChange(page + 1)}
      >
        下一页 →
      </button>
    </div>
  )
}
