/**
 * 智能体治理页。
 *
 * 说明：
 *   - 管的是「智能体注册表 → 行为审计流水 → 行为统计」这条治理链路；
 *   - 核心心智模型（类比公司人事档案）：
 *       - 注册表 = 花名册：谁在这个企业下干活、什么类型、能调什么模型；
 *       - 审计流水 = 考勤记录：每次干了什么、成没成、被谁拦过；
 *       - 统计 = 月度考核：成功率、失败率、被拒率、平均耗时；
 *   - 熔断（禁用）不是「删掉档案」，而是「停职」：
 *     档案还在、流水照记，只是网关开始拦它的调用；
 *     恢复靠 PATCH status=active。
 *   - IMPORTANT: 租户主体查询时不能带任何 tenant_id 参数
 *     （后端 P0 约定：出现任何 tenant_id 含 0 都判 403）。
 */

import { useCallback, useEffect, useMemo, useState } from 'react'
import {
  createAgent,
  disableAgent,
  fetchAgentAuditLogs,
  fetchAgentAuditStats,
  fetchAgents,
  updateAgent,
} from '../api/agents'
import type {
  Agent,
  AgentAuditLog,
  AgentAuditStats,
} from '../api/types'
import { fetchTenants } from '../api/manage'
import { formatTime } from '../components/Charts'
import { useAuth } from '../auth/AuthContext'

/** 智能体状态的中文显示名。 */
const AGENT_STATUS_LABELS: Record<string, string> = {
  active: '启用',
  disabled: '已禁用',
}

/** 智能体类型的中文显示名。 */
const AGENT_TYPE_LABELS: Record<string, string> = {
  chat: '对话',
  planner: '规划',
  tool_use: '工具调用',
}

/** 审计结果的中文显示名。 */
const AUDIT_RESULT_LABELS: Record<string, string> = {
  success: '成功',
  failed: '失败',
  denied: '被拒',
}

/**
 * 渲染智能体状态标签。
 *
 * 参数说明：
 *   - status: [string] 状态值
 *
 * 返回说明：
 *   - [JSX.Element] 标签元素
 */
function agentStatusTag(status: string) {
  if (status === 'active') {
    return <span className="tag ok">{AGENT_STATUS_LABELS.active}</span>
  }
  return <span className="tag danger">{AGENT_STATUS_LABELS.disabled}</span>
}

/**
 * 渲染审计结果标签。
 *
 * 参数说明：
 *   - result: [string] 结果值
 *
 * 返回说明：
 *   - [JSX.Element] 标签元素
 */
function auditResultTag(result: string) {
  if (result === 'success') {
    return <span className="tag ok">{AUDIT_RESULT_LABELS.success}</span>
  }
  if (result === 'denied') {
    return <span className="tag danger">{AUDIT_RESULT_LABELS.denied}</span>
  }
  return <span className="tag warn">{AUDIT_RESULT_LABELS.failed}</span>
}

/**
 * 把审计详情对象格式化成可读文本。
 *
 * 参数说明：
 *   - detail: [Record<string, unknown>] 详情对象
 *
 * 返回说明：
 *   - [string] 键值对拼成的文本
 */
function formatDetail(detail: Record<string, unknown>): string {
  if (!detail || Object.keys(detail).length === 0) {
    return '-'
  }
  return Object.entries(detail)
    .map(([k, v]) => `${k}=${v ?? '-'}`)
    .join('  ')
}

/**
 * AgentGovernancePage 是智能体治理页组件。
 */
export default function AgentGovernancePage() {
  const { hasPermission, tenantId: sessionTenantId, isPlatformAdmin } = useAuth()
  const canWrite = hasPermission('agent:write')

  // IMPORTANT: 租户主体查询时完全不传 tenant_id，由后端按令牌锁定；
  // 平台管理员可显式选企业，或选「全平台」看全部。
  // 0 不能传（后端会判 403），「全平台」靠「不传参数」实现。
  const [scopeTenantId, setScopeTenantId] = useState<number>(0)
  const queryTenantId = isPlatformAdmin ? scopeTenantId || undefined : undefined

  // 平台管理员可选的企业列表。
  const [tenantOptions, setTenantOptions] = useState<
    { id: number; name: string; slug: string }[]
  >([])

  // ---- 筛选条件 ----
  const [statusFilter, setStatusFilter] = useState('')
  const [appliedStatus, setAppliedStatus] = useState('')

  // ---- 数据 ----
  const [agents, setAgents] = useState<Agent[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [message, setMessage] = useState('')

  // ---- 选中的智能体（右侧详情面板） ----
  const [selectedId, setSelectedId] = useState<number | null>(null)
  const [auditLogs, setAuditLogs] = useState<AgentAuditLog[]>([])
  const [stats, setStats] = useState<AgentAuditStats | null>(null)
  const [detailLoading, setDetailLoading] = useState(false)

  // ---- 注册表单 ----
  const [showCreate, setShowCreate] = useState(false)
  const [newSlug, setNewSlug] = useState('')
  const [newName, setNewName] = useState('')
  const [newDesc, setNewDesc] = useState('')
  const [newType, setNewType] = useState('chat')
  const [newModel, setNewModel] = useState('')
  const [newScopes, setNewScopes] = useState('')
  const [newTenant, setNewTenant] = useState<string>('')
  const [submitting, setSubmitting] = useState(false)

  /**
   * loadAgents 拉取智能体列表。
   *
   * 返回说明：
   *   - [Promise<void>] 加载完成
   */
  const loadAgents = useCallback(async () => {
    setError('')
    try {
      const resp = await fetchAgents(
        { status: appliedStatus },
        queryTenantId,
      )
      setAgents(resp.items)
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setLoading(false)
    }
  }, [appliedStatus, queryTenantId])

  useEffect(() => {
    setLoading(true)
    loadAgents()
  }, [loadAgents])

  // 平台管理员加载企业列表：用于「查看范围」筛选与注册时的归属选择。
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

  // 注册表单的默认归属：平台管理员取当前查看范围，租户主体取会话企业。
  useEffect(() => {
    if (newTenant) {
      return
    }
    const fallback = scopeTenantId || sessionTenantId
    if (fallback > 0) {
      setNewTenant(String(fallback))
    }
  }, [scopeTenantId, sessionTenantId, newTenant])

  /**
   * loadDetail 拉取选中智能体的审计流水与统计。
   *
   * 参数说明：
   *   - agentId: [number] 智能体 ID
   *
   * 返回说明：
   *   - [Promise<void>] 加载完成
   */
  const loadDetail = useCallback(async (agentId: number) => {
    setDetailLoading(true)
    try {
      const [logs, st] = await Promise.all([
        fetchAgentAuditLogs(agentId, { limit: 50 }),
        fetchAgentAuditStats(agentId),
      ])
      setAuditLogs(logs.items)
      setStats(st)
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setDetailLoading(false)
    }
  }, [])

  // 切换选中的智能体时加载它的流水与统计。
  useEffect(() => {
    if (selectedId === null) {
      setAuditLogs([])
      setStats(null)
      return
    }
    loadDetail(selectedId)
  }, [selectedId, loadDetail])

  const selectedAgent = useMemo(
    () => agents.find((a) => a.id === selectedId) ?? null,
    [agents, selectedId],
  )

  /**
   * applyFilter 应用状态过滤。
   */
  function applyFilter() {
    setAppliedStatus(statusFilter)
  }

  /**
   * submitCreate 注册智能体。
   */
  async function submitCreate() {
    const slug = newSlug.trim()
    if (!slug) {
      setError('slug 不能为空')
      return
    }
    // 平台管理员必须先选归属企业：智能体不能挂在平台级，
    // 否则熔断名单下发时不知道该给谁。
    if (isPlatformAdmin && !newTenant) {
      setError('平台管理员注册智能体时必须选择归属企业')
      return
    }
    setSubmitting(true)
    setError('')
    setMessage('')
    try {
      // 声明权限范围用逗号分隔，空字符串表示不声明。
      const scopes = newScopes
        .split(',')
        .map((s) => s.trim())
        .filter((s) => s !== '')
      const tenantParam =
        isPlatformAdmin && newTenant ? Number(newTenant) : undefined
      const created = await createAgent({
        slug,
        name: newName.trim() || slug,
        description: newDesc.trim(),
        agent_type: newType,
        declared_scopes: scopes,
        model_slug: newModel.trim(),
        tenant_id: tenantParam,
      })
      setMessage(`智能体「${created.slug}」已注册`)
      setNewSlug('')
      setNewName('')
      setNewDesc('')
      setNewModel('')
      setNewScopes('')
      setShowCreate(false)
      await loadAgents()
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setSubmitting(false)
    }
  }

  /**
   * doDisable 禁用智能体。
   *
   * 说明：
   *   - 禁用后进入网关熔断名单，生效时延是一个轮询周期（默认 5 秒）。
   *
   * 参数说明：
   *   - agent: [Agent] 目标智能体
   */
  async function doDisable(agent: Agent) {
    setError('')
    setMessage('')
    try {
      await disableAgent(agent.id)
      setMessage(
        `智能体「${agent.slug}」已禁用，网关将在一个轮询周期内（默认 5 秒）停止放行其调用`,
      )
      await loadAgents()
      if (selectedId === agent.id) {
        await loadDetail(agent.id)
      }
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * doEnable 重新启用智能体。
   *
   * 说明：
   *   - 走 PATCH status=active。重新启用后该智能体立刻从熔断名单消失。
   *
   * 参数说明：
   *   - agent: [Agent] 目标智能体
   */
  async function doEnable(agent: Agent) {
    setError('')
    setMessage('')
    try {
      await updateAgent(agent.id, { status: 'active' })
      setMessage(`智能体「${agent.slug}」已重新启用`)
      await loadAgents()
      if (selectedId === agent.id) {
        await loadDetail(agent.id)
      }
    } catch (err) {
      setError((err as Error).message)
    }
  }

  return (
    <>
      <h1 className="page-title">智能体管理</h1>
      <div className="page-desc">
        登记智能体、看它做了什么、必要时停用。
      </div>

      {error && <div className="alert error">{error}</div>}
      {message && <div className="alert success">{message}</div>}

      {/* ===== 筛选条 ===== */}
      <div className="toolbar">
        {isPlatformAdmin && (
          <div className="field" style={{ margin: 0 }}>
            <label htmlFor="ag-scope">查看范围</label>
            <select
              id="ag-scope"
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
        <select
          value={statusFilter}
          onChange={(e) => setStatusFilter(e.target.value)}
        >
          <option value="">全部状态</option>
          <option value="active">启用</option>
          <option value="disabled">已禁用</option>
        </select>
        <button className="btn" type="button" onClick={applyFilter}>
          过滤
        </button>
        <button
          className="btn"
          type="button"
          onClick={() => {
            setStatusFilter('')
            setAppliedStatus('')
          }}
        >
          清除
        </button>
        <div className="spacer" />
        {canWrite && (
          <button
            className="btn primary"
            type="button"
            onClick={() => setShowCreate((v) => !v)}
          >
            {showCreate ? '取消注册' : '注册智能体'}
          </button>
        )}
        <button className="btn" type="button" onClick={() => loadAgents()}>
          刷新
        </button>
      </div>

      {/* ===== 注册表单 ===== */}
      {canWrite && showCreate && (
        <div className="card" style={{ marginBottom: 18 }}>
          <div className="card-title">注册智能体</div>
          <div className="stat-hint" style={{ marginBottom: 12 }}>
            slug 是调用方在 <code>X-Eatc-Agent</code> 请求头里声明的身份名，
            同一企业内不能重名。登记后才能对它做停用和审计。
          </div>
          <div className="inline-form" style={{ marginBottom: 10 }}>
            <div className="field">
              <label htmlFor="ag-slug">slug（必填）</label>
              <input
                id="ag-slug"
                type="text"
                placeholder="如 planner-bot"
                value={newSlug}
                onChange={(e) => setNewSlug(e.target.value)}
              />
            </div>
            <div className="field">
              <label htmlFor="ag-name">显示名</label>
              <input
                id="ag-name"
                type="text"
                placeholder="留空则用 slug"
                value={newName}
                onChange={(e) => setNewName(e.target.value)}
              />
            </div>
            <div className="field">
              <label htmlFor="ag-type">类型</label>
              <select
                id="ag-type"
                value={newType}
                onChange={(e) => setNewType(e.target.value)}
              >
                <option value="chat">对话</option>
                <option value="planner">规划</option>
                <option value="tool_use">工具调用</option>
              </select>
            </div>
            {isPlatformAdmin && (
              <div className="field">
                <label htmlFor="ag-tenant">归属企业</label>
                <select
                  id="ag-tenant"
                  value={newTenant}
                  onChange={(e) => setNewTenant(e.target.value)}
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
          <div className="inline-form" style={{ marginBottom: 10 }}>
            <div className="field">
              <label htmlFor="ag-model">模型标识</label>
              <input
                id="ag-model"
                type="text"
                placeholder="如 gpt-4o-mini"
                value={newModel}
                onChange={(e) => setNewModel(e.target.value)}
              />
            </div>
            <div className="field">
              <label htmlFor="ag-scopes">声明权限范围</label>
              <input
                id="ag-scopes"
                type="text"
                placeholder="逗号分隔，如 read,write"
                value={newScopes}
                onChange={(e) => setNewScopes(e.target.value)}
              />
            </div>
          </div>
          <div className="field" style={{ marginBottom: 10 }}>
            <label htmlFor="ag-desc">描述</label>
            <input
              id="ag-desc"
              type="text"
              value={newDesc}
              onChange={(e) => setNewDesc(e.target.value)}
            />
          </div>
          <button
            className="btn primary"
            type="button"
            disabled={submitting}
            onClick={submitCreate}
          >
            {submitting ? '注册中…' : '确认注册'}
          </button>
        </div>
      )}

      {loading ? (
        <div className="empty">加载中…</div>
      ) : (
        <>
          {/* ===== 智能体注册表 ===== */}
          <div className="card" style={{ marginBottom: 18 }}>
            <div className="card-title">
              智能体名单（{agents.length}）
              <span className="card-title-sub">
                点一行看它的行为流水与统计
              </span>
            </div>
            {agents.length === 0 ? (
              <div className="empty">
                还没有登记过智能体。把你的 AI 助手建个档案、给它发一个密钥，
                它每次调用就会被记在这里。
              </div>
            ) : (
              <div className="table-wrap">
                <table>
                  <thead>
                    <tr>
                      <th>slug</th>
                      <th>显示名</th>
                      <th>类型</th>
                      <th>状态</th>
                      <th>模型</th>
                      <th>声明权限</th>
                      <th>租户</th>
                      <th>更新时间</th>
                      {canWrite && <th>操作</th>}
                    </tr>
                  </thead>
                  <tbody>
                    {agents.map((a) => (
                      <tr
                        key={a.id}
                        onClick={() => setSelectedId(a.id)}
                        style={{
                          cursor: 'pointer',
                          background:
                            selectedId === a.id ? 'rgba(47,111,237,0.08)' : undefined,
                        }}
                      >
                        <td className="mono">{a.slug}</td>
                        <td>{a.name}</td>
                        <td>{AGENT_TYPE_LABELS[a.agent_type] ?? a.agent_type}</td>
                        <td>{agentStatusTag(a.status)}</td>
                        <td className="mono">{a.model_slug || '-'}</td>
                        <td>
                          {a.declared_scopes.length > 0
                            ? a.declared_scopes.join(', ')
                            : '-'}
                        </td>
                        <td>{a.tenant_id}</td>
                        <td>{formatTime(a.updated_at)}</td>
                        {canWrite && (
                          <td onClick={(e) => e.stopPropagation()}>
                            {a.status === 'active' ? (
                              <button
                                className="btn sm danger"
                                type="button"
                                onClick={() => doDisable(a)}
                              >
                                禁用
                              </button>
                            ) : (
                              <button
                                className="btn sm primary"
                                type="button"
                                onClick={() => doEnable(a)}
                              >
                                启用
                              </button>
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

          {/* ===== 行为统计 ===== */}
          {selectedAgent && (
            <div className="card" style={{ marginBottom: 18 }}>
              <div className="card-title">
                行为统计 · {selectedAgent.slug}
                <span className="card-title-sub">
                  全量流水口径，不受上方状态过滤影响
                </span>
              </div>
              {detailLoading ? (
                <div className="empty">加载中…</div>
              ) : !stats ? (
                <div className="empty">
                  还没有统计到行为数据。等这个智能体实际发起过调用后，
                  这里会显示它的成功率和平均耗时。
                </div>
              ) : (
                <div className="stat-row">
                  <div className="stat">
                    <div className="stat-label">动作总数</div>
                    <div className="stat-value">{stats.total}</div>
                  </div>
                  <div className="stat">
                    <div className="stat-label">成功</div>
                    <div className="stat-value">{stats.success}</div>
                  </div>
                  <div className="stat">
                    <div className="stat-label">失败</div>
                    <div className="stat-value">{stats.failed}</div>
                  </div>
                  <div className="stat">
                    <div className="stat-label">被拒</div>
                    <div className="stat-value">{stats.denied}</div>
                  </div>
                  <div className="stat">
                    <div className="stat-label">成功率</div>
                    <div className="stat-value">
                      {stats.success_rate.toFixed(1)}%
                    </div>
                  </div>
                  <div className="stat">
                    <div className="stat-label">平均延迟</div>
                    <div className="stat-value">
                      {stats.avg_latency_ms.toFixed(1)} ms
                    </div>
                  </div>
                </div>
              )}
            </div>
          )}

          {/* ===== 行为审计流水 ===== */}
          {selectedAgent && (
            <div className="card">
              <div className="card-title">
                行为审计流水 · {selectedAgent.slug}（{auditLogs.length}）
                <span className="card-title-sub">
                  被熔断拦下的调用也会留痕——它恰恰是熔断效果的证据
                </span>
              </div>
              {detailLoading ? (
                <div className="empty">加载中…</div>
              ) : auditLogs.length === 0 ? (
                <div className="empty">
                  这个智能体还没有行为流水。等它通过密钥发起调用后，
                  每一次调用（包括被拦下的）都会记在这里。
                </div>
              ) : (
                <div className="table-wrap">
                  <table>
                    <thead>
                      <tr>
                        <th>时间</th>
                        <th>动作</th>
                        <th>对象</th>
                        <th>结果</th>
                        <th>耗时</th>
                        <th>请求 ID</th>
                        <th>详情</th>
                      </tr>
                    </thead>
                    <tbody>
                      {auditLogs.map((log) => (
                        <tr key={log.id}>
                          <td>{formatTime(log.created_at)}</td>
                          <td className="mono">{log.action}</td>
                          <td className="mono">{log.resource || '-'}</td>
                          <td>{auditResultTag(log.result)}</td>
                          <td>{log.latency_ms} ms</td>
                          <td className="mono">
                            {log.request_id
                              ? log.request_id.slice(0, 12)
                              : '-'}
                          </td>
                          <td className="mono" style={{ fontSize: 12 }}>
                            {formatDetail(log.detail)}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </div>
          )}
        </>
      )}
    </>
  )
}
