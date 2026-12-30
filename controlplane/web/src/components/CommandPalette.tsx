/**
 * 命令面板（⌘K）：控制台的第一导航入口。
 *
 * 交互设计：
 *   - 全局快捷键 ⌘K / Ctrl+K 唤起，Esc 关闭。
 *   - 输入即过滤（子串匹配，不做拼音首字处理）。
 *   - ↑↓ 在结果间移动，Enter 跳转；鼠标悬停同步高亮。
 *   - 结果分三段渲染：页面导航 → 实体（模型/企业/密钥）→ 快捷动作。
 *
 * WHY 要能搜到实体（不只是页面）：
 *   原来面板只能搜页面名。用户想找「叫 XXX 的那个模型」时，
 *   必须先知道它在哪一页、去那一页、再在表格里翻——
 *   三步。成熟控制台的做法是直接搜实体、一步直达。
 *   生活化比喻：不是让你「先走到仓库再找货架」，
 *   而是让店员直接把那件商品递给你。
 *
 * 说明：
 *   - 权限过滤复用 useAuth().hasPermission，与侧栏口径一致。
 *   - 实体数据懒加载：面板打开后才拉取，关闭时释放。
 *   - 纯前端组件，不引入 cmdk 等第三方库。
 */

import { useEffect, useMemo, useRef, useState } from 'react'
import { useNavigate } from 'react-router-dom'
import { NAV_ICONS, visibleNavGroups } from '../config/navConfig'
import { useAuth } from '../auth/AuthContext'
import { fetchModels, fetchTenants } from '../api/manage'
import type { Model, Tenant } from '../api/types'

/**
 * CommandPaletteProps 是命令面板属性。
 */
interface CommandPaletteProps {
  /** open 是否打开。 */
  open: boolean
  /** onClose 关闭回调。 */
  onClose: () => void
  /** platformView 平台管理员是否处于平台运营视图（决定搜索哪组导航）。 */
  platformView: boolean
}

/**
 * NavIcon 渲染导航图标。
 *
 * 参数说明：
 *   - name: [string] 图标名
 */
function NavIcon({ name }: { name: string }) {
  return (
    <svg
      className="nav-icon"
      viewBox="0 0 16 16"
      width="14"
      height="14"
      aria-hidden="true"
    >
      <path d={NAV_ICONS[name] ?? ''} fill="currentColor" />
    </svg>
  )
}

/**
 * PaletteItem 是命令面板的一条结果。
 */
interface PaletteItem {
  /** id 是唯一标识。 */
  id: string
  /** group 是分组名。 */
  group: string
  /** label 是主标题。 */
  label: string
  /** hint 是副标题，说明这条结果是什么。 */
  hint?: string
  /** icon 是图标名（页面项用）。 */
  icon?: string
  /** path 是跳转路径。 */
  path: string
}

/**
 * CommandPalette 命令面板组件。
 *
 * 参数说明：
 *   - open: [boolean] 是否打开
 *   - onClose: [() => void] 关闭回调
 *   - platformView: [boolean] 平台管理员是否处于平台运营视图
 *
 * 异常情况：
 *   - 无匹配结果时展示空态提示与「去哪儿」的建议。
 *   - 实体数据拉取失败时静默降级为仅搜页面，不阻塞面板使用。
 */
export default function CommandPalette({
  open,
  onClose,
  platformView,
}: CommandPaletteProps) {
  const navigate = useNavigate()
  const { hasPermission, isPlatformAdmin } = useAuth()
  const [query, setQuery] = useState('')
  // activeIndex 是键盘高亮项在扁平结果中的下标。
  const [activeIndex, setActiveIndex] = useState(0)
  const inputRef = useRef<HTMLInputElement>(null)
  const listRef = useRef<HTMLDivElement>(null)
  // models 与 tenants 是懒加载的实体数据，用于搜「具体某个模型/企业」。
  const [models, setModels] = useState<Model[]>([])
  const [tenants, setTenants] = useState<Tenant[]>([])

  // 打开时拉取实体数据：只在面板打开的那一瞬拉一次，不做后台轮询。
  //
  // WHY 失败不报错：实体搜索是增强项，
  // 拉不到时面板依然能搜页面，不该让整个面板罢工。
  useEffect(() => {
    if (!open) {
      return
    }
    let cancelled = false
    const load = async () => {
      const tasks: Promise<void>[] = []
      if (hasPermission('model:read')) {
        tasks.push(
          fetchModels()
            .then((data) => {
              if (!cancelled) {
                setModels(data)
              }
            })
            .catch(() => undefined),
        )
      }
      if (isPlatformAdmin) {
        tasks.push(
          fetchTenants()
            .then((data) => {
              if (!cancelled) {
                setTenants(data)
              }
            })
            .catch(() => undefined),
        )
      }
      await Promise.all(tasks)
    }
    void load()
    return () => {
      cancelled = true
    }
  }, [open, hasPermission, isPlatformAdmin])

  // 扁平化身份可见的导航项（视图 + 权限码，与侧栏同一过滤口径）。
  const navItems = useMemo(() => {
    const groups = visibleNavGroups(hasPermission, isPlatformAdmin, platformView)
    return groups.flatMap((group) =>
      group.items.map((item) => ({ ...item, group: group.title })),
    )
  }, [hasPermission, isPlatformAdmin, platformView])

  // 统一结果：页面导航 + 实体 + 快捷动作，按关键词过滤。
  const results = useMemo(() => {
    const q = query.trim().toLowerCase()

    // 页面项：显示名、路径、分组名任一命中即算匹配。
    const pageItems: PaletteItem[] = navItems
      .filter(
        (item) =>
          !q ||
          item.label.toLowerCase().includes(q) ||
          item.path.toLowerCase().includes(q) ||
          item.group.toLowerCase().includes(q),
      )
      .map((item) => ({
        id: `page:${item.path}`,
        group: '页面',
        label: item.label,
        hint: item.desc,
        icon: item.icon,
        path: item.path,
      }))

    // 实体项：模型与企业。
    //
    // WHY 只在有查询词时才显示实体：
    //   空查询下列出几十个模型名会淹没页面导航，
    //   而用户打开面板多半是想「跳到某个页面」。
    const entityItems: PaletteItem[] = []
    if (q) {
      models
        .filter(
          (m) =>
            m.slug.toLowerCase().includes(q) ||
            m.name.toLowerCase().includes(q),
        )
        .slice(0, 8)
        .forEach((m) => {
          entityItems.push({
            id: `model:${m.id}`,
            group: '模型',
            label: m.name || m.slug,
            hint: `${m.slug} · ${m.status}`,
            path: `/supply?model=${encodeURIComponent(m.slug)}`,
          })
        })
      tenants
        .filter(
          (t) =>
            t.slug.toLowerCase().includes(q) ||
            t.name.toLowerCase().includes(q),
        )
        .slice(0, 6)
        .forEach((t) => {
          entityItems.push({
            id: `tenant:${t.id}`,
            group: '企业',
            label: t.name || t.slug,
            hint: `${t.slug} · ${t.status}`,
            // 带 slug 参数跳转：目标页据此过滤并高亮该行，
            // 避免「跳过去了还得自己在一堆同名企业里翻」。
            path: `/tenants?slug=${encodeURIComponent(t.slug)}`,
          })
        })
    }

    // 快捷动作：给「不知道该去哪」的用户一条明路。
    const actionItems: PaletteItem[] = q
      ? []
      : [
          {
            id: 'action:models',
            group: '快速开始',
            label: '接入第一个模型',
            hint: '配置渠道、模型与价格，账单才有数字',
            icon: 'supply',
            path: '/supply',
          },
          {
            id: 'action:key',
            group: '快速开始',
            label: '创建访问密钥',
            hint: '业务方拿这个密钥调用模型',
            icon: 'key',
            path: '/workspace',
          },
          {
            id: 'action:policy',
            group: '快速开始',
            label: '设置额度上限',
            hint: '防止某个部门把预算花超',
            icon: 'policy',
            path: '/policy-budget',
          },
        ]

    return [...pageItems, ...entityItems, ...actionItems]
  }, [query, navItems, models, tenants])

  // 打开时聚焦输入框并重置状态。
  useEffect(() => {
    if (open) {
      setQuery('')
      setActiveIndex(0)
      // 等一帧再聚焦，确保面板已完成渲染。
      requestAnimationFrame(() => inputRef.current?.focus())
    }
  }, [open])

  // 结果变化时重置高亮到第一项。
  useEffect(() => {
    setActiveIndex(0)
  }, [query])

  // 高亮项滚出可视区时自动滚动对齐。
  useEffect(() => {
    const listEl = listRef.current
    if (!listEl) {
      return
    }
    const activeEl = listEl.querySelector<HTMLElement>('.cmdk-item.active')
    activeEl?.scrollIntoView({ block: 'nearest' })
  }, [activeIndex])

  if (!open) {
    return null
  }

  /**
   * go 跳转到指定路径并关闭面板。
   *
   * 参数说明：
   *   - path: [string] 目标路由
   */
  function go(path: string) {
    navigate(path)
    onClose()
  }

  /**
   * onKeyDown 处理键盘导航。
   *
   * 参数说明：
   *   - e: [React.KeyboardEvent] 键盘事件
   */
  function onKeyDown(e: React.KeyboardEvent) {
    if (e.key === 'Escape') {
      onClose()
      return
    }
    if (e.key === 'ArrowDown') {
      e.preventDefault()
      setActiveIndex((i) => Math.min(i + 1, results.length - 1))
    } else if (e.key === 'ArrowUp') {
      e.preventDefault()
      setActiveIndex((i) => Math.max(i - 1, 0))
    } else if (e.key === 'Enter') {
      e.preventDefault()
      const target = results[activeIndex]
      if (target) {
        go(target.path)
      }
    }
  }

  // 按分组重组过滤结果用于渲染。
  let lastGroup = ''

  return (
    <div className="cmdk-overlay" onClick={onClose}>
      <div
        className="cmdk"
        role="dialog"
        aria-modal="true"
        aria-label="命令面板"
        onClick={(e) => e.stopPropagation()}
        onKeyDown={onKeyDown}
      >
        <input
          ref={inputRef}
          className="cmdk-input"
          placeholder="搜页面、模型、企业…（如：成本、gpt-4o、acme）"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          role="combobox"
          aria-expanded={results.length > 0}
          aria-activedescendant={
            results[activeIndex] ? `cmdk-opt-${activeIndex}` : undefined
          }
        />

        <div className="cmdk-list" ref={listRef}>
          {results.length === 0 ? (
            <div className="cmdk-empty">
              没找到「{query}」。
              <br />
              试试搜「成本」看用量页，或搜模型名（如 gpt-4o）直接跳过去。
            </div>
          ) : (
            results.map((item, i) => {
              const showGroupLabel = item.group !== lastGroup
              lastGroup = item.group
              return (
                <div key={item.id}>
                  {showGroupLabel && (
                    <div className="cmdk-group-label">{item.group}</div>
                  )}
                  <div
                    id={`cmdk-opt-${i}`}
                    className={i === activeIndex ? 'cmdk-item active' : 'cmdk-item'}
                    onMouseEnter={() => setActiveIndex(i)}
                    onClick={() => go(item.path)}
                  >
                    {item.icon ? (
                      <NavIcon name={item.icon} />
                    ) : (
                      <span className="cmdk-item-dot" />
                    )}
                    <span className="cmdk-item-text">
                      <span className="cmdk-item-label">{item.label}</span>
                      {item.hint ? (
                        <span className="cmdk-item-hint">{item.hint}</span>
                      ) : null}
                    </span>
                  </div>
                </div>
              )
            })
          )}
        </div>

        <div className="cmdk-footer">
          <span>
            <kbd>↑</kbd>
            <kbd>↓</kbd> 选择
          </span>
          <span>
            <kbd>Enter</kbd> 跳转
          </span>
          <span>
            <kbd>Esc</kbd> 关闭
          </span>
        </div>
      </div>
    </div>
  )
}
