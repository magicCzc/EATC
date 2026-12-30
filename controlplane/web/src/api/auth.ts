/**
 * 认证相关的 API 调用。
 */

import { apiFetch } from './client'
import type { LoginRequest, LoginResponse, MeResponse, Role } from './types'

/**
 * 登录。
 *
 * 参数说明：
 *   - payload: [LoginRequest] 登录请求
 *
 * 返回说明：
 *   - [Promise<LoginResponse>] 登录结果
 */
export function login(payload: LoginRequest): Promise<LoginResponse> {
  return apiFetch<LoginResponse>('/api/v1/auth/login', {
    method: 'POST',
    body: JSON.stringify(payload),
  })
}

/**
 * 刷新访问令牌。
 *
 * 参数说明：
 *   - refreshToken: [string] 刷新令牌
 *
 * 返回说明：
 *   - [Promise<LoginResponse>] 新的令牌对
 */
export function refreshToken(refresh: string): Promise<LoginResponse> {
  return apiFetch<LoginResponse>('/api/v1/auth/refresh', {
    method: 'POST',
    body: JSON.stringify({ refresh_token: refresh }),
  })
}

/**
 * 登出：吊销服务端令牌。
 *
 * 参数说明：
 *   - 无
 *
 * 返回说明：
 *   - [Promise<void>] 登出完成
 *
 * 说明：
 *
 *	服务端会递增用户的令牌版本号，
 *	使该用户的所有既有令牌（访问令牌与刷新令牌）立即失效。
 *
 *	异常情况：
 *	  - 网络异常或令牌已失效：静默忽略。
 *	    登出的目标是「让用户进不来」，
 *	    即便服务端调用失败，本地会话也必须清除——
 *	    否则用户会被卡在一个点了登出却仍登录着的状态。
 */
export async function logout(): Promise<void> {
  try {
    await apiFetch<{ revoked: boolean }>('/api/v1/auth/logout', {
      method: 'POST',
    })
  } catch {
    // 忽略错误：本地会话照常清除。
  }
}

/**
 * 获取当前登录用户信息。
 *
 * 返回说明：
 *   - [Promise<MeResponse>] 用户信息与权限
 */
export function fetchMe(): Promise<MeResponse> {
  return apiFetch<MeResponse>('/api/v1/auth/me')
}

/**
 * 列出角色。
 *
 * 返回说明：
 *   - [Promise<Role[]>] 角色列表
 */
export function fetchRoles(): Promise<Role[]> {
  return apiFetch<Role[]>('/api/v1/roles')
}

/** SSOStatusResponse 是 SSO 启用状态响应。 */
export interface SSOStatusResponse {
  /** enabled 表示 SSO 是否已启用。 */
  enabled: boolean
}

/**
 * 查询 SSO 是否已启用（前端据此决定是否显示「SSO 登录」按钮）。
 *
 * 返回说明：
 *   - [Promise<SSOStatusResponse>] 状态；接口异常时按未启用处理
 */
export async function fetchSSOStatus(): Promise<SSOStatusResponse> {
  try {
    return await apiFetch<SSOStatusResponse>('/api/v1/auth/sso/status')
  } catch {
    // SSO 探测失败不应阻塞密码登录，按未启用降级。
    return { enabled: false }
  }
}

/**
 * 发起 SSO 登录：跳转浏览器到 IdP。
 *
 * 说明：
 *
 *	直接用 window.location.href 整页跳转（不能用 fetch——
 *	后端返回的是 302 重定向，需要浏览器原生跟随）。
 *
 * 参数说明：
 *   - returnUrl: [string] 登录成功后要回到的页面路径（可选）
 */
export function startSSOLogin(returnUrl?: string): void {
  // returnUrl 通过 localStorage 传递（回调回来后读取并清理），
  // 避免 fragment 与查询参数在多级重定向中丢失。
  if (returnUrl) {
    localStorage.setItem('eatc.sso_return_url', returnUrl)
  }
  window.location.href = '/api/v1/auth/sso/login'
}
