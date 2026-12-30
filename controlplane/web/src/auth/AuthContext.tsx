/**
 * 认证上下文：维护当前登录用户与权限，供路由守卫和各页面读取。
 */

import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from 'react'
import { fetchMe, login as loginApi, logout as logoutApi } from '../api/auth'
import {
  clearSession,
  getAccessToken,
  saveSession,
  USERNAME_KEY,
} from '../api/client'
import type { MeResponse } from '../api/types'

/** AuthState 是认证上下文的状态。 */
export interface AuthState {
  /** user 是当前用户信息，未登录时为 null。 */
  user: MeResponse['user'] | null
  /** tenantId 是当前租户 ID。 */
  tenantId: number
  /** isPlatformAdmin 是否平台管理员。 */
  isPlatformAdmin: boolean
  /** permissions 是权限码集合。 */
  permissions: string[]
  /** loading 是否正在加载会话。 */
  loading: boolean
  /** login 执行登录并建立会话。 */
  login: (username: string, password: string, tenantSlug?: string) => Promise<void>
  /** setSessionFromTokens 用 SSO 回调带回的令牌建立会话（token 已先落 localStorage）。 */
  setSessionFromTokens: (me: MeResponse) => void
  /** logout 清除会话。 */
  logout: () => void
  /** hasPermission 判断是否拥有指定权限码。 */
  hasPermission: (code: string) => boolean
}

/** AuthContext 是认证上下文的 React Context。 */
export const AuthContext = createContext<AuthState | null>(null)

/**
 * AuthProvider 提供认证上下文。
 *
 * 参数说明：
 *   - children: [ReactNode] 子组件
 */
export function AuthProvider({ children }: { children: ReactNode }) {
  const [user, setUser] = useState<MeResponse['user'] | null>(null)
  const [tenantId, setTenantId] = useState(0)
  const [isPlatformAdmin, setIsPlatformAdmin] = useState(false)
  const [permissions, setPermissions] = useState<string[]>([])
  const [loading, setLoading] = useState(true)

  // 挂载时恢复会话：本地有令牌才去后端确认有效性。
  useEffect(() => {
    let cancelled = false
    const token = getAccessToken()
    if (!token) {
      setLoading(false)
      return
    }
    fetchMe()
      .then((me) => {
        if (cancelled) {
          return
        }
        setUser(me.user)
        setTenantId(me.tenant_id)
        setIsPlatformAdmin(me.is_platform_admin)
        setPermissions(me.permissions ?? [])
      })
      .catch(() => {
        // 令牌失效：清掉本地残留，重新回到登录态。
        if (!cancelled) {
          clearSession()
          setUser(null)
          setPermissions([])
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
  }, [])

  const login = useCallback(
    async (username: string, password: string, tenantSlug?: string) => {
      const resp = await loginApi({
        username,
        password,
        tenant_slug: tenantSlug?.trim() ? tenantSlug.trim() : undefined,
      })
      saveSession(resp.access_token, resp.refresh_token, resp.username)
      // 登录后立即拉一次完整权限信息。
      const me = await fetchMe()
      setUser(me.user)
      setTenantId(me.tenant_id)
      setIsPlatformAdmin(me.is_platform_admin)
      setPermissions(me.permissions ?? [])
    },
    [],
  )

  const logout = useCallback(() => {
    // 先吊销服务端令牌，再清本地会话。
    //
    // 说明：
    //
    //	服务端递增令牌版本号后，
    //	该用户的所有既有令牌立即失效——
    //	不只是清掉本浏览器的 localStorage。
    //
    //	WHY 要调服务端：
    //	仅清本地的话，令牌在服务端仍然有效到过期，
    //	拿到令牌副本的人（浏览器同步、磁盘残留、截图）不受影响。
    //
    //	注意：即便服务端调用失败也照常清本地，
    //	避免用户被卡在「点了登出却仍登录着」的状态。
    void logoutApi()
    clearSession()
    setUser(null)
    setTenantId(0)
    setIsPlatformAdmin(false)
    setPermissions([])
  }, [])

  // setSessionFromTokens：SSO 回调路径专用。
  // LoginPage 已先把 token/refresh 落入 localStorage 并拉好 /me，
  // 这里只负责把用户信息灌进上下文（不重复发请求）。
  const setSessionFromTokens = useCallback((me: MeResponse) => {
    setUser(me.user)
    setTenantId(me.tenant_id)
    setIsPlatformAdmin(me.is_platform_admin)
    setPermissions(me.permissions ?? [])
    // 用户名兜底：SSO 建号时 saveSession 传的是空串。
    if (me.user?.username) {
      localStorage.setItem(USERNAME_KEY, me.user.username)
    }
  }, [])

  const hasPermission = useCallback(
    (code: string) => permissions.includes(code),
    [permissions],
  )

  const value = useMemo<AuthState>(
    () => ({
      user,
      tenantId,
      isPlatformAdmin,
      permissions,
      loading,
      login,
      setSessionFromTokens,
      logout,
      hasPermission,
    }),
    [
      user,
      tenantId,
      isPlatformAdmin,
      permissions,
      loading,
      login,
      setSessionFromTokens,
      logout,
      hasPermission,
    ],
  )

  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>
}

/**
 * 读取认证上下文。
 *
 * 返回说明：
 *   - [AuthState] 认证状态
 *
 * 异常情况：
 *   - 在 AuthProvider 外部调用会抛错
 */
export function useAuth(): AuthState {
  const ctx = useContext(AuthContext)
  if (!ctx) {
    throw new Error('useAuth 必须在 AuthProvider 内部使用')
  }
  return ctx
}

/**
 * 读取本地缓存的用户名（用于顶栏展示，避免等待接口）。
 *
 * 返回说明：
 *   - [string] 用户名，未登录返回空串
 */
export function cachedUsername(): string {
  return localStorage.getItem(USERNAME_KEY) ?? ''
}
