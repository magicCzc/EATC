/**
 * 登录页。
 *
 * 说明：
 *   - 登录成功后跳回首页，失败时展示后端返回的错误文案。
 *   - 企业短名为可选项，平台管理员留空即可登录全平台视图。
 *   - SSO（P2-4）：后端启用时显示「SSO 登录」按钮，整页跳转 IdP；
 *     回调成功后控制面 302 回 /login#token=...&refresh=...，
 *     本页负责解析 fragment、建立会话并跳转（token 不留在地址栏）。
 */

import { useEffect, useState, type FormEvent } from 'react'
import { useNavigate } from 'react-router-dom'
import { useAuth } from '../auth/AuthContext'
import { fetchMe, fetchSSOStatus, startSSOLogin } from '../api/auth'
import { saveSession } from '../api/client'

/** SSO 返回地址在 localStorage 中的键名（与 api/auth.ts 保持一致）。 */
const SSO_RETURN_URL_KEY = 'eatc.sso_return_url'

/**
 * 从地址栏 fragment 中解析 SSO 回调参数。
 *
 * 返回说明：
 *   - [object] 包含 token/refresh/ssoError 三种形态：
 *     - token+refresh：登录成功（控制面回调 302 带回）
 *     - ssoError：登录失败（回调 302 带 ?sso_error=）
 *     - 全空：普通访问登录页
 */
function parseLocationPayload(): {
  token: string
  refresh: string
  ssoError: string
} {
  let token = ''
  let refresh = ''
  let ssoError = ''

  // 形态一：fragment（#token=...&refresh=...）——SSO 成功路径。
  // IMPORTANT: 解析后立即用 history.replaceState 清掉，
  // token 绝不留在地址栏/历史记录里。
  if (window.location.hash.startsWith('#token=')) {
    const params = new URLSearchParams(window.location.hash.slice(1))
    token = params.get('token') ?? ''
    refresh = params.get('refresh') ?? ''
    window.history.replaceState(null, '', window.location.pathname)
  }

  // 形态二：查询参数（?sso_error=...）——SSO 失败路径。
  const search = new URLSearchParams(window.location.search)
  const errParam = search.get('sso_error')
  if (errParam) {
    ssoError = errParam
    // 清掉查询参数，避免刷新页面时重复报错。
    window.history.replaceState(null, '', window.location.pathname)
  }
  return { token, refresh, ssoError }
}

/**
 * LoginPage 是登录页组件。
 */
export default function LoginPage() {
  const { login, setSessionFromTokens } = useAuth()
  const navigate = useNavigate()

  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [tenantSlug, setTenantSlug] = useState('')
  const [error, setError] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [ssoEnabled, setSsoEnabled] = useState(false)
  const [ssoProcessing, setSsoProcessing] = useState(false)

  // 挂载时：① 探测 SSO 是否启用；② 处理 SSO 回调携带的 token/错误。
  useEffect(() => {
    const { token, refresh, ssoError } = parseLocationPayload()

    if (ssoError) {
      setError(`SSO 登录失败：${ssoError}`)
    }

    if (token && refresh) {
      // SSO 成功回调：先落会话占位（token 已在手），
      // 再拉 /me 确认身份；拉取失败则清会话报错。
      setSsoProcessing(true)
      saveSession(token, refresh, '')
      fetchMe()
        .then((me) => {
          setSessionFromTokens(me)
          const returnUrl = localStorage.getItem(SSO_RETURN_URL_KEY) ?? '/'
          localStorage.removeItem(SSO_RETURN_URL_KEY)
          navigate(returnUrl, { replace: true })
        })
        .catch(() => {
          setError('SSO 登录成功但获取用户信息失败，请重试')
        })
        .finally(() => setSsoProcessing(false))
      return
    }

    // 普通访问：探测 SSO 可用性（失败静默降级为隐藏按钮）。
    fetchSSOStatus().then((s) => setSsoEnabled(s.enabled))
  }, [navigate, setSessionFromTokens])

  /**
   * 提交登录表单。
   *
   * 参数说明：
   *   - e: [FormEvent] 表单事件
   */
  async function handleSubmit(e: FormEvent) {
    e.preventDefault()
    setError('')
    setSubmitting(true)
    try {
      await login(username.trim(), password, tenantSlug)
      navigate('/', { replace: true })
    } catch (err) {
      setError((err as Error).message || '登录失败')
    } finally {
      setSubmitting(false)
    }
  }

  // SSO 回调处理中：展示过渡态，避免用户误以为无响应。
  if (ssoProcessing) {
    return (
      <div className="login-wrap">
        <div className="login-card">
          <h1 className="login-title">EATC 控制台</h1>
          <p className="login-sub">SSO 登录成功，正在建立会话…</p>
        </div>
      </div>
    )
  }

  return (
    <div className="login-wrap">
      <form className="login-card" onSubmit={handleSubmit}>
        <h1 className="login-title">EATC 控制台</h1>
        <p className="login-sub">企业级 AI 流量中心 · 登录</p>

        {error && <div className="alert error">{error}</div>}

        <div className="field">
          <label htmlFor="username">用户名</label>
          <input
            id="username"
            value={username}
            onChange={(e) => setUsername(e.target.value)}
            autoComplete="username"
            placeholder="admin"
            required
          />
        </div>

        <div className="field">
          <label htmlFor="password">密码</label>
          <input
            id="password"
            type="password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
            autoComplete="current-password"
            placeholder="请输入密码"
            required
          />
        </div>

        <div className="field">
          <label htmlFor="tenant">企业短名（可选）</label>
          <input
            id="tenant"
            value={tenantSlug}
            onChange={(e) => setTenantSlug(e.target.value)}
            placeholder="留空则使用默认归属"
          />
        </div>

        <button
          className="btn primary"
          type="submit"
          disabled={submitting}
          style={{ width: '100%', justifyContent: 'center' }}
        >
          {submitting ? '登录中…' : '登录'}
        </button>

        {ssoEnabled && (
          <>
            {/* 分隔线：密码登录与 SSO 两种方式的视觉分界 */}
            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                gap: 8,
                margin: '14px 0 0',
                color: 'var(--text-tertiary, #888)',
                fontSize: 12,
              }}
            >
              <span style={{ flex: 1, height: 1, background: 'var(--border, #ddd)' }} />
              或
              <span style={{ flex: 1, height: 1, background: 'var(--border, #ddd)' }} />
            </div>
            <button
              className="btn"
              type="button"
              onClick={() => startSSOLogin('/')}
              disabled={submitting}
              style={{ width: '100%', justifyContent: 'center', marginTop: 10 }}
            >
              通过企业账号登录（SSO）
            </button>
          </>
        )}
      </form>
    </div>
  )
}
