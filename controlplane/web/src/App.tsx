/**
 * 应用路由配置（P1 双视图结构）。
 *
 * 说明：
 *   - 未登录访问受保护路由会跳转到 /login。
 *   - 已登录访问 /login 会跳回首页。
 *   - 路由从旧版 16 条收敛为 6 条：总览 / 用量成本 / 组织接入 /
 *     策略额度 / 审计 / 模型供给 / 对账。
 *   - PlatformViewContext 供页面读取「平台管理员当前处于哪个视图 /
 *     代入哪家企业」，页面据此把 tenant_id 传给后端。
 */

import { createContext, useContext } from 'react'
import { Navigate, Route, Routes } from 'react-router-dom'
import AlertCenterPage from './pages/AlertCenterPage'
import AgentGovernancePage from './pages/AgentGovernancePage'
import AnalyticsPage from './pages/AnalyticsPage'
import AuditPage from './pages/AuditPage'
import ConfigCenterPage from './pages/ConfigCenterPage'
import DashboardPage from './pages/DashboardPage'
import LoginPage from './pages/LoginPage'
import PolicyBudgetPage from './pages/PolicyBudgetPage'
import ReconciliationPage from './pages/ReconciliationPage'
import SupplyPage from './pages/SupplyPage'
import TenantsPage from './pages/TenantsPage'
import UsageCostPage from './pages/UsageCostPage'
import WorkspacePage from './pages/WorkspacePage'
import { useAuth } from './auth/AuthContext'
import MainLayout from './layouts/MainLayout'

/**
 * PlatformViewState 是平台管理员的视图状态。
 */
export interface PlatformViewState {
  /** platformView 是否处于平台运营视图（false = 企业工作台视图）。 */
  platformView: boolean
  /** setPlatformView 切换视图。 */
  setPlatformView: (v: boolean) => void
  /** activeTenantId 是企业视图中代入的企业 ID，0 表示用登录会话租户。 */
  activeTenantId: number
  /** setActiveTenantId 切换代入的企业。 */
  setActiveTenantId: (id: number) => void
}

/**
 * PlatformViewContext 让深层页面拿到视图状态，
 * 避免每层组件手动透传 props。
 */
export const PlatformViewContext = createContext<PlatformViewState | null>(null)

/**
 * usePlatformView 读取视图上下文。
 *
 * 返回说明：
 *   - [PlatformViewState] 视图状态
 *
 * 异常情况：
 *   - 在 Provider 外部调用会抛错
 */
export function usePlatformView(): PlatformViewState {
  const ctx = useContext(PlatformViewContext)
  if (!ctx) {
    throw new Error('usePlatformView 必须在 PlatformViewContext.Provider 内使用')
  }
  return ctx
}

/**
 * RequireAuth 是路由守卫。
 *
 * 参数说明：
 *   - children: [ReactNode] 受保护的子路由
 *
 * 说明：
 *   - 未登录访问受保护路由会跳转到 /login。
 *   - sessionError 表示「有令牌但后端暂时不可达」——
 *     这时不能跳登录（用户会以为被踢了），
 *     应展示重试入口，等后端恢复后继续。
 */
function RequireAuth({ children }: { children: React.ReactNode }) {
  const { user, loading, sessionError, reloadSession } = useAuth()
  if (loading) {
    return <div className="empty">加载中…</div>
  }
  if (sessionError && !user) {
    return (
      <div className="empty-panel">
        <div className="empty-panel-title">暂时连不上控制面</div>
        <div className="empty-panel-desc">
          {sessionError}
          <br />
          你的登录状态仍然保留，服务恢复后点重试即可继续使用。
        </div>
        <button type="button" className="btn primary" onClick={reloadSession}>
          重试 →
        </button>
      </div>
    )
  }
  if (!user) {
    return <Navigate to="/login" replace />
  }
  return <>{children}</>
}

/**
 * RequirePermission 是页面级权限守卫。
 *
 * 参数说明：
 *   - perm: [string] 所需权限码
 *   - children: [ReactNode] 受保护的子路由
 *
 * 说明：
 *   - 侧栏隐藏只是第一道门；直接敲 URL 访问时在这里弹回首页，
 *     与后端 resolveQueryTenant 的租户锁定构成双层防线（P0）。
 *   - IMPORTANT: 对账页属于平台财务页——租户主体访问时同样弹回。
 */
function RequirePermission({
  perm,
  platformOnly = false,
  children,
}: {
  perm: string
  platformOnly?: boolean
  children: React.ReactNode
}) {
  const { hasPermission, isPlatformAdmin, loading } = useAuth()
  if (loading) {
    return <div className="empty">加载中…</div>
  }
  const allowed =
    (!platformOnly || isPlatformAdmin) && hasPermission(perm)
  if (!allowed) {
    return <Navigate to="/" replace />
  }
  return <>{children}</>
}

/**
 * App 是根组件。
 */
export default function App() {
  const { user, loading } = useAuth()

  return (
    <Routes>
      <Route
        path="/login"
        element={
          loading ? (
            <div className="empty">加载中…</div>
          ) : user ? (
            <Navigate to="/" replace />
          ) : (
            <LoginPage />
          )
        }
      />

      <Route
        element={
          <RequireAuth>
            <MainLayout />
          </RequireAuth>
        }
      >
        <Route path="/" element={<DashboardPage />} />
        <Route
          path="/analytics"
          element={
            <RequirePermission perm="usage:read">
              <AnalyticsPage />
            </RequirePermission>
          }
        />
        <Route
          path="/usage-cost"
          element={
            <RequirePermission perm="usage:read">
              <UsageCostPage />
            </RequirePermission>
          }
        />
        <Route
          path="/workspace"
          element={
            <RequirePermission perm="org:department:read">
              <WorkspacePage />
            </RequirePermission>
          }
        />
        <Route
          path="/policy-budget"
          element={
            <RequirePermission perm="policy:read">
              <PolicyBudgetPage />
            </RequirePermission>
          }
        />
        <Route
          path="/supply"
          element={
            <RequirePermission perm="model:read" platformOnly>
              <SupplyPage />
            </RequirePermission>
          }
        />
        <Route
          path="/config-center"
          element={
            <RequirePermission perm="config:read">
              <ConfigCenterPage />
            </RequirePermission>
          }
        />
        <Route
          path="/agent-governance"
          element={
            <RequirePermission perm="agent:read">
              <AgentGovernancePage />
            </RequirePermission>
          }
        />
        <Route
          path="/reconciliation"
          element={
            <RequirePermission perm="cost:reconcile:read" platformOnly>
              <ReconciliationPage />
            </RequirePermission>
          }
        />
        <Route
          path="/alerts"
          element={
            <RequirePermission perm="alert:read">
              <AlertCenterPage />
            </RequirePermission>
          }
        />
        <Route
          path="/audit"
          element={
            <RequirePermission perm="audit:read">
              <AuditPage />
            </RequirePermission>
          }
        />
        {/* 企业列表：平台管理员专属。
            WHY 需要它：平台侧有几百家企业，此前 UI 上没有任何入口能列出来，
            概览页只有「接入的企业 434 家」一个数字，点不进去。
            权限沿用 org:tenant:read，与创建企业接口同一权限位。 */}
        <Route
          path="/tenants"
          element={
            <RequirePermission perm="org:tenant:read" platformOnly>
              <TenantsPage />
            </RequirePermission>
          }
        />
      </Route>

      <Route path="*" element={<Navigate to="/" replace />} />
    </Routes>
  )
}
