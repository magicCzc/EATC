/**
 * 策略与额度合并页（P1 IA 重组：原「访问策略 / 额度预算」2 页合一）。
 *
 * 结构设计：
 *   - 上半区：访问策略——左卡「新建 + 策略列表（点选）」，右卡「规则表 + 新增规则」；
 *   - 下半区：额度预算——预算表单 + 预算规则表（全宽卡）。
 *   - 两者共用同一套「主体类型 + 主体」选择器（useSubjectOptions），
 *     用户在一个心智模型里完成「谁、能用什么模型、用到多少」的完整配置。
 *   - 数据源不变：/policies、/policies/:id/rules、/budgets。
 */

import { useEffect, useMemo, useState, type FormEvent } from 'react'
import {
  createPolicy,
  createPolicyRule,
  fetchBudgets,
  fetchPolicies,
  fetchPolicyRules,
  publishPolicy,
  upsertBudget,
} from '../api/manage'
import type { Budget, Policy, PolicyRule } from '../api/types'
import { useAuth } from '../auth/AuthContext'
import { PERM } from '../auth/permissions'
import { formatNumber, formatTime } from '../components/Charts'
import { useAsyncData } from '../hooks/useData'
import { useSubjectOptions } from '../hooks/useSubjectOptions'
import { usePlatformView } from '../App'

/** SUBJECT_TYPES 是可选的主体类型（策略规则与预算共用）。 */
const SUBJECT_TYPES = [
  { value: 'tenant', label: '企业' },
  { value: 'department', label: '部门' },
  { value: 'project', label: '项目' },
  { value: 'application', label: '应用' },
]

/** CLASSES 是可选的请求类别（预算用）。 */
const CLASSES = ['chat', 'embedding', 'rerank', 'batch', 'other']

/**
 * policyStatusTag 返回策略状态的标签样式与文本。
 *
 * 参数说明：
 *   - status: [string] 策略状态
 *
 * 返回说明：
 *   - [{ cls, text }] 样式类与显示文本
 */
function policyStatusTag(status: string): { cls: string; text: string } {
  switch (status) {
    case 'published':
      return { cls: 'tag ok', text: '已发布' }
    case 'draft':
      return { cls: 'tag warn', text: '草稿' }
    case 'disabled':
      return { cls: 'tag danger', text: '已停用' }
    default:
      return { cls: 'tag', text: status }
  }
}

/**
 * PolicyBudgetPage 是策略与额度合并页组件。
 */
export default function PolicyBudgetPage() {
  const { hasPermission, tenantId: sessionTenantId, isPlatformAdmin } = useAuth()
  // IMPORTANT: tenantId 只表达「页面语义上的当前企业」（主体回落、表单默认值）；
  // explicitTenantId 才决定要不要显式传给后端——后端 P0 约定租户主体的
  // 查询参数出现任何 tenant_id（含 0）都判 403，所以租户主体必须完全不传。
  let tenantId = sessionTenantId
  let explicitTenantId = 0
  try {
    const view = usePlatformView()
    if (isPlatformAdmin && !view.platformView && view.activeTenantId > 0) {
      tenantId = view.activeTenantId
      // 仅「平台管理员代入企业」才显式传，后端据此解析目标租户。
      explicitTenantId = view.activeTenantId
    }
  } catch {
    // Provider 外回落会话租户。
  }
  // 查询串专用：0 转成 undefined， queryString 才会真正省略参数
  // （数字 0 会被序列化成 "tenant_id=0"，后端照样 403）。
  const explicitQueryTenantId = explicitTenantId || undefined

  const canWritePolicy = hasPermission(PERM.policyWrite)
  const canWriteBudget = hasPermission(PERM.budgetWrite)

  const [error, setError] = useState('')
  const [message, setMessage] = useState('')

  // ==== 策略区状态 ====
  const [policies, setPolicies] = useState<Policy[]>([])
  const [selected, setSelected] = useState(0)
  const [rules, setRules] = useState<PolicyRule[]>([])

  const [pSlug, setPSlug] = useState('')
  const [pName, setPName] = useState('')
  const [pDesc, setPDesc] = useState('')

  const [ruleForm, setRuleForm] = useState({
    subject_type: 'tenant',
    subject_id: '',
    effect: 'allow',
    model_slug: '',
    rpm_limit: '',
    tpm_limit: '',
    max_tokens: '',
  })

  // ==== 预算区状态 ====
  const [budgets, setBudgets] = useState<Budget[]>([])
  const [budgetForm, setBudgetForm] = useState({
    subject_type: 'tenant',
    subject_id: '',
    class: 'chat',
    limit_amount: '',
    inherit_parents: true,
    description: '',
  })

  const [loading, setLoading] = useState(true)

  // 组织主体候选：策略规则与预算表单共用。
  const subjectOptions = useSubjectOptions(tenantId)

  // 首次加载：策略 + 预算（企业列表由顶栏代入选择器负责，这里不再拉取）。
  // NOTE: 租户主体不传 tenant_id，由后端按令牌锁定（P0 安全约定）。
  const { data: initData, loading: initLoading, error: initError } = useAsyncData(
    () =>
      Promise.all([
        fetchPolicies(explicitQueryTenantId),
        fetchBudgets(explicitQueryTenantId),
      ]),
    // tenantId 变化（平台管理员切代入企业）时整体重拉。
    [tenantId],
  )

  useEffect(() => {
    if (!initData) {
      return
    }
    const [ps, bs] = initData
    setPolicies(ps)
    setBudgets(bs)
    // 切换企业后已选策略可能不属于新企业，重置选中。
    setSelected(0)
    setRules([])
    // 默认主体：预算表单选中当前企业本身。
    setBudgetForm((f) => ({ ...f, subject_type: 'tenant', subject_id: String(tenantId) }))
    if (!initLoading) {
      setLoading(false)
    }
  }, [initData, initLoading, tenantId])

  useEffect(() => {
    if (initError) {
      setError(initError)
      setLoading(false)
    }
  }, [initError])

  // 选中策略时拉规则。
  useEffect(() => {
    if (!selected) {
      setRules([])
      return
    }
    let cancelled = false
    fetchPolicyRules(selected)
      .then((data) => {
        if (!cancelled) {
          setRules(data)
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
  }, [selected])

  const current = useMemo(
    () => policies.find((p) => p.id === selected),
    [policies, selected],
  )

  /**
   * reloadPolicies 刷新策略列表。
   */
  async function reloadPolicies() {
    setPolicies(await fetchPolicies(explicitQueryTenantId))
  }

  /**
   * reloadBudgets 刷新预算列表。
   */
  async function reloadBudgets() {
    setBudgets(await fetchBudgets(explicitQueryTenantId))
  }

  /**
   * handleCreatePolicy 提交创建策略。
   *
   * 参数说明：
   *   - e: [FormEvent] 表单事件
   */
  async function handleCreatePolicy(e: FormEvent) {
    e.preventDefault()
    setError('')
    setMessage('')
    try {
      const policy = await createPolicy({
        slug: pSlug.trim(),
        name: pName.trim(),
        description: pDesc.trim(),
        // 写接口的 body tenant_id 只在平台管理员代入时显式传；
        // 租户主体省略，后端用令牌租户（CanAccessTenant 天然放行本企业）。
        tenant_id: explicitTenantId || undefined,
      })
      setMessage(`策略「${policy.name}」已创建，继续为其添加规则`)
      setPSlug('')
      setPName('')
      setPDesc('')
      await reloadPolicies()
      setSelected(policy.id)
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * handlePublish 发布策略（版本自增，供数据面幂等下发）。
   *
   * 参数说明：
   *   - policy: [Policy] 目标策略
   */
  async function handlePublish(policy: Policy) {
    setError('')
    setMessage('')
    try {
      const updated = await publishPolicy(policy.id)
      setMessage(`策略「${updated.name}」已发布，版本 v${updated.version}`)
      await reloadPolicies()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * handleAddRule 提交新增规则。
   *
   * 参数说明：
   *   - e: [FormEvent] 表单事件
   */
  async function handleAddRule(e: FormEvent) {
    e.preventDefault()
    if (!selected) {
      setError('请先选择一个策略')
      return
    }
    setError('')
    setMessage('')
    try {
      await createPolicyRule(selected, {
        subject_type: ruleForm.subject_type,
        // 主体类型为「企业」时主体就是当前企业本身，下拉禁用取不到值，
        // 必须回落到 tenantId。
        subject_id:
          ruleForm.subject_type === 'tenant'
            ? tenantId
            : Number(ruleForm.subject_id),
        effect: ruleForm.effect,
        model_slug: ruleForm.model_slug.trim(),
        rpm_limit: Number(ruleForm.rpm_limit) || 0,
        tpm_limit: Number(ruleForm.tpm_limit) || 0,
        max_tokens: Number(ruleForm.max_tokens) || 0,
      })
      setMessage('规则已添加')
      setRules(await fetchPolicyRules(selected))
      // 同步刷新策略列表，让「规则数」列实时更新。
      await reloadPolicies()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * handleSaveBudget 提交预算设置。
   *
   * 参数说明：
   *   - e: [FormEvent] 表单事件
   */
  async function handleSaveBudget(e: FormEvent) {
    e.preventDefault()
    setError('')
    setMessage('')
    try {
      await upsertBudget({
        subject_type: budgetForm.subject_type,
        subject_id:
          budgetForm.subject_type === 'tenant'
            ? tenantId
            : Number(budgetForm.subject_id),
        class: budgetForm.class,
        limit_amount: Number(budgetForm.limit_amount) || 0,
        inherit_parents: budgetForm.inherit_parents,
        description: budgetForm.description.trim(),
        // 与创建策略同口径：只有代入企业才显式传目标租户。
        tenant_id: explicitTenantId || undefined,
      })
      setMessage('预算已保存')
      setBudgetForm((f) => ({ ...f, description: '' }))
      await reloadBudgets()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * 主体选择下拉的公共渲染片段：策略规则与预算两处复用。
   *
   * 参数说明：
   *   - idPrefix: [string] 表单控件 id 前缀（避免两表单 id 冲突）
   *   - form: [{ subject_type, subject_id }] 当前表单值
   *   - onChange: [(v: { subject_type: string; subject_id: string }) => void] 更新回调
   */
  function renderSubjectSelect(
    idPrefix: string,
    form: { subject_type: string; subject_id: string },
    onChange: (v: { subject_type: string; subject_id: string }) => void,
  ) {
    return (
      <>
        <div className="field">
          <label htmlFor={`${idPrefix}-subject-type`}>主体类型</label>
          <select
            id={`${idPrefix}-subject-type`}
            value={form.subject_type}
            onChange={(e) =>
              onChange({
                subject_type: e.target.value,
                // 切换类型后旧的 ID 可能不再属于新类型，必须清空。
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
          <label htmlFor={`${idPrefix}-subject-id`}>主体</label>
          <select
            id={`${idPrefix}-subject-id`}
            value={form.subject_id}
            onChange={(e) => onChange({ ...form, subject_id: e.target.value })}
            required
            disabled={form.subject_type === 'tenant'}
          >
            <option value="">
              {form.subject_type === 'tenant' ? '当前企业' : '请选择主体'}
            </option>
            {form.subject_type !== 'tenant' &&
              subjectOptions.byType[
                form.subject_type as keyof typeof subjectOptions.byType
              ].map((opt) => (
                <option key={opt.id} value={opt.id}>
                  {opt.label}
                </option>
              ))}
          </select>
        </div>
      </>
    )
  }

  if (loading && initLoading) {
    return <div className="empty">加载中…</div>
  }

  return (
    <div>
      <h1 className="page-title">访问策略与额度</h1>
      <p className="page-desc">
        谁能用哪些模型、每月最多花多少。
      </p>

      {error && <div className="alert error">{error}</div>}
      {message && <div className="alert success">{message}</div>}

      {/* ===== 访问策略区 ===== */}
      <div className="grid grid-2" style={{ marginBottom: 18 }}>
        <div className="card">
          <div className="card-title">新建策略</div>
          {canWritePolicy ? (
            <form className="stack-form" onSubmit={handleCreatePolicy}>
              <div className="inline-form">
                <div className="field">
                  <label htmlFor="p-slug">策略标识（企业内唯一）</label>
                  <input
                    id="p-slug"
                    value={pSlug}
                    onChange={(e) => setPSlug(e.target.value)}
                    placeholder="default-allow"
                    required
                  />
                </div>
                <div className="field">
                  <label htmlFor="p-name">名称</label>
                  <input
                    id="p-name"
                    value={pName}
                    onChange={(e) => setPName(e.target.value)}
                    placeholder="默认放行策略"
                    required
                  />
                </div>
              </div>
              <div className="inline-form">
                <div className="field" style={{ minWidth: 240 }}>
                  <label htmlFor="p-desc">描述（可选）</label>
                  <input
                    id="p-desc"
                    value={pDesc}
                    onChange={(e) => setPDesc(e.target.value)}
                  />
                </div>
                <button className="btn primary" type="submit">
                  创建策略
                </button>
              </div>
            </form>
          ) : (
            <div className="stat-hint">当前账号没有策略写权限，无法新建。</div>
          )}

          <div className="card-title" style={{ marginTop: 24 }}>
            策略列表（{policies.length}）· 点击行查看规则
          </div>
          {policies.length === 0 ? (
            <div className="empty">
              还没有策略。用上方「新建策略」建一条，再在右边给它加规则，
              就能限制谁能用哪些模型了。
            </div>
          ) : (
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    <th>标识</th>
                    <th>名称</th>
                    <th>状态</th>
                    <th>版本</th>
                    <th>规则</th>
                    <th>操作</th>
                  </tr>
                </thead>
                <tbody>
                  {policies.map((p) => {
                    const tag = policyStatusTag(p.status)
                    return (
                      <tr
                        key={p.id}
                        onClick={() => setSelected(p.id)}
                        style={{
                          cursor: 'pointer',
                          background:
                            p.id === selected ? 'var(--accent-soft)' : undefined,
                        }}
                      >
                        <td className="mono">{p.slug}</td>
                        <td>{p.name}</td>
                        <td>
                          <span className={tag.cls}>{tag.text}</span>
                        </td>
                        <td>v{p.version}</td>
                        <td>{p.rule_count}</td>
                        <td>
                          {canWritePolicy && (
                            <button
                              className="btn sm"
                              onClick={(e) => {
                                // 阻断冒泡：点发布不能触发行选中。
                                e.stopPropagation()
                                handlePublish(p)
                              }}
                            >
                              发布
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
        </div>

        <div className="card">
          <div className="card-title">
            策略规则{current ? `（${current.name} · v${current.version}）` : ''}
          </div>

          {!current ? (
            <div className="empty">
              先在左边点一行策略，这里就会显示它管着谁、能用哪些模型。
            </div>
          ) : (
            <>
              {rules.length === 0 ? (
                <div className="empty">
                  这条策略还没有规则。往下方的「添加规则」里填一条，
                  告诉网关谁能用哪些模型、限多快。
                </div>
              ) : (
                <div className="table-wrap" style={{ marginBottom: 16 }}>
                  <table>
                    <thead>
                      <tr>
                        <th>主体</th>
                        <th>效果</th>
                        <th>模型</th>
                        <th>RPM</th>
                        <th>TPM</th>
                        <th>Max Tokens</th>
                      </tr>
                    </thead>
                    <tbody>
                      {rules.map((r) => (
                        <tr key={r.id}>
                          <td>
                            {r.subject_type}#{r.subject_id}
                          </td>
                          <td>
                            <span
                              className={r.effect === 'allow' ? 'tag ok' : 'tag danger'}
                            >
                              {r.effect}
                            </span>
                          </td>
                          <td>{r.model_slug || '全部'}</td>
                          <td>{r.rpm_limit || '不限'}</td>
                          <td>{r.tpm_limit || '不限'}</td>
                          <td>{r.max_tokens || '不限'}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}

              <div className="card-title">新增规则</div>
              {canWritePolicy ? (
                <form className="stack-form" onSubmit={handleAddRule}>
                  <div className="inline-form">
                    {renderSubjectSelect('r', ruleForm, (v) =>
                      setRuleForm({ ...ruleForm, ...v }),
                    )}
                  </div>
                  <div className="inline-form">
                    <div className="field">
                      <label htmlFor="r-effect">效果</label>
                      <select
                        id="r-effect"
                        value={ruleForm.effect}
                        onChange={(e) =>
                          setRuleForm({ ...ruleForm, effect: e.target.value })
                        }
                      >
                        <option value="allow">allow</option>
                        <option value="deny">deny</option>
                      </select>
                    </div>
                    <div className="field">
                      <label htmlFor="r-model">模型（可选）</label>
                      <input
                        id="r-model"
                        value={ruleForm.model_slug}
                        onChange={(e) =>
                          setRuleForm({ ...ruleForm, model_slug: e.target.value })
                        }
                        placeholder="留空=全部"
                      />
                    </div>
                  </div>
                  <div className="inline-form">
                    <div className="field">
                      <label htmlFor="r-rpm">RPM</label>
                      <input
                        id="r-rpm"
                        type="number"
                        value={ruleForm.rpm_limit}
                        onChange={(e) =>
                          setRuleForm({ ...ruleForm, rpm_limit: e.target.value })
                        }
                        placeholder="0=不限"
                      />
                    </div>
                    <div className="field">
                      <label htmlFor="r-tpm">TPM</label>
                      <input
                        id="r-tpm"
                        type="number"
                        value={ruleForm.tpm_limit}
                        onChange={(e) =>
                          setRuleForm({ ...ruleForm, tpm_limit: e.target.value })
                        }
                        placeholder="0=不限"
                      />
                    </div>
                    <div className="field">
                      <label htmlFor="r-max">Max Tokens</label>
                      <input
                        id="r-max"
                        type="number"
                        value={ruleForm.max_tokens}
                        onChange={(e) =>
                          setRuleForm({ ...ruleForm, max_tokens: e.target.value })
                        }
                        placeholder="0=不限"
                      />
                    </div>
                    <button className="btn primary" type="submit">
                      添加规则
                    </button>
                  </div>
                </form>
              ) : (
                <div className="stat-hint">
                  当前账号没有策略写权限，无法新增规则。
                </div>
              )}
            </>
          )}
        </div>
      </div>

      {/* ===== 额度预算区 ===== */}
      <div className="card">
        <div className="card-title">每月花费上限</div>
        <div className="stat-hint" style={{ marginBottom: 12 }}>
          给某个部门/项目/应用定一个月度 Token 上限，超了就拦下来。
          填 0 表示不限额。
        </div>
        {canWriteBudget ? (
          <form className="inline-form" onSubmit={handleSaveBudget}>
            {renderSubjectSelect('b', budgetForm, (v) =>
              setBudgetForm({ ...budgetForm, ...v }),
            )}
            <div className="field">
              <label htmlFor="b-class">请求类别</label>
              <select
                id="b-class"
                value={budgetForm.class}
                onChange={(e) =>
                  setBudgetForm({ ...budgetForm, class: e.target.value })
                }
              >
                {CLASSES.map((c) => (
                  <option key={c} value={c}>
                    {c}
                  </option>
                ))}
              </select>
            </div>
            <div className="field">
              <label htmlFor="b-limit">上限（加权 Token）</label>
              <input
                id="b-limit"
                type="number"
                value={budgetForm.limit_amount}
                onChange={(e) =>
                  setBudgetForm({ ...budgetForm, limit_amount: e.target.value })
                }
                placeholder="0=不限额"
                required
              />
            </div>
            <div className="field">
              <label htmlFor="b-inherit">继承父级</label>
              <select
                id="b-inherit"
                value={budgetForm.inherit_parents ? '1' : '0'}
                onChange={(e) =>
                  setBudgetForm({
                    ...budgetForm,
                    inherit_parents: e.target.value === '1',
                  })
                }
              >
                <option value="1">是（参与 min(父,子)）</option>
                <option value="0">否</option>
              </select>
            </div>
            <div className="field">
              <label htmlFor="b-desc">描述</label>
              <input
                id="b-desc"
                value={budgetForm.description}
                onChange={(e) =>
                  setBudgetForm({ ...budgetForm, description: e.target.value })
                }
                placeholder="可选"
              />
            </div>
            <button className="btn primary" type="submit">
              保存预算
            </button>
          </form>
        ) : (
          <div className="stat-hint">当前账号没有预算写权限，无法设置预算。</div>
        )}

        <div className="card-title" style={{ marginTop: 22 }}>
          预算规则（{budgets.length}）
        </div>
        {budgets.length === 0 ? (
          <div className="empty">
            还没有设过预算。用上方表单给某个主体定一个月度上限，
            超额后网关就会拦下来，同时触发「预算告警」。
          </div>
        ) : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>ID</th>
                  <th>主体</th>
                  <th>类别</th>
                  <th>上限</th>
                  <th>继承父级</th>
                  <th>权重</th>
                  <th>描述</th>
                  <th>更新时间</th>
                </tr>
              </thead>
              <tbody>
                {budgets.map((b) => (
                  <tr key={b.id}>
                    <td>{b.id}</td>
                    <td>
                      {b.subject_type}#{b.subject_id}
                    </td>
                    <td>
                      <span className="tag">{b.class}</span>
                    </td>
                    <td>
                      {b.limit_amount > 0
                        ? formatNumber(b.limit_amount)
                        : '不限额'}
                    </td>
                    <td>
                      {b.inherit_parents ? (
                        <span className="tag ok">是</span>
                      ) : (
                        <span className="tag">否</span>
                      )}
                    </td>
                    <td className="mono">{JSON.stringify(b.weights ?? {})}</td>
                    <td>{b.description || '-'}</td>
                    <td>{formatTime(b.updated_at)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>
    </div>
  )
}
