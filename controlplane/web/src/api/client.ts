/**
 * 控制台后端 API 客户端。
 *
 * 说明：
 *   - 所有请求统一走 apiFetch，自动带 Authorization 头与 X-Request-Id。
 *   - 访问令牌过期（401）时自动用刷新令牌换新令牌并重放原请求，
 *     刷新失败才清除会话并跳回登录页。
 *   - 响应结构与控制面 Response 保持一致：{ code, message, data, request_id }。
 */

/** 业务错误码。 */
const CODE_UNAUTHORIZED = 40100

/** 令牌在 localStorage 中的键名。 */
export const ACCESS_TOKEN_KEY = 'eatc.access_token'
/** 刷新令牌在 localStorage 中的键名。 */
export const REFRESH_TOKEN_KEY = 'eatc.refresh_token'
/** 当前用户名在 localStorage 中的键名。 */
export const USERNAME_KEY = 'eatc.username'

/** ApiError 表示后端返回的业务错误。 */
export class ApiError extends Error {
  /** code 是业务错误码。 */
  readonly code: number
  /** requestId 是后端返回的请求 ID，便于排查。 */
  readonly requestId: string

  /**
   * 构造函数。
   *
   * 参数说明：
   *   - message: [string] 错误描述
   *   - code: [number] 业务错误码
   *   - requestId: [string] 请求 ID
   */
  constructor(message: string, code: number, requestId: string) {
    super(message)
    this.name = 'ApiError'
    this.code = code
    this.requestId = requestId
  }
}

/**
 * 读取本地访问令牌。
 *
 * 返回说明：
 *   - [string] 令牌文本，不存在返回空串
 */
export function getAccessToken(): string {
  return localStorage.getItem(ACCESS_TOKEN_KEY) ?? ''
}

/**
 * 写入本地会话。
 *
 * 参数说明：
 *   - accessToken: [string] 访问令牌
 *   - refreshToken: [string] 刷新令牌
 *   - username: [string] 用户名
 */
export function saveSession(
  accessToken: string,
  refreshToken: string,
  username: string,
): void {
  localStorage.setItem(ACCESS_TOKEN_KEY, accessToken)
  localStorage.setItem(REFRESH_TOKEN_KEY, refreshToken)
  localStorage.setItem(USERNAME_KEY, username)
}

/**
 * 清除本地会话。
 */
export function clearSession(): void {
  localStorage.removeItem(ACCESS_TOKEN_KEY)
  localStorage.removeItem(REFRESH_TOKEN_KEY)
  localStorage.removeItem(USERNAME_KEY)
}

/**
 * 正在进行的刷新请求。
 *
 * 说明：
 *   - 访问令牌过期时，页面上往往有多个请求同时返回 401。
 *   - 用共享 Promise 让它们复用同一次刷新，
 *   - 否则会并发发起多次刷新，后签发的令牌可能覆盖先签发的。
 */
let refreshPromise: Promise<boolean> | null = null

/**
 * 用刷新令牌换取新的访问令牌。
 *
 * 返回说明：
 *   - [Promise<boolean>] 刷新成功返回 true，失败返回 false
 *
 * 异常情况：
 *   - 无刷新令牌：返回 false
 *   - 网络异常：返回 false（不抛出，由调用方决定如何降级）
 */
async function performRefresh(): Promise<boolean> {
  const refresh = localStorage.getItem(REFRESH_TOKEN_KEY)
  if (!refresh) {
    return false
  }
  const username = localStorage.getItem(USERNAME_KEY) ?? ''
  try {
    const resp = await fetch('/api/v1/auth/refresh', {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'X-Request-Id': newRequestId(),
      },
      body: JSON.stringify({ refresh_token: refresh }),
    })
    const payload = (await resp.json()) as {
      code?: number
      data?: {
        access_token?: string
        refresh_token?: string
      }
    }
    if (payload.code !== 0 || !payload.data?.access_token) {
      return false
    }
    // 保存新令牌对。
    // NOTE: 后端会同时下发新的刷新令牌，必须整体替换，
    // 否则下一次刷新会拿着已轮换掉的旧令牌，必然失败。
    saveSession(
      payload.data.access_token,
      payload.data.refresh_token ?? refresh,
      username,
    )
    return true
  } catch {
    return false
  }
}

/**
 * 刷新访问令牌（并发去重）。
 *
 * 返回说明：
 *   - [Promise<boolean>] 刷新成功返回 true
 */
export function refreshAccessToken(): Promise<boolean> {
  if (!refreshPromise) {
    refreshPromise = performRefresh().finally(() => {
      // 无论成败都清掉共享状态，下次 401 可以重新发起刷新。
      refreshPromise = null
    })
  }
  return refreshPromise
}

/**
 * 生成请求 ID。
 *
 * 返回说明：
 *   - [string] 随机请求 ID
 *
 * 说明：
 *   - 用 crypto.randomUUID 兼顾唯一性与浏览器兼容，
 *     不可用时退化为时间戳 + 随机数。
 */
function newRequestId(): string {
  if (typeof crypto !== 'undefined' && 'randomUUID' in crypto) {
    return crypto.randomUUID()
  }
  return `web-${Date.now()}-${Math.random().toString(16).slice(2)}`
}

/**
 * 发送带认证的 API 请求。
 *
 * 参数说明：
 *   - path: [string] 接口路径，如 /api/v1/overview
 *   - init: [RequestInit] fetch 选项
 *   - isRetry: [boolean] 内部标记：是否已在刷新后重试过
 *
 * 返回说明：
 *   - [Promise<any>] 响应体中的 data 字段
 *
 * 异常情况：
 *   - ApiError: 后端返回非零业务码时抛出
 *   - Error: 网络异常或响应不是合法 JSON 时抛出
 *
 * 说明：
 *
 *	访问令牌过期时先用刷新令牌换新令牌并重放原请求，
 *	只有刷新也失败才清除会话跳登录页——
 *	否则用户每过一段时间就被踢下线一次。
 */
export async function apiFetch<T = unknown>(
  path: string,
  init: RequestInit = {},
  isRetry = false,
): Promise<T> {
  const headers = new Headers(init.headers)
  headers.set('X-Request-Id', newRequestId())

  const token = getAccessToken()
  if (token) {
    headers.set('Authorization', `Bearer ${token}`)
  }
  if (init.body && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json')
  }

  let resp: Response
  try {
    resp = await fetch(path, { ...init, headers })
  } catch (err) {
    throw new Error(`网络请求失败：${(err as Error).message}`)
  }

  let payload: {
    code?: number
    message?: string
    data?: T
    request_id?: string
  }
  try {
    payload = await resp.json()
  } catch {
    throw new Error(`响应解析失败（HTTP ${resp.status}）`)
  }

  if (payload.code !== undefined && payload.code !== 0) {
    // 令牌失效：先尝试刷新并重放，失败才清理会话。
    if (payload.code === CODE_UNAUTHORIZED && !isRetry) {
      const refreshed = await refreshAccessToken()
      if (refreshed) {
        return apiFetch<T>(path, init, true)
      }
      clearSession()
      if (!window.location.pathname.startsWith('/login')) {
        window.location.href = '/login'
      }
    }
    throw new ApiError(
      payload.message ?? '请求失败',
      payload.code,
      payload.request_id ?? '',
    )
  }

  if (!resp.ok) {
    throw new Error(`请求失败（HTTP ${resp.status}）`)
  }
  return payload.data as T
}

/**
 * 构造 GET 查询串。
 *
 * 参数说明：
 *   - params: [Record<string, string | number | undefined>] 查询参数
 *
 * 返回说明：
 *   - [string] 带 '?' 前缀的查询串，无参数返回空串
 */
export function queryString(
  params: Record<string, string | number | undefined>,
): string {
  const search = new URLSearchParams()
  Object.entries(params).forEach(([key, value]) => {
    if (value !== undefined && value !== '') {
      search.set(key, String(value))
    }
  })
  const text = search.toString()
  return text ? `?${text}` : ''
}
