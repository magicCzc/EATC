/**
 * 配置中心页。
 *
 * 说明：
 *   - 管的是「配置版本 → 发布下发 → 变更留痕」这条链路，
 *     与策略额度页（策略规则 CRUD）不是一回事：
 *       - 策略额度页改的是「规则本身」；
 *       - 配置中心管的是「配置的版本与发布过程」——
 *         内容写入后不可修改，只能出新版本或回滚，
 *         这样任何时刻都能还原到某个已知配置。
 *   - 三块内容共用同一份筛选条件（config_key）：
 *     ① 配置版本：有哪些版本、什么状态、内容是什么；
 *     ② 发布记录：每次下发到哪个目标、成没成功；
 *     ③ 变更日志：谁在什么时候把版本从 X 推到了 Y。
 *   - IMPORTANT: 租户主体查询时不能带任何 tenant_id 参数
 *     （后端 P0 约定：出现任何 tenant_id 含 0 都判 403）。
 */

import { useCallback, useEffect, useMemo, useState } from 'react'
import {
  createConfigRevision,
  fetchConfigChanges,
  fetchConfigDeployments,
  fetchConfigRevisions,
  publishConfigRevision,
  updateConfigDeploymentStatus,
} from '../api/configcenter'
import type {
  ConfigChangeLog,
  ConfigDeployment,
  ConfigRevision,
} from '../api/types'
import { fetchTenants } from '../api/manage'
import { formatTime } from '../components/Charts'
import { useAuth } from '../auth/AuthContext'

/** 配置版本状态的中文显示名。 */
const REVISION_STATUS_LABELS: Record<string, string> = {
  draft: '草稿',
  published: '已发布',
  rolled_back: '已回滚',
}

/** 下发记录状态的中文显示名。 */
const DEPLOY_STATUS_LABELS: Record<string, string> = {
  pending: '下发中',
  succeeded: '成功',
  failed: '失败',
}

/**
 * 渲染配置版本状态标签。
 *
 * 参数说明：
 *   - status: [string] 版本状态
 *
 * 返回说明：
 *   - [JSX.Element] 标签元素
 */
function revisionStatusTag(status: string) {
  if (status === 'published') {
    return <span className="tag ok">{REVISION_STATUS_LABELS.published}</span>
  }
  if (status === 'rolled_back') {
    return <span className="tag warn">{REVISION_STATUS_LABELS.rolled_back}</span>
  }
  return <span className="tag">{REVISION_STATUS_LABELS[status] ?? status}</span>
}

/**
 * 渲染下发记录状态标签。
 *
 * 参数说明：
 *   - status: [string] 下发状态
 *
 * 返回说明：
 *   - [JSX.Element] 标签元素
 */
function deployStatusTag(status: string) {
  if (status === 'succeeded') {
    return <span className="tag ok">{DEPLOY_STATUS_LABELS.succeeded}</span>
  }
  if (status === 'failed') {
    return <span className="tag danger">{DEPLOY_STATUS_LABELS.failed}</span>
  }
  return <span className="tag warn">{DEPLOY_STATUS_LABELS[status] ?? status}</span>
}

/**
 * 把配置内容格式化成可读文本。
 *
 * 参数说明：
 *   - content: [unknown] 配置内容（后端返回的 JSON 对象/数组）
 *
 * 返回说明：
 *   - [string] 缩进后的 JSON 文本
 */
function formatContent(content: unknown): string {
  if (content === null || content === undefined) {
    return '（空）'
  }
  try {
    return JSON.stringify(content, null, 2)
  } catch {
    return String(content)
  }
}

/**
 * ConfigCenterPage 是配置中心页组件。
 */
export default function ConfigCenterPage() {
  const { hasPermission, tenantId: sessionTenantId, isPlatformAdmin } = useAuth()
  const canWrite = hasPermission('config:write')

  // IMPORTANT: 与其他页一致——租户主体查询时完全不传 tenant_id，
  // 由后端按令牌锁定；平台管理员可显式选企业，或选「全平台」看全部。
  // 注意 0 会被 queryString 序列化成 "tenant_id=0"，
  // 后端 P0 约定租户主体带任何 tenant_id（含 0）都判 403，
  // 所以平台管理员的「全平台」必须靠「不传该参数」实现。
  const [scopeTenantId, setScopeTenantId] = useState<number>(0)
  const queryTenantId = isPlatformAdmin ? scopeTenantId || undefined : undefined

  // 平台管理员可选的企业列表（用于筛选范围与新建版本的归属）。
  const [tenantOptions, setTenantOptions] = useState<
    { id: number; name: string; slug: string }[]
  >([])

  // ---- 筛选条件 ----
  const [configKey, setConfigKey] = useState('')
  const [appliedKey, setAppliedKey] = useState('')

  // ---- 三块数据 ----
  const [revisions, setRevisions] = useState<ConfigRevision[]>([])
  const [deployments, setDeployments] = useState<ConfigDeployment[]>([])
  const [changes, setChanges] = useState<ConfigChangeLog[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [message, setMessage] = useState('')

  // ---- 新建版本表单 ----
  const [newKey, setNewKey] = useState('')
  const [newContent, setNewContent] = useState('{\n  "enabled": true\n}')
  const [newTargetTenant, setNewTargetTenant] = useState<string>('')
  const [submitting, setSubmitting] = useState(false)

  // ---- 详情抽屉：查看某个版本的完整内容 ----
  const [detail, setDetail] = useState<ConfigRevision | null>(null)

  /**
   * loadAll 拉取三块数据。
   *
   * 返回说明：
   *   - [Promise<void>] 加载完成
   */
  const loadAll = useCallback(async () => {
    setError('')
    try {
      const [rs, ds, cs] = await Promise.all([
        fetchConfigRevisions({ config_key: appliedKey }, queryTenantId),
        fetchConfigDeployments({ config_key: appliedKey }, queryTenantId),
        fetchConfigChanges({ config_key: appliedKey }, queryTenantId),
      ])
      setRevisions(rs)
      setDeployments(ds)
      setChanges(cs)
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setLoading(false)
    }
  }, [appliedKey, queryTenantId])

  useEffect(() => {
    setLoading(true)
    loadAll()
  }, [loadAll])

  // 平台管理员加载企业列表：用于「查看范围」筛选与新建版本的归属选择。
  useEffect(() => {
    if (!isPlatformAdmin) {
      return
    }
    let cancelled = false
    fetchTenants()
      .then((list) => {
        if (!cancelled) {
          setTenantOptions(
            list.map((t) => ({ id: t.id, name: t.name, slug: t.slug })),
          )
        }
      })
      .catch((err) => {
        if (!cancelled) {
          setError((err as Error).message)
        }
      })
    return () => {
      cancelled = true
    }
  }, [isPlatformAdmin])

  // 新建版本的默认归属：平台管理员取当前查看范围的企业，
  // 租户主体取会话企业。
  useEffect(() => {
    if (newTargetTenant) {
      return
    }
    const fallback = scopeTenantId || sessionTenantId
    if (fallback > 0) {
      setNewTargetTenant(String(fallback))
    }
  }, [scopeTenantId, sessionTenantId, newTargetTenant])

  // 版本按配置项分组，组内按版本号倒序——同一条配置的历史版本聚在一起。
  const grouped = useMemo(() => {
    const map = new Map<string, ConfigRevision[]>()
    revisions.forEach((r) => {
      const list = map.get(r.config_key) ?? []
      list.push(r)
      map.set(r.config_key, list)
    })
    map.forEach((list) => {
      list.sort((a, b) => b.version - a.version)
    })
    return Array.from(map.entries())
  }, [revisions])

  /**
   * applyFilter 应用配置项过滤。
   */
  function applyFilter() {
    setAppliedKey(configKey.trim())
  }

  /**
   * submitCreate 创建配置版本。
   */
  async function submitCreate() {
    const key = newKey.trim()
    if (!key) {
      setError('config_key 不能为空')
      return
    }
    // 内容必须是合法 JSON 对象或数组，后端会校验。
    let parsed: unknown
    try {
      parsed = JSON.parse(newContent)
    } catch (err) {
      setError(`配置内容不是合法 JSON：${(err as Error).message}`)
      return
    }
    if (parsed === null || typeof parsed !== 'object') {
      setError('配置内容必须是 JSON 对象或数组')
      return
    }
    // 平台管理员必须先选归属企业：配置版本不能挂在平台级，
    // 否则下发时不知道该发给谁。
    if (isPlatformAdmin && !newTargetTenant) {
      setError('平台管理员创建配置版本时必须选择归属企业')
      return
    }
    setSubmitting(true)
    setError('')
    setMessage('')
    try {
      // 租户主体不传 tenant_id（后端按令牌锁定）；
      // 平台管理员必须显式指定目标企业，否则版本没有归属。
      const tenantParam =
        isPlatformAdmin && newTargetTenant ? Number(newTargetTenant) : undefined
      await createConfigRevision({
        config_key: key,
        content: parsed,
        tenant_id: tenantParam,
      })
      setMessage(`配置版本「${key}」已创建（草稿）`)
      setNewKey('')
      await loadAll()
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setSubmitting(false)
    }
  }

  /**
   * doPublish 发布配置版本。
   *
   * 参数说明：
   *   - revision: [ConfigRevision] 要发布的版本
   */
  async function doPublish(revision: ConfigRevision) {
    setError('')
    setMessage('')
    try {
      await publishConfigRevision({
        revision_id: revision.id,
        target: 'all',
        tenant_id: revision.tenant_id,
      })
      setMessage(
        `配置版本「${revision.config_key} v${revision.version}」已发布，下发记录已创建`,
      )
      await loadAll()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * doFinishDeployment 回写下发结果。
   *
   * 参数说明：
   *   - deployment: [ConfigDeployment] 下发记录
   *   - status: [string] 目标状态：succeeded / failed
   */
  async function doFinishDeployment(
    deployment: ConfigDeployment,
    status: 'succeeded' | 'failed',
  ) {
    setError('')
    setMessage('')
    try {
      await updateConfigDeploymentStatus(deployment.id, {
        status,
        error_detail:
          status === 'failed' ? '人工标记失败（控制台操作）' : '',
      })
      setMessage(`下发记录 #${deployment.id} 已标记为「${status}」`)
      await loadAll()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  return (
    <>
      <h1 className="page-title">配置发布</h1>
      <div className="page-desc">
        改配置出新版本，发布后自动下发到网关。
      </div>

      {error && <div className="alert error">{error}</div>}
      {message && <div className="alert success">{message}</div>}

      {/* ===== 筛选条 ===== */}
      <div className="toolbar">
        {isPlatformAdmin && (
          <div className="field" style={{ margin: 0 }}>
            <label htmlFor="cc-scope">查看范围</label>
            <select
              id="cc-scope"
              value={scopeTenantId}
              onChange={(e) => setScopeTenantId(Number(e.target.value))}
            >
              <option value={0}>全平台</option>
              {tenantOptions.map((t) => (
                <option key={t.id} value={t.id}>
                  {t.name}（{t.slug}）
                </option>
              ))}
            </select>
          </div>
        )}
        <input
          type="text"
          placeholder="按配置项过滤，如 quota.tenants"
          value={configKey}
          onChange={(e) => setConfigKey(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === 'Enter') {
              applyFilter()
            }
          }}
          style={{ maxWidth: 320 }}
        />
        <button className="btn" type="button" onClick={applyFilter}>
          过滤
        </button>
        <button
          className="btn"
          type="button"
          onClick={() => {
            setConfigKey('')
            setAppliedKey('')
          }}
        >
          清除
        </button>
        <div className="spacer" />
        <button className="btn" type="button" onClick={() => loadAll()}>
          刷新
        </button>
      </div>

      {loading ? (
        <div className="empty">加载中…</div>
      ) : (
        <>
          {/* ===== 新建版本 ===== */}
          {canWrite && (
            <div className="card" style={{ marginBottom: 18 }}>
              <div className="card-title">新建配置版本</div>
              <div className="stat-hint" style={{ marginBottom: 12 }}>
                新建出来的是草稿，需要点「发布」才会生成下发记录。
                同一 config_key 下版本号自增。
              </div>
              <div className="inline-form" style={{ marginBottom: 10 }}>
                <div className="field">
                  <label htmlFor="cc-key">配置项路径</label>
                  <input
                    id="cc-key"
                    type="text"
                    placeholder="如 quota.tenants"
                    value={newKey}
                    onChange={(e) => setNewKey(e.target.value)}
                  />
                </div>
                {isPlatformAdmin && (
                  <div className="field">
                    <label htmlFor="cc-tenant">归属企业</label>
                    <select
                      id="cc-tenant"
                      value={newTargetTenant}
                      onChange={(e) => setNewTargetTenant(e.target.value)}
                    >
                      <option value="">请选择企业</option>
                      {tenantOptions.map((t) => (
                        <option key={t.id} value={t.id}>
                          {t.name}（{t.slug}）
                        </option>
                      ))}
                    </select>
                  </div>
                )}
              </div>
              <div className="field">
                <label htmlFor="cc-content">配置内容（JSON）</label>
                <textarea
                  id="cc-content"
                  rows={6}
                  className="mono"
                  value={newContent}
                  onChange={(e) => setNewContent(e.target.value)}
                  style={{ width: '100%' }}
                />
              </div>
              <button
                className="btn primary"
                type="button"
                disabled={submitting}
                onClick={submitCreate}
              >
                {submitting ? '创建中…' : '创建版本'}
              </button>
            </div>
          )}

          {/* ===== 配置版本 ===== */}
          <div className="card" style={{ marginBottom: 18 }}>
            <div className="card-title">
              配置版本（{revisions.length}）
              <span className="card-title-sub">按配置项分组，组内版本号倒序</span>
            </div>
            {grouped.length === 0 ? (
              <div className="empty">
                还没有任何配置版本。用上方「新建配置版本」写一条配置试试，
                之后每次改动都会在这里留一个可回溯的版本。
              </div>
            ) : (
              grouped.map(([key, list]) => (
                <div key={key} style={{ marginBottom: 16 }}>
                  <div className="mono" style={{ marginBottom: 6 }}>
                    {key}
                  </div>
                  <div className="table-wrap">
                    <table>
                      <thead>
                        <tr>
                          <th>版本</th>
                          <th>状态</th>
                          <th>内容哈希</th>
                          <th>创建时间</th>
                          <th>发布时间</th>
                          <th>操作</th>
                        </tr>
                      </thead>
                      <tbody>
                        {list.map((r) => (
                          <tr key={r.id}>
                            <td>v{r.version}</td>
                            <td>{revisionStatusTag(r.status)}</td>
                            <td className="mono">
                              {r.content_hash
                                ? r.content_hash.slice(0, 12)
                                : '-'}
                            </td>
                            <td>{formatTime(r.created_at)}</td>
                            <td>{formatTime(r.published_at)}</td>
                            <td>
                              <button
                                className="btn sm"
                                type="button"
                                onClick={() => setDetail(r)}
                              >
                                查看内容
                              </button>
                              {canWrite && r.status !== 'published' && (
                                <button
                                  className="btn sm primary"
                                  type="button"
                                  style={{ marginLeft: 6 }}
                                  onClick={() => doPublish(r)}
                                >
                                  发布
                                </button>
                              )}
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                </div>
              ))
            )}
          </div>

          {/* ===== 发布记录 ===== */}
          <div className="card" style={{ marginBottom: 18 }}>
            <div className="card-title">
              发布记录（{deployments.length}）
              <span className="card-title-sub">
                发布即创建下发记录，状态由下发方回写
              </span>
            </div>
            {deployments.length === 0 ? (
              <div className="empty">
                还没有发布记录。在「配置版本」里点某个版本的「发布」，
                网关就会收到这次下发。
              </div>
            ) : (
              <div className="table-wrap">
                <table>
                  <thead>
                    <tr>
                      <th>配置项</th>
                      <th>版本</th>
                      <th>目标</th>
                      <th>状态</th>
                      <th>创建时间</th>
                      <th>结束时间</th>
                      <th>失败原因</th>
                      {canWrite && <th>操作</th>}
                    </tr>
                  </thead>
                  <tbody>
                    {deployments.map((d) => (
                      <tr key={d.id}>
                        <td className="mono">{d.config_key || '-'}</td>
                        <td>
                          {d.revision_version > 0
                            ? `v${d.revision_version}`
                            : `#${d.revision_id}`}
                        </td>
                        <td>{d.target}</td>
                        <td>{deployStatusTag(d.status)}</td>
                        <td>{formatTime(d.created_at)}</td>
                        <td>{formatTime(d.finished_at)}</td>
                        <td>{d.error_detail || '-'}</td>
                        {canWrite && (
                          <td>
                            {d.status === 'pending' && (
                              <>
                                <button
                                  className="btn sm"
                                  type="button"
                                  onClick={() =>
                                    doFinishDeployment(d, 'succeeded')
                                  }
                                >
                                  标记成功
                                </button>
                                <button
                                  className="btn sm danger"
                                  type="button"
                                  style={{ marginLeft: 6 }}
                                  onClick={() =>
                                    doFinishDeployment(d, 'failed')
                                  }
                                >
                                  标记失败
                                </button>
                              </>
                            )}
                          </td>
                        )}
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>

          {/* ===== 变更日志 ===== */}
          <div className="card">
            <div className="card-title">变更日志（{changes.length}）</div>
            {changes.length === 0 ? (
              <div className="empty">
                还没有变更记录。等有人改过配置版本后，这里会列出每次改了什么、谁改的。
              </div>
            ) : (
              <div className="table-wrap">
                <table>
                  <thead>
                    <tr>
                      <th>配置项</th>
                      <th>版本变化</th>
                      <th>操作者</th>
                      <th>请求 ID</th>
                      <th>变更时间</th>
                    </tr>
                  </thead>
                  <tbody>
                    {changes.map((c) => (
                      <tr key={c.id}>
                        <td className="mono">{c.config_key}</td>
                        <td>
                          v{c.from_version} → v{c.to_version}
                        </td>
                        <td>{c.operator ?? '-'}</td>
                        <td className="mono">
                          {c.request_id
                            ? c.request_id.slice(0, 12)
                            : '-'}
                        </td>
                        <td>{formatTime(c.created_at)}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        </>
      )}

      {/* ===== 版本内容详情 ===== */}
      {detail && (
        <div className="modal-overlay" onClick={() => setDetail(null)}>
          <div className="modal" onClick={(e) => e.stopPropagation()}>
            <div className="modal-title">
              {detail.config_key} · v{detail.version}
            </div>
            <div className="modal-message">
              <pre
                className="mono"
                style={{
                  maxHeight: 420,
                  overflow: 'auto',
                  textAlign: 'left',
                  whiteSpace: 'pre-wrap',
                }}
              >
                {formatContent(detail.content)}
              </pre>
            </div>
            <div className="modal-actions">
              <button
                className="btn"
                type="button"
                onClick={() => setDetail(null)}
              >
                关闭
              </button>
            </div>
          </div>
        </div>
      )}
    </>
  )
}
