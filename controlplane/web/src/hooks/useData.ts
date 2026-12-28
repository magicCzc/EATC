/**
 * 通用数据加载 hooks。
 *
 * 说明：
 *   - useAsyncData：单次异步请求的标准封装（加载态 / 错误态 / 取消竞态）。
 *   - usePagedList：limit+1 探测分页的标准封装，配合 Pager 组件使用。
 *   - 此前每个页面都手写一遍 cancelled 标记 + loading/error 状态，
 *     共 21 处重复样板，收敛到这两个 hook 后页面只剩业务逻辑。
 */

import { useCallback, useEffect, useRef, useState } from 'react'

/**
 * useAsyncData 的返回结构。
 */
export interface AsyncDataState<T> {
  /** data 是请求成功后的数据，未加载完成时为 null。 */
  data: T | null
  /** loading 是否正在加载。 */
  loading: boolean
  /** error 是错误信息，空串表示无错误。 */
  error: string
  /** reload 手动重新触发一次请求。 */
  reload: () => void
}

/**
 * useAsyncData 单次异步请求封装。
 *
 * 参数说明：
 *   - fetcher: [() => Promise<T>] 请求函数，须用 useCallback 或模块级函数保持稳定
 *   - deps: [unknown[]] 依赖数组，变化时自动重新请求
 *
 * 返回说明：
 *   - [AsyncDataState<T>] 数据 / 加载态 / 错误态 / 手动刷新
 *
 * 说明：
 *   - 内部用 cancelled 标记处理组件卸载与竞态：
 *     旧请求返回时不再写入状态，避免「翻页后旧数据闪回」。
 */
export function useAsyncData<T>(
  fetcher: () => Promise<T>,
  deps: unknown[],
): AsyncDataState<T> {
  const [data, setData] = useState<T | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  // tick 是手动刷新计数器，reload 时 +1 触发 effect 重跑。
  const [tick, setTick] = useState(0)

  useEffect(() => {
    let cancelled = false
    setLoading(true)
    fetcher()
      .then((result) => {
        if (!cancelled) {
          setData(result)
          setError('')
        }
      })
      .catch((err) => {
        if (!cancelled) {
          setError((err as Error).message)
        }
      })
      .finally(() => {
        if (!cancelled) {
          setLoading(false)
        }
      })
    return () => {
      cancelled = true
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...deps, tick])

  const reload = useCallback(() => setTick((t) => t + 1), [])

  return { data, loading, error, reload }
}

/**
 * usePagedList 的返回结构。
 */
export interface PagedListState<T> {
  /** items 是当前页数据（已裁回标准页大小）。 */
  items: T[]
  /** page 是当前页码，从 1 开始。 */
  page: number
  /** setPage 跳转到指定页码。 */
  setPage: (page: number) => void
  /** hasMore 是否还有下一页（探测结果）。 */
  hasMore: boolean
  /** loading 是否正在加载。 */
  loading: boolean
  /** error 是错误信息，空串表示无错误。 */
  error: string
  /** reload 以当前页码重新请求。 */
  reload: () => void
}

/**
 * usePagedList limit+1 探测分页封装。
 *
 * 参数说明：
 *   - fetcher: [(limit: number, offset: number) => Promise<T[]>]
 *     请求函数：内部按 limit 请求即可，探测逻辑由本 hook 处理
 *   - pageSize: [number] 每页条数
 *   - deps: [unknown[]] 筛选条件依赖，变化时自动回到第一页重新查询
 *
 * 返回说明：
 *   - [PagedListState<T>] 分页状态与操作方法
 *
 * 说明：
 *   - 请求 limit = pageSize + 1，多取一条判断是否有下一页，
 *     渲染数据裁回 pageSize，免去后端 COUNT 查询。
 */
export function usePagedList<T>(
  fetcher: (limit: number, offset: number) => Promise<T[]>,
  pageSize: number,
  deps: unknown[],
): PagedListState<T> {
  const [items, setItems] = useState<T[]>([])
  const [page, setPage] = useState(1)
  const [hasMore, setHasMore] = useState(false)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [tick, setTick] = useState(0)

  useEffect(() => {
    let cancelled = false
    setLoading(true)
    fetcher(pageSize + 1, (page - 1) * pageSize)
      .then((data) => {
        if (cancelled) {
          return
        }
        // 多取的一条存在 ⇒ 有下一页；渲染数据裁回标准页大小。
        setHasMore(data.length > pageSize)
        setItems(data.slice(0, pageSize))
        setError('')
      })
      .catch((err) => {
        if (!cancelled) {
          setError((err as Error).message)
        }
      })
      .finally(() => {
        if (!cancelled) {
          setLoading(false)
        }
      })
    return () => {
      cancelled = true
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [page, ...deps, tick])

  const reload = useCallback(() => setTick((t) => t + 1), [])

  return { items, page, setPage, hasMore, loading, error, reload }
}

/**
 * ConfirmState 是确认对话框状态（供 ConfirmDialog 使用）。
 *
 * 说明：
 *   - 管理「待确认动作」的打开 / 关闭 / 提交中状态，
 *     页面只需传入标题、提示与执行函数。
 */
export interface ConfirmState {
  /** open 是否打开对话框。 */
  open: boolean
  /** title 是对话框标题。 */
  title: string
  /** message 是确认提示内容。 */
  message: string
  /** danger 是否危险操作（红色按钮）。 */
  danger: boolean
  /** submitting 是否提交中。 */
  submitting: boolean
  /** confirm 打开对话框并登记待执行动作。 */
  confirm: (
    title: string,
    message: string,
    action: () => Promise<void>,
    danger?: boolean,
  ) => void
  /** accept 执行待确认动作，成功后自动关闭。 */
  accept: () => Promise<void>
  /** close 关闭对话框并清理待执行动作。 */
  close: () => void
}

/**
 * useConfirm 管理确认对话框状态。
 *
 * 返回说明：
 *   - [ConfirmState] 对话框状态与操作方法
 *
 * 使用示例：
 *   const confirmBox = useConfirm()
 *   confirmBox.confirm('删除模型', '确认删除？', async () => { ... })
 *   <ConfirmDialog state={confirmBox} />
 */
export function useConfirm(): ConfirmState {
  const [state, setState] = useState<{
    title: string
    message: string
    danger: boolean
  } | null>(null)
  const [submitting, setSubmitting] = useState(false)
  // ref 持有 action，避免对话框打开期间闭包过期。
  const actionRef = useRef<(() => Promise<void>) | null>(null)

  const confirm = useCallback(
    (
      title: string,
      message: string,
      action: () => Promise<void>,
      danger = true,
    ) => {
      actionRef.current = action
      setState({ title, message, danger })
    },
    [],
  )

  const close = useCallback(() => {
    actionRef.current = null
    setState(null)
    setSubmitting(false)
  }, [])

  const accept = useCallback(async () => {
    const action = actionRef.current
    if (!action) {
      return
    }
    setSubmitting(true)
    try {
      await action()
      close()
    } finally {
      setSubmitting(false)
    }
  }, [close])

  return {
    open: state !== null,
    title: state?.title ?? '',
    message: state?.message ?? '',
    danger: state?.danger ?? false,
    submitting,
    confirm,
    accept,
    close,
  }
}
