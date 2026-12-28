/**
 * 命令面板（⌘K）：AI 时代控制台的第一导航入口。
 *
 * 交互设计：
 *   - 全局快捷键 ⌘K / Ctrl+K 唤起，Esc 关闭。
 *   - 输入即过滤（拼音首字不处理，直接子串匹配 label/path）。
 *   - ↑↓ 在结果间移动，Enter 跳转；鼠标悬停同步高亮。
 *   - 结果按导航分组渲染，与侧栏信息架构一致。
 *
 * 说明：
 *   - 权限过滤复用 useAuth().hasPermission，与侧栏口径一致。
 *   - 纯前端组件，不引入 cmdk 等第三方库。
 */

import { useEffect, useMemo, useRef, useState } from 'react'
import { useNavigate } from 'react-router-dom'
import { NAV_ICONS, visibleNavGroups } from '../config/navConfig'
import { useAuth } from '../auth/AuthContext'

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
 * CommandPalette 命令面板组件。
 *
 * 参数说明：
 *   - open: [boolean] 是否打开
 *   - onClose: [() => void] 关闭回调
 *
 * 异常情况：
 *   - 无匹配结果时展示空态提示。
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

  // 扁平化身份可见的导航项（视图 + 权限码，与侧栏同一过滤口径）。
  const results = useMemo(() => {
    const q = query.trim().toLowerCase()
    const groups = visibleNavGroups(hasPermission, isPlatformAdmin, platformView)

    const flat = groups.flatMap((group) =>
      group.items.map((item) => ({ ...item, group: group.title })),
    )
    if (!q) {
      return flat
    }
    // 子串匹配显示名、路径或分组名。
    return flat.filter(
      (item) =>
        item.label.toLowerCase().includes(q) ||
        item.path.toLowerCase().includes(q) ||
        item.group.toLowerCase().includes(q),
    )
  }, [query, hasPermission, isPlatformAdmin, platformView])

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
          placeholder="搜索页面…（如：成本、模型、audit）"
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
              没有匹配「{query}」的页面
            </div>
          ) : (
            results.map((item, i) => {
              const showGroupLabel = item.group !== lastGroup
              lastGroup = item.group
              return (
                <div key={item.path}>
                  {showGroupLabel && (
                    <div className="cmdk-group-label">{item.group}</div>
                  )}
                  <div
                    id={`cmdk-opt-${i}`}
                    className={i === activeIndex ? 'cmdk-item active' : 'cmdk-item'}
                    onMouseEnter={() => setActiveIndex(i)}
                    onClick={() => go(item.path)}
                  >
                    <NavIcon name={item.icon} />
                    {item.label}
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
