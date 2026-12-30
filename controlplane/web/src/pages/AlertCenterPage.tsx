/**
 * 告警中心页（P2-1 全新建设；P6-1 升级为梯度告警）。
 *
 * 结构设计：
 *   - 上卡：告警规则——新建规则表单（主体 + 阈值 + 级别）+ 规则列表（启停/删除）；
 *   - 下卡：告警事件——状态过滤 + 分页列表 + 处理（解决）操作。
 *   - 主体选择复用 useSubjectOptions（与策略/预算同一心智模型）；
 *   - 梯度告警（P6-1）：同一主体可配多条不同阈值规则（80% 预警 + 100% 红线），
 *     「一键梯度」按钮双建两条；每条规则按日独立去重（同规则同日只报一次）；
 *   - 评估链路：控制面后台任务按「当日加权 Token / 预算合并限额」比对阈值，
 *     超阈值写事件，页面只负责配置与消费。
 */

import { useCallback, useEffect, useState, type FormEvent } from 'react'
import {
  deleteAlertRule,
  fetchAlertEvents,
  fetchAlertRules,
  resolveAlertEvent,
  upsertAlertRule,
} from '../api/manage'
import type { AlertEvent, AlertRule } from '../api/types'
import { useAuth } from '../auth/AuthContext'
import { PERM } from '../auth/permissions'
import { formatNumber, formatTime } from '../components/Charts'
import ConfirmDialog from '../components/ConfirmDialog'
import CollapsibleAlert from '../components/CollapsibleAlert'
import { usePlatformView } from '../App'
import { useConfirm } from '../hooks/useData'
import { useSubjectOptions } from '../hooks/useSubjectOptions'

/** SUBJECT_TYPES 是可选的监控主体类型。 */
const SUBJECT_TYPES = [
  { value: 'tenant', label: '企业' },
  { value: 'department', label: '部门' },
  { value: 'project', label: '项目' },
  { value: 'application', label: '应用' },
]

/** SEVERITIES 是可选的告警级别。 */
const SEVERITIES = [
  { value: 'info', label: '提示' },
  { value: 'warning', label: '警告' },
  { value: 'critical', label: '严重' },
]

/** PAGE_SIZE 是事件列表每页条数。 */
const PAGE_SIZE = 20

/**
 * severityTag 返回告警级别的标签样式与文本。
 *
 * 参数说明：
 *   - severity: [string] 告警级别
 *
 * 返回说明：
 *   - [{ cls, text }] 样式类与显示文本
 */
function severityTag(severity: string): { cls: string; text: string } {
  switch (severity) {
    case 'critical':
      return { cls: 'tag danger', text: '严重' }
    case 'warning':
      return { cls: 'tag warn', text: '警告' }
    case 'info':
      return { cls: 'tag ok', text: '提示' }
    default:
      return { cls: 'tag', text: severity }
  }
}

/**
 * eventStatusTag 返回事件处理状态的标签样式与文本。
 *
 * 参数说明：
 *   - status: [string] 处理状态
 *
 * 返回说明：
 *   - [{ cls, text }] 样式类与显示文本
 */
function eventStatusTag(status: string): { cls: string; text: string } {
  switch (status) {
    case 'open':
      return { cls: 'tag danger', text: '待处理' }
    case 'acknowledged':
      return { cls: 'tag warn', text: '已确认' }
    case 'resolved':
      return { cls: 'tag ok', text: '已解决' }
    default:
      return { cls: 'tag', text: status }
  }
}

/**
 * AlertCenterPage 是告警中心页组件。
 */
export default function AlertCenterPage() {
  const { hasPermission, tenantId: sessionTenantId, isPlatformAdmin } = useAuth()
  // IMPORTANT: 与 PolicyBudgetPage 同口径——tenantId 表达页面语义上的当前企业；
  // explicitTenantId 只在「平台管理员代入企业」时显式传给后端。
  // 租户主体的查询串绝不传 tenant_id（后端 P0 约定显式值一律 403）。
  let tenantId = sessionTenantId
  let explicitTenantId = 0
  try {
    const view = usePlatformView()
    if (isPlatformAdmin && !view.platformView && view.activeTenantId > 0) {
      tenantId = view.activeTenantId
      explicitTenantId = view.activeTenantId
    }
  } catch {
    // Provider 外回落会话租户。
  }
  const explicitQueryTenantId = explicitTenantId || undefined

  const canWrite = hasPermission(PERM.alertWrite)

  const [error, setError] = useState('')
  const [message, setMessage] = useState('')
  const confirmBox = useConfirm()

  // ==== 规则区状态 ====
  const [rules, setRules] = useState<AlertRule[]>([])
  const [ruleForm, setRuleForm] = useState({
    subject_type: 'tenant',
    subject_id: '',
    threshold_pct: '80',
    severity: 'warning',
    description: '',
  })

  // ==== 事件区状态 ====
  const [events, setEvents] = useState<AlertEvent[]>([])
  const [total, setTotal] = useState(0)
  const [page, setPage] = useState(0)
  const [statusFilter, setStatusFilter] = useState('open')
  const [eventsLoading, setEventsLoading] = useState(true)

  // openEvents 是「全部待处理告警」，独立于当前分页与筛选。
  //
  // WHY 要单独拉一次：
  //   告警条要回答的是「有几件事要办」，
  //   如果拿当前页的 events 算，用户翻到第 2 页就会看到「0 条待处理」，
  //   明明还有一堆——这是拿分页数据回答全局问题，典型的口径错误。
  const [openEvents, setOpenEvents] = useState<AlertEvent[]>([])

  // 监控主体候选（部门/项目/应用）。
  const subjectOptions = useSubjectOptions(tenantId)

  /**
   * reloadRules 拉取告警规则列表。
   */
  const reloadRules = useCallback(async () => {
    setRules(await fetchAlertRules(explicitQueryTenantId))
  }, [explicitQueryTenantId])

  /**
   * reloadEvents 拉取告警事件分页。
   */
  const reloadEvents = useCallback(async () => {
    setEventsLoading(true)
    try {
      const data = await fetchAlertEvents({
        tenant_id: explicitQueryTenantId,
        status: statusFilter || undefined,
        limit: PAGE_SIZE,
        offset: page * PAGE_SIZE,
      })
      setEvents(data.items)
      setTotal(data.total)
    } finally {
      setEventsLoading(false)
    }
  }, [explicitQueryTenantId, statusFilter, page])

  // 企业切换时重拉规则、重置事件分页（reloadEvents 由 filter/page 变化触发）。
  useEffect(() => {
    setError('')
    setMessage('')
    setRuleForm((f) => ({ ...f, subject_type: 'tenant', subject_id: String(tenantId) }))
    reloadRules().catch((err) => setError((err as Error).message))
    setPage(0)
  }, [tenantId, reloadRules])

  useEffect(() => {
    reloadEvents().catch((err) => setError((err as Error).message))
  }, [reloadEvents])

  // 单独拉取待处理告警：只取第一页 100 条用于计数与摘要展示。
  //
  // NOTE: limit=100 是刻意封顶——告警条只需要「数量 + 前几条明细」，
  //   把全部待处理事件拉下来只为了数个数，是白烧带宽。
  useEffect(() => {
    let cancelled = false
    fetchAlertEvents({
      tenant_id: explicitQueryTenantId,
      status: 'open',
      limit: 100,
    })
      .then((data) => {
        if (!cancelled) {
          setOpenEvents(data.items)
        }
      })
      .catch(() => {
        // 拉取失败不阻塞页面：告警条退化为不显示，事件表照常。
        if (!cancelled) {
          setOpenEvents([])
        }
      })
    return () => {
      cancelled = true
    }
  }, [explicitQueryTenantId])

  /**
   * submitRule 提交单条规则（handleCreateRule 与 handleCreateTiers 共用）。
   *
   * 参数说明：
   *   - threshold: [number] 阈值百分比
   *   - severity: [string] 告警级别
   *
   * 返回说明：
   *   - [Promise<AlertRule>] 保存后的规则
   *
   * 异常情况：
   *   - 主体未配置预算时后端 404：抛给调用方翻译成引导文案。
   */
  async function submitRule(threshold: number, severity: string) {
    return upsertAlertRule({
      subject_type: ruleForm.subject_type,
      // 主体类型为「企业」时主体就是当前企业本身（下拉禁用取不到值）。
      subject_id:
        ruleForm.subject_type === 'tenant'
          ? tenantId
          : Number(ruleForm.subject_id),
      threshold_pct: threshold,
      severity,
      enabled: true,
      description: ruleForm.description.trim(),
      // 与预算保存同口径：只有代入企业才显式传目标租户。
      tenant_id: explicitTenantId || undefined,
    })
  }

  /**
   * handleCreateRule 提交新建告警规则（单条）。
   *
   * 参数说明：
   *   - e: [FormEvent] 表单事件
   *
   * 异常情况：
   *   - 主体未配置预算时后端 404：提示先去配置预算（规则无处评估）。
   */
  async function handleCreateRule(e: FormEvent) {
    e.preventDefault()
    setError('')
    setMessage('')
    try {
      const rule = await submitRule(
        Number(ruleForm.threshold_pct) || 80,
        ruleForm.severity,
      )
      setMessage(`告警规则已创建（阈值 ${rule.threshold_pct}%）`)
      setRuleForm((f) => ({ ...f, description: '' }))
      await reloadRules()
    } catch (err) {
      const msg = (err as Error).message
      // 后端对「主体无预算行」返回 404 not found，
      // 翻译成可操作的引导，而不是让用户对着 404 发呆。
      if (msg.includes('不存在') || msg.includes('not found')) {
        setError('该主体尚未配置预算：请先在「访问策略与额度」页为它设置预算，再创建告警规则')
      } else {
        setError(msg)
      }
    }
  }

  /**
   * handleCreateTiers 一键创建梯度规则（P6-1）。
   *
   * 行为说明：
   *   - 按业界惯例双建：80% warning（预警）+ 100% critical（红线）；
   *   - 两条规则各自独立评估、各自按日去重（同规则同日只报一次）；
   *   - 任一条已存在时按 upsert 语义覆盖（幂等，可重复点击）。
   *
   * 异常情况：
   *   - 主体未配置预算时后端 404：翻译成引导文案（与单建一致）。
   */
  async function handleCreateTiers() {
    setError('')
    setMessage('')
    try {
      await submitRule(80, 'warning')
      await submitRule(100, 'critical')
      setMessage('梯度规则已就绪：80% 预警（warning）+ 100% 红线（critical），各自按日去重')
      setRuleForm((f) => ({ ...f, description: '' }))
      await reloadRules()
    } catch (err) {
      const msg = (err as Error).message
      if (msg.includes('不存在') || msg.includes('not found')) {
        setError('该主体尚未配置预算：请先在「访问策略与额度」页为它设置预算，再创建告警规则')
      } else {
        setError(msg)
      }
    }
  }

  /**
   * handleToggleRule 启用/停用规则。
   *
   * 参数说明：
   *   - rule: [AlertRule] 目标规则
   */
  async function handleToggleRule(rule: AlertRule) {
    setError('')
    setMessage('')
    try {
      // 更新只带规则 ID 与可编辑字段，主体字段由后端保留原值。
      await upsertAlertRule({
        id: rule.id,
        subject_type: rule.subject_type,
        subject_id: rule.subject_id,
        threshold_pct: rule.threshold_pct,
        severity: rule.severity,
        enabled: !rule.enabled,
        description: rule.description,
        // 与创建/预算保存同口径：平台管理员代入企业时显式传目标租户，
        // 否则后端按令牌租户解析（租户会话 token 租户即目标，无需传）。
        tenant_id: explicitTenantId || undefined,
      })
      setMessage(rule.enabled ? '规则已停用' : '规则已启用')
      await reloadRules()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * handleDeleteRule 删除规则（二次确认）。
   *
   * 参数说明：
   *   - rule: [AlertRule] 目标规则
   */
  function handleDeleteRule(rule: AlertRule) {
    confirmBox.confirm(
      '删除告警规则',
      `确定删除主体 ${rule.subject_type}#${rule.subject_id} 的告警规则吗？历史告警事件会保留。`,
      async () => {
        await deleteAlertRule(rule.id)
        setMessage('规则已删除')
        await reloadRules()
      },
    )
  }

  /**
   * handleResolve 处理（解决）告警事件。
   *
   * 参数说明：
   *   - event: [AlertEvent] 目标事件
   */
  async function handleResolve(event: AlertEvent) {
    setError('')
    setMessage('')
    try {
      await resolveAlertEvent(event.id)
      setMessage(`事件 #${event.id} 已标记解决`)
      await reloadEvents()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE))

  return (
    <div>
      <h1 className="page-title">预算告警</h1>
      <p className="page-desc">
        给用量设个警戒线，快超预算时先收到提醒。
      </p>

      {error && <div className="alert error">{error}</div>}
      {message && <div className="alert success">{message}</div>}
      <ConfirmDialog state={confirmBox} />

      {/* ===== 问题 → 行动闭环 =====
          WHY：过去这页只有一张表，用户看到红色就不知道该干什么。
          现在第一屏给结论 + 处理入口，把「发现问题」接到「解决问题」。
          生命周期比喻：像医院化验单——先说「哪项超标、要治哪」，
          再附详细指标，而不是甩一叠化验数据让人自己解读。 */}
      {openEvents.length > 0 && (
        <CollapsibleAlert
          tone="warn"
          title={`${openEvents.length} 条告警待处理`}
          detail="这些是用量超警戒线的提醒，处理完才算闭环。"
          action={{ label: '调整额度或阈值', href: '/policy-budget' }}
          items={openEvents.map((ev) => `#${ev.id} ${ev.title}`)}
        />
      )}

      {/* ===== 告警规则区 ===== */}
      <div className="card" style={{ marginBottom: 18 }}>
        <div className="card-title">告警规则</div>
        {canWrite ? (
          <form className="inline-form" onSubmit={handleCreateRule}>
            <div className="field">
              <label htmlFor="ar-subject-type">主体类型</label>
              <select
                id="ar-subject-type"
                value={ruleForm.subject_type}
                onChange={(e) =>
                  setRuleForm({
                    ...ruleForm,
                    subject_type: e.target.value,
                    subject_id: e.target.value === 'tenant' ? String(tenantId) : '',
                  })
                }
              >
                {SUBJECT_TYPES.map((t) => (
                  <option key={t.value} value={t.value}>
                    {t.label}
                  </option>
                ))}
              </select>
            </div>
            <div className="field">
              <label htmlFor="ar-subject-id">主体</label>
              <select
                id="ar-subject-id"
                value={ruleForm.subject_id}
                onChange={(e) =>
                  setRuleForm({ ...ruleForm, subject_id: e.target.value })
                }
                required
                disabled={ruleForm.subject_type === 'tenant'}
              >
                <option value="">
                  {ruleForm.subject_type === 'tenant' ? '当前企业' : '请选择主体'}
                </option>
                {ruleForm.subject_type !== 'tenant' &&
                  subjectOptions.byType[
                    ruleForm.subject_type as keyof typeof subjectOptions.byType
                  ].map((opt) => (
                    <option key={opt.id} value={opt.id}>
                      {opt.label}
                    </option>
                  ))}
              </select>
            </div>
            <div className="field">
              <label htmlFor="ar-threshold">阈值（用量占比 %）</label>
              <input
                id="ar-threshold"
                type="number"
                min={1}
                max={100}
                value={ruleForm.threshold_pct}
                onChange={(e) =>
                  setRuleForm({ ...ruleForm, threshold_pct: e.target.value })
                }
                required
              />
            </div>
            <div className="field">
              <label htmlFor="ar-severity">级别</label>
              <select
                id="ar-severity"
                value={ruleForm.severity}
                onChange={(e) =>
                  setRuleForm({ ...ruleForm, severity: e.target.value })
                }
              >
                {SEVERITIES.map((s) => (
                  <option key={s.value} value={s.value}>
                    {s.label}
                  </option>
                ))}
              </select>
            </div>
            <div className="field">
              <label htmlFor="ar-desc">描述（可选）</label>
              <input
                id="ar-desc"
                value={ruleForm.description}
                onChange={(e) =>
                  setRuleForm({ ...ruleForm, description: e.target.value })
                }
                placeholder="例如：预算临近上限提醒"
              />
            </div>
            <button className="btn primary" type="submit">
              创建规则
            </button>
            {/* 梯度快捷键（P6-1）：同主体双建 80 预警 + 100 红线，
                幂等可重复点击（upsert 语义） */}
            <button
              className="btn"
              type="button"
              onClick={handleCreateTiers}
              title="一键创建 80% 预警（warning）+ 100% 红线（critical）两条规则"
            >
              一键梯度（80/100）
            </button>
          </form>
        ) : (
          <div className="stat-hint">当前账号没有告警写权限，无法创建规则。</div>
        )}
        {canWrite && (
          <div className="stat-hint" style={{ marginTop: 8 }}>
            可以给同一个主体配多条不同阈值（如 50%/80%/100%），每条独立判断、
            每天只提醒一次；阈值填一样则视为修改原规则。
          </div>
        )}

        <div className="card-title" style={{ marginTop: 22 }}>
          规则列表（{rules.length}）
        </div>
        {rules.length === 0 ? (
          <div className="empty">
            还没有告警规则。先在「访问策略与额度」页给选中的主体设好预算，
            再回到这里加一条阈值规则就行。
          </div>
        ) : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>ID</th>
                  <th>主体</th>
                  <th>指标</th>
                  <th>阈值</th>
                  <th>级别</th>
                  <th>状态</th>
                  <th>最近触发</th>
                  <th>描述</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                {rules.map((r) => (
                  <tr key={r.id}>
                    <td>{r.id}</td>
                    <td>
                      {r.subject_type}#{r.subject_id}
                    </td>
                    <td>
                      <span className="tag">预算用量</span>
                    </td>
                    <td>{r.threshold_pct}%</td>
                    <td>
                      <span className={severityTag(r.severity).cls}>
                        {severityTag(r.severity).text}
                      </span>
                    </td>
                    <td>
                      {r.enabled ? (
                        <span className="tag ok">启用</span>
                      ) : (
                        <span className="tag">停用</span>
                      )}
                    </td>
                    <td>
                      {r.last_fired_at ? formatTime(r.last_fired_at) : '从未触发'}
                    </td>
                    <td>{r.description || '-'}</td>
                    <td>
                      {canWrite && (
                        <>
                          <button
                            className="btn sm"
                            onClick={() => handleToggleRule(r)}
                          >
                            {r.enabled ? '停用' : '启用'}
                          </button>{' '}
                          <button
                            className="btn sm danger"
                            onClick={() => handleDeleteRule(r)}
                          >
                            删除
                          </button>
                        </>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>

      {/* ===== 告警事件区 ===== */}
      <div className="card">
        <div className="card-title">告警事件</div>
        <div className="filter-bar" style={{ marginBottom: 12 }}>
          <div className="field">
            <label htmlFor="ev-status">处理状态</label>
            <select
              id="ev-status"
              value={statusFilter}
              onChange={(e) => {
                setStatusFilter(e.target.value)
                setPage(0)
              }}
            >
              <option value="">全部</option>
              <option value="open">待处理</option>
              <option value="acknowledged">已确认</option>
              <option value="resolved">已解决</option>
            </select>
          </div>
          <span className="stat-hint">
            共 {total} 条 · 第 {page + 1}/{totalPages} 页
          </span>
        </div>

        {eventsLoading ? (
          <div className="empty">加载中…</div>
        ) : events.length === 0 ? (
          <div className="empty">
            {statusFilter === 'open'
              ? '没有待处理的告警——目前用量都在预算线以内，挺好。'
              : '还没有触发过告警。等用量涨到阈值时，这里会记录每一次触发。'}
          </div>
        ) : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>ID</th>
                  <th>类型</th>
                  <th>标题</th>
                  <th>级别</th>
                  <th>用量详情</th>
                  <th>状态</th>
                  <th>触发时间</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                {events.map((ev) => {
                  const d = ev.detail ?? {}
                  // 详情行拆解：规则触发的事件带用量/限额/占比，平铺成摘要文本。
                  const pct =
                    typeof d.usage_pct === 'number' ? `${d.usage_pct}%` : '-'
                  const weighted =
                    typeof d.weighted_usage === 'number'
                      ? formatNumber(d.weighted_usage)
                      : '-'
                  const limit =
                    typeof d.limit_amount === 'number'
                      ? formatNumber(d.limit_amount)
                      : '-'
                  const subject =
                    typeof d.subject_type === 'string'
                      ? `${d.subject_type}#${String(d.subject_id)}`
                      : '-'
                  return (
                    <tr key={ev.id}>
                      <td>{ev.id}</td>
                      <td>
                        <span className="tag">
                          {ev.alert_type === 'budget_usage'
                            ? '预算用量'
                            : ev.alert_type}
                        </span>
                      </td>
                      <td>{ev.title}</td>
                      <td>
                        <span className={severityTag(ev.severity).cls}>
                          {severityTag(ev.severity).text}
                        </span>
                      </td>
                      <td className="mono">
                        {ev.rule_id > 0
                          ? `${subject} · ${pct}（${weighted} / ${limit}）`
                          : '-'}
                      </td>
                      <td>
                        <span className={eventStatusTag(ev.status).cls}>
                          {eventStatusTag(ev.status).text}
                        </span>
                      </td>
                      <td>{formatTime(ev.created_at)}</td>
                      <td>
                        {ev.status === 'open' && canWrite && (
                          <button
                            className="btn sm"
                            onClick={() => handleResolve(ev)}
                          >
                            标记解决
                          </button>
                        )}
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        )}

        {total > PAGE_SIZE && (
          <div style={{ marginTop: 12, display: 'flex', gap: 8 }}>
            <button
              className="btn sm"
              disabled={page === 0}
              onClick={() => setPage((p) => Math.max(0, p - 1))}
            >
              上一页
            </button>
            <button
              className="btn sm"
              disabled={page + 1 >= totalPages}
              onClick={() => setPage((p) => p + 1)}
            >
              下一页
            </button>
          </div>
        )}
      </div>
    </div>
  )
}
