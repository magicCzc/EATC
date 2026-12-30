/**
 * CollapsibleAlert 是「可折叠告警条」组件。
 *
 * WHY 需要它（为什么不能让告警条平铺全部明细）：
 *
 *   实测案例：模型未配价告警会列出 17 个模型 slug，
 *   平铺出来是 5 行、每行几十个字符的模型 ID。
 *   用户第一眼看到的是一坨乱码，而不是「有 17 件事要做」这个结论——
 *   告警条本该是最重要的一句话，却被最没营养的明细淹没了。
 *
 *   生活化比喻：消防警报写「3 号楼 4 层起火」，而不是列出每一个火星坐标。
 *   先说结论（几个、需要你做什么），细节收在「展开」里，需要时再看。
 *
 * 使用示例：
 *   <CollapsibleAlert
 *     tone="warn"
 *     title="17 个模型尚未配置价格"
 *     detail="这些模型的调用成本无法核算，账单会偏低。"
 *     action={{ label: '前往补配价格', href: '/supply' }}
 *     items={unpricedModels}
 *   />
 */

import { useState } from 'react'
import { Link } from 'react-router-dom'

/**
 * CollapsibleAlertProps 是折叠告警条属性。
 */
interface CollapsibleAlertProps {
  /**
   * tone 是告警色调。
   *
   * 说明：warn=需要注意，error=出错了，info=一般提示。
   */
  tone?: 'warn' | 'error' | 'info'
  /**
   * title 是结论句：告诉用户「发生了什么」。
   *
   * IMPORTANT: 必须是结论，不是明细前缀。
   *   反例：「以下模型尚未配置价格：a、b、c」
   *   正例：「17 个模型尚未配置价格」
   */
  title: string
  /**
   * detail 是一句话解释「这意味着什么 / 该怎么办」。
   */
  detail?: string
  /**
   * items 是折叠后才展开的明细条目（如模型 ID 列表）。
   *
   * 说明：为空时不渲染展开按钮。
   */
  items?: string[]
  /**
   * action 是主行动入口：把「发现问题」直接接到「处理问题」。
   */
  action?: {
    /** label 是按钮文案，要说明去做什么。 */
    label: string
    /** href 是跳转地址。 */
    href: string
  }
}

/**
 * CollapsibleAlert 折叠告警条组件。
 *
 * 参数说明：
 *   - tone: ['warn' | 'error' | 'info'] 告警色调，默认 warn
 *   - title: [string] 结论句
 *   - detail: [string] 一句话解释
 *   - items: [string[]] 折叠后展开的明细
 *   - action: [{label: string, href: string}] 主行动入口
 *
 * 返回说明：
 *   - [JSX.Element] 告警条元素
 */
export default function CollapsibleAlert({
  tone = 'warn',
  title,
  detail,
  items,
  action,
}: CollapsibleAlertProps) {
  // expanded 控制明细区是否展开，默认收起。
  const [expanded, setExpanded] = useState(false)
  const hasItems = Boolean(items && items.length > 0)

  return (
    <div className={`alert collapsible ${tone}`}>
      <div className="alert-body">
        {/* 结论句：始终可见，这是用户唯一需要立刻读到的信息。 */}
        <div>
          <strong>{title}</strong>
          {detail ? `　${detail}` : ''}
          {action ? (
            <>
              　
              {/* 用 Router 的 Link 而不是 <a href>：
                  后者会触发整页刷新，把 SPA 状态与已加载数据全丢掉。 */}
              <Link to={action.href}>{action.label} →</Link>
            </>
          ) : null}
        </div>

        {/* 明细区：默认收起，用户想看细节时再展开。 */}
        {hasItems ? (
          <>
            <div className="alert-toggle-row">
              <button
                type="button"
                className="alert-toggle"
                onClick={() => setExpanded((v) => !v)}
                aria-expanded={expanded}
              >
                {expanded
                  ? '收起明细'
                  : `展开明细（${items!.length} 项）`}
              </button>
            </div>
            {expanded ? (
              <div className="alert-details">
                {items!.map((item) => (
                  <span key={item} className="mono">
                    {item}
                  </span>
                ))}
              </div>
            ) : null}
          </>
        ) : null}
      </div>
    </div>
  )
}
