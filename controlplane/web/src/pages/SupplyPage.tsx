/**
 * 模型与供给合并页（P1 IA 重组：原「模型资源 / 模型价格 / 组件管理」3 页合一）。
 *
 * 结构设计：
 *   - 未配价黄条：有部署但未配任何价格的模型醒目提醒——这是「成本算不出来」
 *     的直接根因，放最顶上让平台管理员一眼看到；
 *   - 模型目录卡：供应商 → 逻辑模型 → 部署实例三层结构（Fallback 配置入口）；
 *   - 价格卡：模型标识改为下拉选择（消灭裸输入），同卡内嵌价格版本表；
 *   - 组件状态条：运行组件以紧凑横条展示（降为一行状态视图，不再占整页）。
 *   - 数据源不变：/providers、/models、/models/:id/deployments、
 *     /model-prices、/components。
 */

import { useEffect, useMemo, useState } from 'react'
import { useSearchParams, Link } from 'react-router-dom'
import {
  createDeployment,
  createModel,
  createProvider,
  deleteModel,
  fetchComponents,
  fetchDeployments,
  fetchModelPrices,
  fetchModels,
  fetchProviders,
  updateDeployment,
  upsertModelPrice,
} from '../api/manage'
import type {
  ComponentInstance,
  Model,
  ModelDeployment,
  ModelPrice,
  Provider,
} from '../api/types'
import { useAuth } from '../auth/AuthContext'
import { PERM } from '../auth/permissions'
import { formatTime } from '../components/Charts'
import ConfirmDialog from '../components/ConfirmDialog'
import { useAsyncData, useConfirm } from '../hooks/useData'

/** PROVIDER_TYPES 是可选的供应商类型。 */
const PROVIDER_TYPES = [
  { value: 'openai', label: 'OpenAI 兼容' },
  { value: 'anthropic', label: 'Anthropic' },
  { value: 'azure', label: 'Azure' },
  { value: 'qwen', label: '通义千问' },
  { value: 'local', label: '本地/自建' },
]

/** MODEL_TYPES 是可选的模型类型。 */
const MODEL_TYPES = [
  { value: 'chat', label: '对话' },
  { value: 'embedding', label: '向量' },
  { value: 'rerank', label: '重排' },
  { value: 'image', label: '图像' },
  { value: 'audio', label: '音频' },
  { value: 'other', label: '其它' },
]

/**
 * componentStatusTag 返回组件状态的显示文本与样式类。
 */
function componentStatusTag(status: string): { cls: string; text: string } {
  switch (status) {
    case 'running':
      return { cls: 'tag ok', text: '运行中' }
    case 'degraded':
      return { cls: 'tag warn', text: '降级' }
    case 'stopped':
      return { cls: 'tag danger', text: '已停止' }
    default:
      return { cls: 'tag', text: '未知' }
  }
}

/**
 * SupplyPage 是模型与供给合并页组件。
 */
export default function SupplyPage() {
  const { hasPermission } = useAuth()
  const canWriteModel = hasPermission(PERM.modelWrite)
  const canWriteConfig = hasPermission(PERM.configWrite)
  const canWriteComponent = hasPermission(PERM.componentWrite)

  // searchParams 读 URL 查询参数，用于命令面板跳转时的模型定位。
  //
  // WHY：模型目录可能有几十上百个条目，
  // 从搜索跳过来还让用户在表格里找，等于搜索没生效。
  const [searchParams] = useSearchParams()
  const focusModelSlug = (searchParams.get('model') ?? '').trim().toLowerCase()

  const [error, setError] = useState('')
  const [message, setMessage] = useState('')

  // ==== 目录区状态 ====
  const [providers, setProviders] = useState<Provider[]>([])
  const [models, setModels] = useState<Model[]>([])
  const [deployments, setDeployments] = useState<ModelDeployment[]>([])

  const [pSlug, setPSlug] = useState('')
  const [pName, setPName] = useState('')
  const [pType, setPType] = useState('openai')
  const [pBaseUrl, setPBaseUrl] = useState('')

  const [mSlug, setMSlug] = useState('')
  const [mName, setMName] = useState('')
  const [mType, setMType] = useState('chat')

  const [dModelId, setDModelId] = useState('')
  const [dProviderId, setDProviderId] = useState('')
  const [dName, setDName] = useState('')
  const [dUpstream, setDUpstream] = useState('')
  const [dPriority, setDPriority] = useState('100')
  const [dWeight, setDWeight] = useState('1')

  // ==== 价格区状态 ====
  const [prices, setPrices] = useState<ModelPrice[]>([])
  // priceModelSlug 是「挂模型」的下拉选中值：从目录里的真实模型选，消灭裸输入。
  const [priceModelSlug, setPriceModelSlug] = useState('')
  const [inputPrice, setInputPrice] = useState('')
  const [outputPrice, setOutputPrice] = useState('')
  const [cachedPrice, setCachedPrice] = useState('')

  // ==== 组件区状态 ====
  const [components, setComponents] = useState<ComponentInstance[]>([])

  const confirmBox = useConfirm()

  // 首次加载：五个接口并发。
  const { data: initData, loading, error: initError } = useAsyncData(
    () =>
      Promise.all([
        fetchProviders(),
        fetchModels(),
        fetchDeployments(0),
        fetchModelPrices(),
        fetchComponents(),
      ]),
    [],
  )

  useEffect(() => {
    if (!initData) {
      return
    }
    const [ps, ms, ds, prs, cs] = initData
    setProviders(ps)
    setModels(ms)
    setDeployments(ds)
    setPrices(prs)
    setComponents(cs)
    // 价格下拉默认选第一个模型，减少一次空选择。
    if (ms.length > 0) {
      setPriceModelSlug((cur) => cur || ms[0].slug)
    }
  }, [initData])

  useEffect(() => {
    if (initError) {
      setError(initError)
    }
  }, [initError])

  /**
   * reloadCatalog 重新拉取目录三层。
   */
  async function reloadCatalog() {
    const [ps, ms, ds] = await Promise.all([
      fetchProviders(),
      fetchModels(),
      fetchDeployments(0),
    ])
    setProviders(ps)
    setModels(ms)
    setDeployments(ds)
  }

  /**
   * reloadPrices 重新拉取价格列表。
   */
  async function reloadPrices() {
    setPrices(await fetchModelPrices())
  }

  // 未配价模型：有部署实例、但价格表里一条记录都没有的逻辑模型。
  // IMPORTANT: 这是「调用量在涨、成本算不出」的直接信号，所以放在页面顶部。
  const unpricedModels = useMemo(() => {
    const pricedSlugs = new Set(prices.map((p) => p.model_slug))
    return models.filter((m) => !pricedSlugs.has(m.slug))
  }, [models, prices])

  // 每个模型的最新价格版本号（价格表「生效中」标记用）。
  const latestVersionByModel = useMemo(() => {
    const map = new Map<string, number>()
    prices.forEach((p) => {
      const cur = map.get(p.model_slug)
      if (cur === undefined || p.price_version > cur) {
        map.set(p.model_slug, p.price_version)
      }
    })
    return map
  }, [prices])

  // 部署实例按模型分组渲染。
  const deploymentsByModelId = useMemo(() => {
    const map = new Map<number, ModelDeployment[]>()
    deployments.forEach((d) => {
      const list = map.get(d.model_id) ?? []
      list.push(d)
      map.set(d.model_id, list)
    })
    return map
  }, [deployments])

  // visibleModels 是按 URL 定位参数过滤后的模型列表。
  //
  // 无定位参数时返回全部（保持默认行为不变）；
  // 有定位参数时只留 slug 命中的那一个。
  const visibleModels = useMemo(() => {
    if (!focusModelSlug) {
      return models
    }
    return models.filter((m) => m.slug.toLowerCase() === focusModelSlug)
  }, [models, focusModelSlug])

  /**
   * submitCreateProvider 新建供应商。
   */
  async function submitCreateProvider() {
    setError('')
    setMessage('')
    try {
      await createProvider({
        slug: pSlug.trim(),
        name: pName.trim(),
        provider_type: pType,
        base_url: pBaseUrl.trim(),
      })
      setMessage(`供应商「${pSlug.trim()}」已创建`)
      setPSlug('')
      setPName('')
      setPBaseUrl('')
      await reloadCatalog()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * submitCreateModel 新建逻辑模型。
   */
  async function submitCreateModel() {
    setError('')
    setMessage('')
    try {
      await createModel({
        slug: mSlug.trim(),
        name: mName.trim(),
        model_type: mType,
      })
      setMessage(`模型「${mSlug.trim()}」已创建`)
      setMSlug('')
      setMName('')
      await reloadCatalog()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * submitCreateDeployment 新建部署实例。
   */
  async function submitCreateDeployment() {
    setError('')
    setMessage('')
    try {
      await createDeployment(Number(dModelId), {
        provider_id: Number(dProviderId),
        deployment_name: dName.trim(),
        upstream_model: dUpstream.trim(),
        priority: Number(dPriority),
        weight: Number(dWeight),
      })
      setMessage(`部署实例「${dName.trim()}」已创建`)
      setDName('')
      setDUpstream('')
      await reloadCatalog()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * handleToggleDeployment 切换部署实例启用状态。
   *
   * 参数说明：
   *   - d: [ModelDeployment] 目标部署实例
   */
  async function handleToggleDeployment(d: ModelDeployment) {
    setError('')
    setMessage('')
    try {
      const next = d.status === 'active' ? 'disabled' : 'active'
      await updateDeployment(d.id, {
        deployment_name: d.deployment_name,
        upstream_model: d.upstream_model,
        priority: d.priority,
        weight: d.weight,
        status: next,
      })
      setMessage(
        `部署实例「${d.deployment_name}」已${next === 'active' ? '启用' : '停用'}`,
      )
      await reloadCatalog()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * handlePriorityChange 调整部署优先级（onBlur 提交）。
   *
   * 说明：
   *   - 优先级越小越靠前，是 Fallback 顺序的直接来源。
   */
  async function handlePriorityChange(d: ModelDeployment, value: string) {
    const priority = Number(value)
    if (!Number.isFinite(priority) || priority === d.priority) {
      return
    }
    setError('')
    try {
      await updateDeployment(d.id, {
        deployment_name: d.deployment_name,
        upstream_model: d.upstream_model,
        priority,
        weight: d.weight,
        status: d.status,
      })
      await reloadCatalog()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * handleWeightChange 调整部署权重（onBlur 提交）。
   *
   * 说明：
   *   - 权重只在同优先级时生效，用于分流流量。
   */
  async function handleWeightChange(d: ModelDeployment, value: string) {
    const weight = Number(value)
    if (!Number.isFinite(weight) || weight <= 0 || weight === d.weight) {
      return
    }
    setError('')
    try {
      await updateDeployment(d.id, {
        deployment_name: d.deployment_name,
        upstream_model: d.upstream_model,
        priority: d.priority,
        weight,
        status: d.status,
      })
      await reloadCatalog()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * handleDelete 确认后执行删除（供应商/模型/部署共用）。
   *
   * 参数说明：
   *   - title: [string] 对话框标题
   *   - target: [string] 删除对象描述
   *   - action: [() => Promise<void>] 删除动作
   */
  function handleDelete(title: string, target: string, action: () => Promise<void>) {
    confirmBox.confirm(title, `确认删除「${target}」？该操作不可撤销。`, async () => {
      setError('')
      setMessage('')
      try {
        await action()
        setMessage(`「${target}」已删除`)
        await reloadCatalog()
      } catch (err) {
        setError((err as Error).message)
      }
    })
  }

  /**
   * submitPrice 新增价格版本。
   */
  async function submitPrice() {
    setError('')
    setMessage('')
    try {
      const created = await upsertModelPrice({
        model_slug: priceModelSlug,
        input_price: Number(inputPrice) || 0,
        output_price: Number(outputPrice) || 0,
        cached_price: Number(cachedPrice) || 0,
        currency: 'CNY',
        price_unit: 'per_1k_tokens',
      })
      setMessage(
        `模型「${created.model_slug}」已新增价格版本 v${created.price_version}`,
      )
      setInputPrice('')
      setOutputPrice('')
      setCachedPrice('')
      await reloadPrices()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  if (loading) {
    return <div className="empty">加载中…</div>
  }

  return (
    <div>
      <h1 className="page-title">模型与渠道</h1>
      <p className="page-desc">
        接了哪些模型、怎么定价——账单上的数字从这来。
      </p>

      {error && <div className="alert error">{error}</div>}
      {message && <div className="alert success">{message}</div>}

      {/* ===== 未配价黄条 ===== */}
      {unpricedModels.length > 0 && (
        <div className="alert" style={{ marginBottom: 16 }}>
          <strong>⚠ {unpricedModels.length} 个模型尚未配置价格：</strong>
          {unpricedModels.map((m) => m.slug).join('、')}
          。有调用流量的模型若没有价格版本，成本统计将无法核算——
          请在下方「价格版本」卡为其补配。
        </div>
      )}

      {/* ===== 模型目录卡 ===== */}
      <div className="card" style={{ marginBottom: 18 }}>
        <div className="card-title">
          接了哪些模型（{providers.length} 供应商 · {models.length} 模型 ·{' '}
          {deployments.length} 部署实例）
        </div>
        {focusModelSlug && (
          // 定位提示：说明为什么只剩一个模型，并给回退出口。
          <div className="card-subtitle">
            已从全局搜索定位到「{focusModelSlug}」。
            <Link to="/supply">查看全部 {models.length} 个模型</Link>。
          </div>
        )}

        {canWriteModel && (
          <>
            <div className="inline-form" style={{ marginBottom: 10 }}>
              <div className="field">
                <label htmlFor="sp-p-slug">供应商标识</label>
                <input
                  id="sp-p-slug"
                  value={pSlug}
                  onChange={(e) => setPSlug(e.target.value)}
                  placeholder="openai-main"
                  required
                />
              </div>
              <div className="field">
                <label htmlFor="sp-p-name">供应商名称</label>
                <input
                  id="sp-p-name"
                  value={pName}
                  onChange={(e) => setPName(e.target.value)}
                  placeholder="OpenAI 主渠道"
                  required
                />
              </div>
              <div className="field">
                <label htmlFor="sp-p-type">类型</label>
                <select
                  id="sp-p-type"
                  value={pType}
                  onChange={(e) => setPType(e.target.value)}
                >
                  {PROVIDER_TYPES.map((t) => (
                    <option key={t.value} value={t.value}>
                      {t.label}
                    </option>
                  ))}
                </select>
              </div>
              <div className="field">
                <label htmlFor="sp-p-url">上游地址</label>
                <input
                  id="sp-p-url"
                  value={pBaseUrl}
                  onChange={(e) => setPBaseUrl(e.target.value)}
                  placeholder="https://api.example.com/v1"
                />
              </div>
              <button className="btn primary" type="button" onClick={submitCreateProvider}>
                新建供应商
              </button>
            </div>

            <div className="inline-form" style={{ marginBottom: 10 }}>
              <div className="field">
                <label htmlFor="sp-m-slug">模型标识</label>
                <input
                  id="sp-m-slug"
                  value={mSlug}
                  onChange={(e) => setMSlug(e.target.value)}
                  placeholder="eatc-main"
                  required
                />
              </div>
              <div className="field">
                <label htmlFor="sp-m-name">模型名称</label>
                <input
                  id="sp-m-name"
                  value={mName}
                  onChange={(e) => setMName(e.target.value)}
                  placeholder="EATC 主力模型"
                  required
                />
              </div>
              <div className="field">
                <label htmlFor="sp-m-type">类型</label>
                <select
                  id="sp-m-type"
                  value={mType}
                  onChange={(e) => setMType(e.target.value)}
                >
                  {MODEL_TYPES.map((t) => (
                    <option key={t.value} value={t.value}>
                      {t.label}
                    </option>
                  ))}
                </select>
              </div>
              <button className="btn primary" type="button" onClick={submitCreateModel}>
                新建模型
              </button>
            </div>

            <div className="inline-form" style={{ marginBottom: 14 }}>
              <div className="field">
                <label htmlFor="sp-d-model">所属模型</label>
                <select
                  id="sp-d-model"
                  value={dModelId}
                  onChange={(e) => setDModelId(e.target.value)}
                  required
                >
                  <option value="">请选择模型</option>
                  {models.map((m) => (
                    <option key={m.id} value={m.id}>
                      {m.slug}
                    </option>
                  ))}
                </select>
              </div>
              <div className="field">
                <label htmlFor="sp-d-provider">供应商</label>
                <select
                  id="sp-d-provider"
                  value={dProviderId}
                  onChange={(e) => setDProviderId(e.target.value)}
                  required
                >
                  <option value="">请选择供应商</option>
                  {providers.map((p) => (
                    <option key={p.id} value={p.id}>
                      {p.slug}
                    </option>
                  ))}
                </select>
              </div>
              <div className="field">
                <label htmlFor="sp-d-name">部署名</label>
                <input
                  id="sp-d-name"
                  value={dName}
                  onChange={(e) => setDName(e.target.value)}
                  placeholder="gpt-4o-2024-11"
                  required
                />
              </div>
              <div className="field">
                <label htmlFor="sp-d-upstream">上游真实模型</label>
                <input
                  id="sp-d-upstream"
                  value={dUpstream}
                  onChange={(e) => setDUpstream(e.target.value)}
                  placeholder="gpt-4o"
                  required
                />
              </div>
              <div className="field">
                <label htmlFor="sp-d-priority">优先级（小者先）</label>
                <input
                  id="sp-d-priority"
                  type="number"
                  value={dPriority}
                  onChange={(e) => setDPriority(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="sp-d-weight">权重</label>
                <input
                  id="sp-d-weight"
                  type="number"
                  value={dWeight}
                  onChange={(e) => setDWeight(e.target.value)}
                />
              </div>
              <button
                className="btn primary"
                type="button"
                onClick={submitCreateDeployment}
                disabled={!dModelId || !dProviderId}
              >
                新建部署
              </button>
            </div>
          </>
        )}

        {models.length === 0 ? (
          <div className="empty">
            还没有接入任何模型。先在上面建一个供应商，再在它下面建模型，
            业务方才有东西可调。
          </div>
        ) : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>模型</th>
                  <th>类型</th>
                  <th>价格</th>
                  <th>部署实例（名称 / 供应商 / 优先级 / 权重 / 状态）</th>
                  {canWriteModel && <th>操作</th>}
                </tr>
              </thead>
              <tbody>
                {visibleModels.map((m) => {
                  const deps = deploymentsByModelId.get(m.id) ?? []
                  const hasPrice = latestVersionByModel.has(m.slug)
                  return (
                    <tr
                      key={m.id}
                      className={
                        focusModelSlug &&
                        m.slug.toLowerCase() === focusModelSlug
                          ? 'row-active'
                          : undefined
                      }
                    >
                      <td className="mono">{m.slug}</td>
                      <td>{m.model_type}</td>
                      <td>
                        {hasPrice ? (
                          <span className="tag ok">
                            v{latestVersionByModel.get(m.slug)}
                          </span>
                        ) : (
                          <span className="tag warn">未配价</span>
                        )}
                      </td>
                      <td>
                        {deps.length === 0 ? (
                          <span style={{ color: 'var(--text-dim)' }}>无部署</span>
                        ) : (
                          deps.map((d) => (
                            <div
                              key={d.id}
                              className="dep-row"
                              style={{ marginBottom: 6 }}
                            >
                              <span className="mono">{d.deployment_name}</span>
                              <span style={{ color: 'var(--text-dim)' }}>
                                @ {d.provider_slug}
                              </span>
                              <span className="cell-priority">
                                P
                                <input
                                  className="cell-input"
                                  defaultValue={d.priority}
                                  onBlur={(e) =>
                                    handlePriorityChange(d, e.target.value)
                                  }
                                  disabled={!canWriteModel}
                                  aria-label={`优先级 ${d.deployment_name}`}
                                />
                              </span>
                              <span className="cell-weight">
                                W
                                <input
                                  className="cell-input"
                                  defaultValue={d.weight}
                                  onBlur={(e) =>
                                    handleWeightChange(d, e.target.value)
                                  }
                                  disabled={!canWriteModel}
                                  aria-label={`权重 ${d.deployment_name}`}
                                />
                              </span>
                              <button
                                className={
                                  d.status === 'active'
                                    ? 'tag ok btn-inline'
                                    : 'tag btn-inline'
                                }
                                type="button"
                                onClick={() => handleToggleDeployment(d)}
                                disabled={!canWriteModel}
                                title="点击切换启用/停用"
                              >
                                {d.status === 'active' ? '启用' : '停用'}
                              </button>
                            </div>
                          ))
                        )}
                      </td>
                      {canWriteModel && (
                        <td>
                          <button
                            className="btn danger sm"
                            onClick={() =>
                              handleDelete(
                                '删除模型',
                                `${m.slug}（含 ${m.deployment_count} 个部署实例）`,
                                () => deleteModel(m.id).then(() => undefined),
                              )
                            }
                          >
                            删模型
                          </button>
                        </td>
                      )}
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        )}

        {canWriteModel && providers.length > 0 && (
          <div className="stat-hint" style={{ marginTop: 10 }}>
            供应商：{providers.map((p) => `${p.slug}(${p.provider_type})`).join('、')}
            。删除供应商请确认其下已无部署实例引用。
          </div>
        )}
      </div>

      {/* ===== 价格卡 ===== */}
      <div className="grid grid-2" style={{ marginBottom: 18 }}>
        <div className="card">
          <div className="card-title">新增价格版本</div>
          <div className="stat-hint" style={{ marginBottom: 12 }}>
            价格按每 1K Token 计价，单位「分」。调价追加新版本，旧版本自动划入历史区间，
            保证历史成本仍能按当时价格重算。
          </div>
          {canWriteConfig ? (
            <>
              <div className="inline-form" style={{ marginBottom: 10 }}>
                <div className="field">
                  <label htmlFor="sp-price-model">目标模型</label>
                  <select
                    id="sp-price-model"
                    value={priceModelSlug}
                    onChange={(e) => setPriceModelSlug(e.target.value)}
                    required
                  >
                    {models.length === 0 && <option value="">请先创建模型</option>}
                    {models.map((m) => (
                      <option key={m.slug} value={m.slug}>
                        {m.slug}
                        {latestVersionByModel.has(m.slug)
                          ? `（当前 v${latestVersionByModel.get(m.slug)}）`
                          : '（未配价）'}
                      </option>
                    ))}
                  </select>
                </div>
              </div>
              <div className="inline-form">
                <div className="field">
                  <label htmlFor="sp-price-input">输入单价（分/1K）</label>
                  <input
                    id="sp-price-input"
                    type="number"
                    step="0.0001"
                    min="0"
                    value={inputPrice}
                    onChange={(e) => setInputPrice(e.target.value)}
                    required
                  />
                </div>
                <div className="field">
                  <label htmlFor="sp-price-output">输出单价（分/1K）</label>
                  <input
                    id="sp-price-output"
                    type="number"
                    step="0.0001"
                    min="0"
                    value={outputPrice}
                    onChange={(e) => setOutputPrice(e.target.value)}
                    required
                  />
                </div>
                <div className="field">
                  <label htmlFor="sp-price-cached">缓存命中（分/1K）</label>
                  <input
                    id="sp-price-cached"
                    type="number"
                    step="0.0001"
                    min="0"
                    value={cachedPrice}
                    onChange={(e) => setCachedPrice(e.target.value)}
                    placeholder="0 表示不计费"
                  />
                </div>
                <button className="btn primary" type="button" onClick={submitPrice}>
                  新增版本
                </button>
              </div>
            </>
          ) : (
            <div className="stat-hint">当前账号没有配置写权限，无法调价。</div>
          )}
        </div>

        <div className="card">
          <div className="card-title">价格版本（{prices.length}）</div>
          {prices.length === 0 ? (
            <div className="empty">
              还没有配过价格。没有价格就没法算成本，账单会偏低——
              在上方表单给模型配一个价格版本。
            </div>
          ) : (
            <div className="table-wrap" style={{ maxHeight: 320, overflowY: 'auto' }}>
              <table>
                <thead>
                  <tr>
                    <th>模型</th>
                    <th>版本</th>
                    <th>输入</th>
                    <th>输出</th>
                    <th>缓存</th>
                    <th>币种</th>
                    <th>生效区间</th>
                  </tr>
                </thead>
                <tbody>
                  {prices.map((p) => {
                    const isLatest =
                      latestVersionByModel.get(p.model_slug) === p.price_version
                    return (
                      <tr key={p.id}>
                        <td className="mono">{p.model_slug}</td>
                        <td>
                          v{p.price_version}
                          {isLatest && (
                            <span className="tag ok" style={{ marginLeft: 6 }}>
                              生效中
                            </span>
                          )}
                        </td>
                        <td>{p.input_price}</td>
                        <td>{p.output_price}</td>
                        <td>{p.cached_price}</td>
                        <td>{p.currency}</td>
                        <td>
                          {formatTime(p.effective_from)}
                          {p.effective_to ? ` → ${formatTime(p.effective_to)}` : ' → 至今'}
                        </td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </div>

      {/* ===== 组件状态条 ===== */}
      <div className="card">
        <div className="card-title">运行组件（{components.length}）</div>
        {components.length === 0 ? (
          <div className="empty">
            还没有登记运行组件。组件由运维侧接入后会自动出现在这里，
            用来确认各个网关节点是否在线。
          </div>
        ) : (
          <div className="component-strip">
            {components.map((c) => {
              const tag = componentStatusTag(c.status)
              return (
                <div key={c.id} className="component-chip">
                  <div>
                    <span className="mono">{c.slug}</span>
                    <span className="tag" style={{ marginLeft: 8 }}>
                      {c.component_type}
                    </span>
                  </div>
                  <div style={{ marginTop: 6 }}>
                    <span className={tag.cls}>{tag.text}</span>
                    <span className="stat-hint" style={{ marginLeft: 8 }}>
                      v{c.version} · 检查于 {formatTime(c.last_checked_at)}
                    </span>
                  </div>
                </div>
              )
            })}
          </div>
        )}
        {canWriteComponent && (
          <div className="stat-hint" style={{ marginTop: 10 }}>
            组件的增删由运维流程接管，这里只能查看各节点的状态。
          </div>
        )}
      </div>

      <ConfirmDialog state={confirmBox} />
    </div>
  )
}
