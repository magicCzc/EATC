/**
 * 主布局：左侧导航 + 顶栏 + 内容区（P1 双视图版）。
 *
 * 设计要点（AI 时代控制台）：
 *   - 双视图 IA：平台管理员默认「平台运营视图」（供给/对账/审计），
 *     可切到「企业工作台视图」并代入某家企业；
 *     租户主体永远处于企业视图且不可切换。
 *   - 顶栏左侧是视图身份徽标 + 企业代入选择器（仅平台管理员可见）。
 *   - 顶栏中央是 ⌘K 命令面板入口（键盘优先交互的标配）。
 *   - 导航带图标与渐变光条激活态；窄屏折为顶部横条（见 CSS）。
 *   - PlatformViewContext.Provider 在此包裹 Outlet，
 *     页面通过 usePlatformView() 读取视图状态决定 tenant 传参。
 */

import { useEffect, useMemo, useState } from 'react'
import { NavLink, Outlet, useLocation } from 'react-router-dom'
import { useAuth } from '../auth/AuthContext'
import { NAV_ICONS, pageTitleFor, visibleNavGroups } from '../config/navConfig'
import CommandPalette from '../components/CommandPalette'
import { fetchTenants } from '../api/manage'
import type { Tenant } from '../api/types'
import { PlatformViewContext, type PlatformViewState } from '../App'

/**
 * ViewSwitcherBar 是顶栏左侧的视图切换与企业代入条。
 *
 * 说明：
 *   - 仅平台管理员渲染；租户主体返回 null。
 *   - platformView=true：显示「平台运营」徽标；
 *   - platformView=false：显示「企业工作台」徽标 + 企业下拉选择器。
 *
 * 参数说明：
 *   - state: [PlatformViewState] 视图状态（受控）
 *   - tenants: [Tenant[]] 可代入的企业列表
 *   - tenantsLoading: [boolean] 企业列表加载中
 */
function ViewSwitcherBar({
  state,
  tenants,
  tenantsLoading,
}: {
  state: PlatformViewState
  tenants: Tenant[]
  tenantsLoading: boolean
}) {
  return (
    <div className="view-switcher">
      <div className="view-tabs" role="tablist" aria-label="视图切换">
        <button
          type="button"
          role="tab"
          aria-selected={!state.platformView}
          className={state.platformView ? 'view-tab' : 'view-tab active'}
          onClick={() => state.setPlatformView(false)}
        >
          企业工作台
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={state.platformView}
          className={state.platformView ? 'view-tab active' : 'view-tab'}
          onClick={() => state.setPlatformView(true)}
        >
          平台运营
        </button>
      </div>

      {/* 企业代入选择器：仅企业视图需要——平台视图看全局不需要。 */}
      {!state.platformView && (
        <select
          className="tenant-switcher"
          value={state.activeTenantId}
          onChange={(e) => state.setActiveTenantId(Number(e.target.value))}
          aria-label="代入企业"
          title="平台管理员代入企业查看"
        >
          {tenantsLoading && <option value={0}>企业加载中…</option>}
          {!tenantsLoading && tenants.length === 0 && (
            <option value={0}>无可代入企业</option>
          )}
          {tenants.map((t) => (
            <option key={t.id} value={t.id}>
              {t.name}（{t.slug}）
            </option>
          ))}
        </select>
      )}
    </div>
  )
}

/**
 * MainLayout 是控制台主布局组件。
 */
export default function MainLayout() {
  const { user, isPlatformAdmin, logout, hasPermission, tenantId } = useAuth()
  const location = useLocation()

  // ==== 平台视图状态（Provider 下发给页面）====
  // 默认：平台管理员进平台运营视图；租户主体永远 false。
  // activeTenantId 默认代入列表里第一家（拉到后回填），0 表示尚未选定。
  const [platformView, setPlatformView] = useState(isPlatformAdmin)
  const [activeTenantId, setActiveTenantId] = useState(0)
  const [tenants, setTenants] = useState<Tenant[]>([])
  const [tenantsLoading, setTenantsLoading] = useState(false)

  // 平台管理员挂载后拉一次企业列表，供代入选择器使用；租户主体不拉。
  useEffect(() => {
    if (!isPlatformAdmin) {
      return
    }
    let cancelled = false
    setTenantsLoading(true)
    fetchTenants()
      .then((ts) => {
        if (cancelled) {
          return
        }
        setTenants(ts)
        // 默认代入第一家；保留用户已选值避免覆盖。
        setActiveTenantId((cur) => (cur === 0 && ts.length > 0 ? ts[0].id : cur))
      })
      .catch(() => {
        // 拉取失败不阻塞布局：选择器显示「无可代入企业」。
      })
      .finally(() => {
        if (!cancelled) {
          setTenantsLoading(false)
        }
      })
    return () => {
      cancelled = true
    }
  }, [isPlatformAdmin])

  // 视图状态对象：每次渲染重建，Provider value 需要稳定引用时用 useMemo。
  const viewState = useMemo<PlatformViewState>(
    () => ({ platformView, setPlatformView, activeTenantId, setActiveTenantId }),
    [platformView, activeTenantId],
  )

  // activeViewTenant 是页面实际使用的租户 ID：
  //   平台管理员在企业视图 → 代入的企业（未选定回落登录会话租户）；
  //   其余情况 → 登录会话租户。
  const activeViewTenant =
    isPlatformAdmin && !platformView && activeTenantId > 0
      ? activeTenantId
      : tenantId

  const pageTitle = pageTitleFor(location.pathname)
  // paletteOpen 控制命令面板显隐。
  const [paletteOpen, setPaletteOpen] = useState(false)

  // IMPORTANT: 导航按「视图 + 权限」双维过滤——
  //   平台管理员在平台视图看供给/财务组，切企业视图看企业五页组；
  //   租户主体恒为企业视图。与路由守卫（RequirePermission）双层防线。
  const navGroups = useMemo(
    () => visibleNavGroups(hasPermission, isPlatformAdmin, platformView),
    [hasPermission, isPlatformAdmin, platformView],
  )

  // 全局快捷键 ⌘K / Ctrl+K 唤起命令面板。
  useEffect(() => {
    function onKeydown(e: KeyboardEvent) {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
        e.preventDefault()
        setPaletteOpen((open) => !open)
      }
    }
    window.addEventListener('keydown', onKeydown)
    return () => window.removeEventListener('keydown', onKeydown)
  }, [])

  // displayName 取显示名首字符作头像，纯前端计算无需接口。
  const displayName = user?.display_name || user?.username || '未登录'
  const avatarChar = displayName.trim().charAt(0).toUpperCase() || '?'

  return (
    <PlatformViewContext.Provider value={viewState}>
      <div className="layout">
        <aside className="sidebar">
          <div className="brand">
            <div className="brand-title">EATC</div>
            <div className="brand-sub">AI 网关控制台</div>
          </div>

          <nav className="nav">
            {navGroups.map((group) => (
              <div key={group.title}>
                <div className="nav-group-label">{group.title}</div>
                {group.items.map((item) => (
                  <NavLink
                    key={item.path}
                    to={item.path}
                    end={item.path === '/'}
                    className={({ isActive }) =>
                      isActive ? 'nav-item active' : 'nav-item'
                    }
                    title={item.desc}
                  >
                    <svg
                      className="nav-icon"
                      viewBox="0 0 16 16"
                      width="14"
                      height="14"
                      aria-hidden="true"
                    >
                      <path d={NAV_ICONS[item.icon]} fill="currentColor" />
                    </svg>
                    {item.label}
                  </NavLink>
                ))}
              </div>
            ))}
          </nav>

          <div className="sidebar-footer">
            {isPlatformAdmin
              ? platformView
                ? '平台管理员 · 平台运营'
                : '平台管理员 · 企业工作台'
              : '企业成员'}
          </div>
        </aside>

        <div className="main">
          <header className="topbar">
            <div className="topbar-left">
              <div className="topbar-title">{pageTitle}</div>
              {isPlatformAdmin && (
                <ViewSwitcherBar
                  state={viewState}
                  tenants={tenants}
                  tenantsLoading={tenantsLoading}
                />
              )}
            </div>

            {/* 命令面板入口：伪装成搜索框的按钮，标注 ⌘K。
                WHY 说「快速跳转到」而不是「搜索页面」：
                现在它能搜模型和企业，说「搜索页面」会低估它的能力，
                用户就只会拿它找菜单，找不到就不用了。 */}
            <button
              className="topbar-search"
              onClick={() => setPaletteOpen(true)}
              aria-label="打开命令面板"
            >
              <svg
                viewBox="0 0 16 16"
                width="13"
                height="13"
                aria-hidden="true"
              >
                <path
                  d="M11.1 9.9a5.5 5.5 0 1 0-1.2 1.2l3.1 3.1a.9.9 0 0 0 1.3-1.3l-3.2-3zM6.5 10.4a3.9 3.9 0 1 1 0-7.8 3.9 3.9 0 0 1 0 7.8z"
                  fill="currentColor"
                />
              </svg>
              搜页面、模型、企业…
              <kbd>⌘K</kbd>
            </button>

            <div className="topbar-user">
              <span className="avatar" aria-hidden="true">
                {avatarChar}
              </span>
              <span>{displayName}</span>
              <button className="btn sm" onClick={logout}>
                退出登录
              </button>
            </div>
          </header>

          <main className="content">
            {/* activeViewTenant 通过 context 随 viewState 一起下发：
                页面读取 platformView/activeTenantId 自行换算。 */}
            <Outlet context={{ activeViewTenant }} />
          </main>
        </div>

        <CommandPalette
          open={paletteOpen}
          onClose={() => setPaletteOpen(false)}
          platformView={platformView}
        />
      </div>
    </PlatformViewContext.Provider>
  )
}
