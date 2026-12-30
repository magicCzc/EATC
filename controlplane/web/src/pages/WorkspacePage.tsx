/**
 * 组织与接入合并页（P1 IA 重组：原「组织架构 / 成员管理 / 访问凭证」3 页合一）。
 *
 * 结构设计：
 *   - 左栏：组织树（部门 → 项目 → 应用），可展开层级、新建节点、删除节点；
 *   - 右栏上：成员管理卡——添加成员表单 + 成员列表；
 *   - 右栏下：访问凭证卡——签发表单 + 凭证列表（选中应用节点时按应用过滤）。
 *   - 数据源不变：/tenants/:id/{departments,projects,applications,members}、
 *     /credentials。
 */

import { useEffect, useMemo, useState, type FormEvent } from 'react'
import { fetchRoles } from '../api/auth'
import {
  addTenantMember,
  createApplication,
  createDepartment,
  createProject,
  deleteApplication,
  deleteDepartment,
  deleteProject,
  fetchApplications,
  fetchCredentials,
  fetchDepartments,
  fetchProjects,
  fetchTenants,
  fetchTenantMembers,
  issueCredential,
  removeTenantMember,
  revokeCredential,
} from '../api/manage'
import type {
  Application,
  Credential,
  Department,
  Membership,
  Project,
  Role,
  Tenant,
} from '../api/types'
import { useAuth } from '../auth/AuthContext'
import { PERM } from '../auth/permissions'
import { formatTime } from '../components/Charts'
import ConfirmDialog from '../components/ConfirmDialog'
import { useConfirm } from '../hooks/useData'
import { usePlatformView } from '../App'

/**
 * NodeKind 是组织节点的类型。
 */
type NodeKind = 'department' | 'project' | 'application'

/**
 * OrgNode 是组织树上的一个节点。
 */
interface OrgNode {
  /** kind 是节点类型。 */
  kind: NodeKind
  /** id 是节点 ID。 */
  id: number
  /** slug 是短名。 */
  slug: string
  /** name 是显示名。 */
  name: string
  /** depth 是层级深度，0 表示顶层。 */
  depth: number
}

/**
 * nodeKey 生成节点唯一键。
 *
 * 参数说明：
 *   - kind: [NodeKind] 节点类型
 *   - id: [number] 节点 ID
 *
 * 返回说明：
 *   - [string] 形如 "department:3" 的唯一键
 */
function nodeKey(kind: NodeKind, id: number): string {
  return `${kind}:${id}`
}

/**
 * credentialStatusText 返回凭证状态的中文显示。
 *
 * 说明：
 *   - 「已过期」与「已吊销」是两回事：过期是到期自动失效，
 *     吊销是管理员主动掐断。
 */
function credentialStatusText(status: string): string {
  switch (status) {
    case 'active':
      return '生效中'
    case 'revoked':
      return '已吊销'
    case 'expired':
      return '已过期'
    default:
      return status
  }
}

/**
 * credentialStatusTagClass 返回凭证状态的标签样式类。
 */
function credentialStatusTagClass(status: string): string {
  switch (status) {
    case 'active':
      return 'tag ok'
    case 'expired':
      return 'tag warn'
    default:
      return 'tag danger'
  }
}

/**
 * WorkspacePage 是组织与接入合并页组件。
 */
export default function WorkspacePage() {
  const { hasPermission, tenantId: sessionTenantId, isPlatformAdmin } = useAuth()
  // 平台管理员切到企业视图时会代入所选企业；租户主体用会话租户。
  // 组件在 Provider 外（如测试环境）渲染时回落到会话租户。
  // isInPlatformView 记录「当前是否停在平台运营视图」，
  // 供空态文案区分「平台视图未代入企业」与「会话真的没关联企业」。
  let activeTenantId = sessionTenantId
  let isInPlatformView = false
  // setPlatformView 是视图切换函数，用于「一键切到企业视图」的引导按钮。
  let setPlatformView: ((v: boolean) => void) | null = null
  try {
    const view = usePlatformView()
    setPlatformView = view.setPlatformView
    if (isPlatformAdmin) {
      isInPlatformView = view.platformView
      if (!view.platformView && view.activeTenantId > 0) {
        activeTenantId = view.activeTenantId
      }
    }
  } catch {
    // Provider 外直接用登录会话的租户。
  }

  // switchToTenantView 切换到企业工作台视图。
  //
  // WHY 需要它：平台视图下访问本页是「死胡同」，
  // 只给一句提示等于让用户自己在顶栏里找切换控件。
  // 这里直接把视图切过去，省掉一次搜寻。
  const switchToTenantView = () => {
    setPlatformView?.(false)
  }

  // 五个独立权限位：部门/项目/应用/成员/凭证的写操作分别控制。
  const canWriteDepartment = hasPermission(PERM.departmentWrite)
  const canWriteProject = hasPermission(PERM.projectWrite)
  const canWriteApplication = hasPermission(PERM.applicationWrite)
  const canWriteMember = hasPermission(PERM.memberWrite)
  const canWriteCredential = hasPermission(PERM.credentialWrite)

  const [tenants, setTenants] = useState<Tenant[]>([])
  const [departments, setDepartments] = useState<Department[]>([])
  const [projects, setProjects] = useState<Project[]>([])
  const [applications, setApplications] = useState<Application[]>([])
  const [members, setMembers] = useState<Membership[]>([])
  const [roles, setRoles] = useState<Role[]>([])
  const [credentials, setCredentials] = useState<Credential[]>([])

  const [error, setError] = useState('')
  const [message, setMessage] = useState('')
  const [loading, setLoading] = useState(true)

  // selectedKey 是组织树当前选中的节点（左树右表的联动枢纽）。
  const [selectedKey, setSelectedKey] = useState('')

  // 新建组织节点表单。
  const [newKind, setNewKind] = useState<NodeKind>('department')
  const [parentKey, setParentKey] = useState('')
  const [slug, setSlug] = useState('')
  const [name, setName] = useState('')
  const [description, setDescription] = useState('')

  // 添加成员表单。
  const [mUsername, setMUsername] = useState('')
  const [mDisplayName, setMDisplayName] = useState('')
  const [mPassword, setMPassword] = useState('')
  const [mRole, setMRole] = useState('tenant_viewer')

  // 签发凭证表单。
  const [cName, setCName] = useState('')
  const [cExpiresAt, setCExpiresAt] = useState('')
  // issuedKey 保存刚签发的明文密钥，只在本次会话内展示一次。
  const [issuedKey, setIssuedKey] = useState('')

  const confirmBox = useConfirm()

  // 首次加载企业列表与角色列表。
  useEffect(() => {
    let cancelled = false
    Promise.all([fetchTenants(), fetchRoles()])
      .then(([ts, rs]) => {
        if (cancelled) {
          return
        }
        setTenants(ts)
        setRoles(rs)
      })
      .catch((err) => {
        if (!cancelled) {
          setError((err as Error).message)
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

  // 切换企业时刷新组织树 + 成员 + 凭证。
  useEffect(() => {
    if (!activeTenantId) {
      setDepartments([])
      setProjects([])
      setApplications([])
      setMembers([])
      setCredentials([])
      return
    }
    let cancelled = false
    setLoading(true)
    Promise.all([
      fetchDepartments(activeTenantId),
      fetchProjects(activeTenantId),
      fetchApplications(activeTenantId),
      fetchTenantMembersSafe(activeTenantId),
      fetchCredentials(activeTenantId),
    ])
      .then(([deps, projs, apps, mems, creds]) => {
        if (cancelled) {
          return
        }
        setDepartments(deps)
        setProjects(projs)
        setApplications(apps)
        setMembers(mems)
        setCredentials(creds)
        setError('')
      })
      .catch((err) => {
        if (!cancelled) {
          setError((err as Error).message)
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
  }, [activeTenantId])

  /**
   * fetchTenantMembersSafe 拉取成员列表，失败不阻塞整页。
   *
   * 说明：
   *   - 只有 memberRead 权限的账号才拉成员；403 会中断 Promise.all，
   *     这里包一层让失败降级为空列表。
   */
  async function fetchTenantMembersSafe(tenantId: number): Promise<Membership[]> {
    if (!hasPermission(PERM.memberRead)) {
      return []
    }
    try {
      return await fetchTenantMembers(tenantId)
    } catch {
      return []
    }
  }

  /**
   * reload 刷新组织三层数据。
   */
  async function reloadOrg() {
    if (!activeTenantId) {
      return
    }
    const [deps, projs, apps] = await Promise.all([
      fetchDepartments(activeTenantId),
      fetchProjects(activeTenantId),
      fetchApplications(activeTenantId),
    ])
    setDepartments(deps)
    setProjects(projs)
    setApplications(apps)
  }

  // 组织树节点列表：按层级顺序拼接（部门按 path 排序保证父在前）。
  const nodes = useMemo<OrgNode[]>(() => {
    const result: OrgNode[] = []
    const sortedDeps = [...departments].sort((a, b) =>
      a.path.localeCompare(b.path),
    )
    sortedDeps.forEach((d) => {
      result.push({
        kind: 'department',
        id: d.id,
        slug: d.slug,
        name: d.name,
        depth: d.depth,
      })
    })
    projects.forEach((p) => {
      result.push({
        kind: 'project',
        id: p.id,
        slug: p.slug,
        name: p.name,
        depth: 1,
      })
    })
    applications.forEach((a) => {
      result.push({
        kind: 'application',
        id: a.id,
        slug: a.slug,
        name: a.name,
        depth: 2,
      })
    })
    return result
  }, [departments, projects, applications])

  // 可作为父节点的候选（按新建类型过滤）。
  const parentCandidates = useMemo(() => {
    if (newKind === 'application') {
      // 应用必须挂在项目下。
      return nodes.filter((n) => n.kind === 'project')
    }
    // 部门与项目都可挂在任意部门下（留空则直属企业）。
    return nodes.filter((n) => n.kind === 'department')
  }, [nodes, newKind])

  // 选中应用节点时凭证表按该应用过滤；未选中时展示全部凭证。
  const selectedAppId = useMemo(() => {
    if (!selectedKey.startsWith('application:')) {
      return 0
    }
    return Number(selectedKey.split(':')[1])
  }, [selectedKey])

  const visibleCredentials = useMemo(() => {
    if (selectedAppId === 0) {
      return credentials
    }
    return credentials.filter((c) => c.application_id === selectedAppId)
  }, [credentials, selectedAppId])

  // 应用名映射：凭证表把 application_id 翻译成应用名。
  const applicationNameById = useMemo(() => {
    const map = new Map<number, string>()
    applications.forEach((a) => {
      map.set(a.id, a.name)
    })
    return map
  }, [applications])

  // 选中的节点对象（右侧标题展示用）。
  const selectedNode = nodes.find(
    (n) => nodeKey(n.kind, n.id) === selectedKey,
  )

  /**
   * handleCreateOrg 提交新建组织节点。
   *
   * 参数说明：
   *   - e: [FormEvent] 表单事件
   */
  async function handleCreateOrg(e: FormEvent) {
    e.preventDefault()
    setError('')
    setMessage('')
    try {
      const parentId = parentKey === '' ? 0 : Number(parentKey.split(':')[1])
      if (newKind === 'department') {
        await createDepartment(activeTenantId, {
          slug: slug.trim(),
          name: name.trim(),
          parent_id: parentId,
        })
        setMessage(`部门「${name.trim()}」创建成功`)
      } else if (newKind === 'project') {
        await createProject(activeTenantId, {
          slug: slug.trim(),
          name: name.trim(),
          department_id: parentId,
          description: description.trim(),
        })
        setMessage(`项目「${name.trim()}」创建成功`)
      } else {
        // 应用必须有父项目——凭证挂在应用下，应用又挂在项目下。
        if (parentKey === '') {
          setError('应用必须选择一个所属项目')
          return
        }
        await createApplication(activeTenantId, {
          slug: slug.trim(),
          name: name.trim(),
          project_id: parentId,
          description: description.trim(),
        })
        setMessage(`应用「${name.trim()}」创建成功`)
      }
      setSlug('')
      setName('')
      setDescription('')
      setParentKey('')
      await reloadOrg()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * handleDeleteOrg 删除指定组织节点（带确认弹窗）。
   *
   * 说明：
   *   - 节点下仍有子节点/凭证时后端返回 409，由全局错误提示承载。
   */
  function handleDeleteOrg(kind: NodeKind, id: number, label: string) {
    confirmBox.confirm(
      `删除${kind === 'department' ? '部门' : kind === 'project' ? '项目' : '应用'}`,
      `确认删除「${label}」？该操作不可撤销。`,
      async () => {
        if (kind === 'department') {
          await deleteDepartment(activeTenantId, id)
        } else if (kind === 'project') {
          await deleteProject(activeTenantId, id)
        } else {
          await deleteApplication(activeTenantId, id)
        }
        if (selectedKey === nodeKey(kind, id)) {
          setSelectedKey('')
        }
        setMessage(`「${label}」已删除`)
        await reloadOrg()
      },
    )
  }

  /**
   * handleAddMember 提交添加成员。
   *
   * 参数说明：
   *   - e: [FormEvent] 表单事件
   */
  async function handleAddMember(e: FormEvent) {
    e.preventDefault()
    setError('')
    setMessage('')
    try {
      await addTenantMember(activeTenantId, {
        username: mUsername.trim(),
        password: mPassword ? mPassword : undefined,
        role: mRole,
        display_name: mDisplayName.trim(),
      })
      setMessage(`用户「${mUsername.trim()}」已加入企业`)
      setMUsername('')
      setMPassword('')
      setMDisplayName('')
      setMembers(await fetchTenantMembers(activeTenantId))
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * handleRemoveMember 移除成员角色绑定。
   *
   * 参数说明：
   *   - member: [Membership] 目标成员关系
   */
  function handleRemoveMember(member: Membership) {
    confirmBox.confirm(
      '移除成员',
      `确认移除 ${member.username} 的「${member.role_slug}」角色？`,
      async () => {
        await removeTenantMember(activeTenantId, member.user_id, member.role_slug)
        setMessage(`已移除 ${member.username} 的「${member.role_slug}」角色`)
        setMembers(await fetchTenantMembers(activeTenantId))
      },
    )
  }

  /**
   * handleIssueCredential 提交签发凭证。
   *
   * 参数说明：
   *   - e: [FormEvent] 表单事件
   */
  async function handleIssueCredential(e: FormEvent) {
    e.preventDefault()
    setError('')
    setMessage('')
    setIssuedKey('')
    // 签发目标应用：优先用树中选中的应用节点，否则回落到第一个应用。
    const targetAppId =
      selectedAppId > 0 ? selectedAppId : (applications[0]?.id ?? 0)
    if (!targetAppId) {
      setError('请先在左侧组织树中创建或选择一个应用')
      return
    }
    try {
      const result = await issueCredential({
        tenant_id: activeTenantId,
        application_id: targetAppId,
        name: cName.trim(),
        // 有效期留空表示永不过期。
        expires_at: cExpiresAt ? new Date(cExpiresAt).toISOString() : undefined,
      })
      setIssuedKey(result.plaintext_key)
      setMessage(`凭证「${result.credential?.name ?? cName.trim()}」已签发`)
      setCName('')
      setCExpiresAt('')
      setCredentials(await fetchCredentials(activeTenantId))
    } catch (err) {
      setError((err as Error).message)
    }
  }

  /**
   * handleRevokeCredential 吊销凭证。
   *
   * 参数说明：
   *   - cred: [Credential] 目标凭证
   */
  function handleRevokeCredential(cred: Credential) {
    confirmBox.confirm(
      '吊销凭证',
      `确认吊销凭证「${cred.name}」？吊销后立即失效，业务方将无法继续调用。`,
      async () => {
        await revokeCredential(cred.id)
        setMessage(`凭证「${cred.name}」已吊销`)
        setCredentials(await fetchCredentials(activeTenantId))
      },
    )
  }

  // 层级中文名。
  const kindLabel: Record<NodeKind, string> = {
    department: '部门',
    project: '项目',
    application: '应用',
  }

  /**
   * canWriteOrg 判断能否写指定层级的组织节点。
   */
  function canWriteOrg(kind: NodeKind): boolean {
    switch (kind) {
      case 'department':
        return canWriteDepartment
      case 'project':
        return canWriteProject
      default:
        return canWriteApplication
    }
  }

  if (loading && tenants.length === 0) {
    return <div className="empty">加载中…</div>
  }

  if (!activeTenantId) {
    return (
      <div>
        <h1 className="page-title">组织与接入</h1>
        {isPlatformAdmin && isInPlatformView ? (
          // 平台运营视图本身不含企业组织数据——这是设计而非故障。
          // WHY 给一键切换按钮：原来只写一句「请点击顶栏切换」，
          // 让用户自己在顶栏里找那个分段控件，找到的成本很高。
          // 生活化比喻：与其让人自己找开关，不如直接把开关递过去。
          <div className="empty-panel">
            <div className="empty-panel-title">这里看不到组织数据</div>
            <div className="empty-panel-desc">
              「组织与接入」是按企业视角组织的页面。
              切到「企业工作台」视图并选择一家企业，就能看到它的部门、成员与密钥。
            </div>
            <button
              type="button"
              className="btn primary"
              onClick={switchToTenantView}
            >
              切到企业工作台 →
            </button>
          </div>
        ) : (
          <div className="empty-panel">
            <div className="empty-panel-title">你的账号还没归属任何企业</div>
            <div className="empty-panel-desc">
              组织、成员与访问密钥都挂在企业名下。
              请联系管理员把你加进某家企业，之后这页就能用了。
            </div>
          </div>
        )}
      </div>
    )
  }

  return (
    <div>
      <h1 className="page-title">组织与接入</h1>
      <p className="page-desc">
        部门、项目、成员和密钥，都在这里建。
      </p>

      {error && <div className="alert error">{error}</div>}
      {message && <div className="alert success">{message}</div>}
      {issuedKey && (
        <div className="alert success">
          <div style={{ marginBottom: 6 }}>
            <strong>明文密钥（仅此一次可见，请立即保存）：</strong>
          </div>
          <code className="mono" style={{ wordBreak: 'break-all' }}>
            {issuedKey}
          </code>
        </div>
      )}

      <div className="workspace-grid">
        {/* ===== 左栏：组织树 ===== */}
        <div className="card">
          <div className="card-title">组织结构（{nodes.length}）</div>

          {canWriteDepartment || canWriteProject || canWriteApplication ? (
            <form className="stack-form" onSubmit={handleCreateOrg}>
              <div className="inline-form">
                <div className="field">
                  <label htmlFor="ws-kind">新建层级</label>
                  <select
                    id="ws-kind"
                    value={newKind}
                    onChange={(e) => {
                      setNewKind(e.target.value as NodeKind)
                      setParentKey('')
                    }}
                  >
                    <option value="department">部门</option>
                    <option value="project">项目</option>
                    <option value="application">应用</option>
                  </select>
                </div>
                <div className="field">
                  <label htmlFor="ws-parent">
                    上级{newKind === 'application' ? '（必选项目）' : '（可留空直属企业）'}
                  </label>
                  <select
                    id="ws-parent"
                    value={parentKey}
                    onChange={(e) => setParentKey(e.target.value)}
                  >
                    <option value="">
                      {newKind === 'application' ? '请选择项目' : '直属企业'}
                    </option>
                    {parentCandidates.map((n) => (
                      <option key={nodeKey(n.kind, n.id)} value={nodeKey(n.kind, n.id)}>
                        {n.name}（{n.slug}）
                      </option>
                    ))}
                  </select>
                </div>
              </div>
              <div className="inline-form">
                <div className="field">
                  <label htmlFor="ws-slug">短名（唯一）</label>
                  <input
                    id="ws-slug"
                    value={slug}
                    onChange={(e) => setSlug(e.target.value)}
                    placeholder="platform-team"
                    required
                  />
                </div>
                <div className="field">
                  <label htmlFor="ws-name">名称</label>
                  <input
                    id="ws-name"
                    value={name}
                    onChange={(e) => setName(e.target.value)}
                    placeholder="平台研发部"
                    required
                  />
                </div>
                {newKind !== 'department' && (
                  <div className="field">
                    <label htmlFor="ws-desc">描述（可选）</label>
                    <input
                      id="ws-desc"
                      value={description}
                      onChange={(e) => setDescription(e.target.value)}
                      placeholder="说明"
                    />
                  </div>
                )}
                <button
                  className="btn primary"
                  type="submit"
                  disabled={!canWriteOrg(newKind)}
                >
                  创建{kindLabel[newKind]}
                </button>
              </div>
              {!canWriteOrg(newKind) && (
                <div className="stat-hint">
                  当前账号没有「{kindLabel[newKind]}」的写权限。
                </div>
              )}
            </form>
          ) : (
            <div className="stat-hint" style={{ marginBottom: 10 }}>
              当前账号没有组织写权限，仅可查看。
            </div>
          )}

          <div className="org-tree" style={{ marginTop: 12 }}>
            {nodes.length === 0 ? (
              <div className="empty">
                这家企业还没有部门、项目和应用。用上方表单先建一个部门，
                再在它下面建项目和应用。
              </div>
            ) : (
              nodes.map((n) => {
                const key = nodeKey(n.kind, n.id)
                const isActive = key === selectedKey
                return (
                  <div
                    key={key}
                    className={isActive ? 'org-node active' : 'org-node'}
                    style={{ paddingLeft: n.depth * 18 }}
                    onClick={() => setSelectedKey(isActive ? '' : key)}
                    role="button"
                    tabIndex={0}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter' || e.key === ' ') {
                        setSelectedKey(isActive ? '' : key)
                      }
                    }}
                  >
                    <span className="org-node-kind">{kindLabel[n.kind]}</span>
                    <span className="org-node-name">{n.name}</span>
                    <span className="org-node-slug mono">{n.slug}</span>
                    {canWriteOrg(n.kind) && (
                      <button
                        className="btn danger sm"
                        type="button"
                        onClick={(e) => {
                          // 阻断冒泡：点删除不能触发节点的选中切换。
                          e.stopPropagation()
                          handleDeleteOrg(n.kind, n.id, n.name)
                        }}
                      >
                        删除
                      </button>
                    )}
                  </div>
                )
              })
            )}
          </div>
          {selectedNode && (
            <div className="stat-hint" style={{ marginTop: 8 }}>
              已选中{kindLabel[selectedNode.kind]}「{selectedNode.name}」
              （ID {selectedNode.id}）——右侧凭证列表已按此过滤。
            </div>
          )}
        </div>

        {/* ===== 右栏：成员 + 凭证 ===== */}
        <div className="stack">
          <div className="card">
            <div className="card-title">成员名单（{members.length}）</div>
            {canWriteMember ? (
              <form className="inline-form" onSubmit={handleAddMember}>
                <div className="field">
                  <label htmlFor="m-username">用户名</label>
                  <input
                    id="m-username"
                    value={mUsername}
                    onChange={(e) => setMUsername(e.target.value)}
                    placeholder="zhangsan"
                    required
                  />
                </div>
                <div className="field">
                  <label htmlFor="m-display">显示名</label>
                  <input
                    id="m-display"
                    value={mDisplayName}
                    onChange={(e) => setMDisplayName(e.target.value)}
                    placeholder="张三"
                  />
                </div>
                <div className="field">
                  <label htmlFor="m-password">初始密码</label>
                  <input
                    id="m-password"
                    type="password"
                    value={mPassword}
                    onChange={(e) => setMPassword(e.target.value)}
                    placeholder="新用户必填"
                  />
                </div>
                <div className="field">
                  <label htmlFor="m-role">角色</label>
                  <select
                    id="m-role"
                    value={mRole}
                    onChange={(e) => setMRole(e.target.value)}
                  >
                    {roles.map((r) => (
                      <option key={r.slug} value={r.slug}>
                        {r.name}（{r.slug}）
                      </option>
                    ))}
                  </select>
                </div>
                <button className="btn primary" type="submit">
                  添加成员
                </button>
              </form>
            ) : (
              <div className="stat-hint">
                当前账号没有成员写权限，无法添加或移除成员。
              </div>
            )}
            <div className="stat-hint" style={{ marginTop: 8, marginBottom: 10 }}>
              用户不存在时会自动创建（需初始密码）；已存在则直接绑定角色。
            </div>
            {members.length === 0 ? (
              <div className="empty">
                这家企业还没有成员。用上方表单把人加进来并给他一个角色；
                如果确定有人却看不到，多半是你的账号没有查看成员的权限。
              </div>
            ) : (
              <div className="table-wrap">
                <table>
                  <thead>
                    <tr>
                      <th>用户名</th>
                      <th>角色</th>
                      <th>加入时间</th>
                      {canWriteMember && <th>操作</th>}
                    </tr>
                  </thead>
                  <tbody>
                    {members.map((m) => (
                      <tr key={m.id}>
                        <td>{m.username}</td>
                        <td>
                          <span className="tag info">{m.role_slug}</span>
                        </td>
                        <td>{formatTime(m.created_at)}</td>
                        {canWriteMember && (
                          <td>
                            <button
                              className="btn sm"
                              onClick={() => handleRemoveMember(m)}
                            >
                              移除
                            </button>
                          </td>
                        )}
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>

          <div className="card">
            <div className="card-title">
              访问密钥（{visibleCredentials.length}
              {selectedAppId > 0 && ' · 按选中应用过滤'}）
            </div>
            {canWriteCredential ? (
              <form className="inline-form" onSubmit={handleIssueCredential}>
                <div className="field">
                  <label htmlFor="c-app">
                    所属应用{selectedAppId > 0 ? '（已锁定选中应用）' : ''}
                  </label>
                  <input
                    id="c-app"
                    value={
                      selectedAppId > 0
                        ? (applicationNameById.get(selectedAppId) ??
                          `#${selectedAppId}`)
                        : selectedKey === ''
                          ? '未选中应用时签发到第一个应用'
                          : '请选择应用节点'
                    }
                    readOnly
                    disabled
                  />
                </div>
                <div className="field">
                  <label htmlFor="c-name">凭证名称</label>
                  <input
                    id="c-name"
                    value={cName}
                    onChange={(e) => setCName(e.target.value)}
                    placeholder="如：生产环境接入"
                    required
                  />
                </div>
                <div className="field">
                  <label htmlFor="c-expires">有效期（可选）</label>
                  <input
                    id="c-expires"
                    type="datetime-local"
                    value={cExpiresAt}
                    onChange={(e) => setCExpiresAt(e.target.value)}
                  />
                </div>
                <button
                  className="btn primary"
                  type="submit"
                  disabled={selectedKey !== '' && selectedAppId === 0}
                >
                  签发凭证
                </button>
              </form>
            ) : (
              <div className="stat-hint">
                当前账号没有凭证写权限，无法签发或吊销凭证。
              </div>
            )}
            <div className="stat-hint" style={{ marginTop: 8, marginBottom: 10 }}>
              明文密钥仅在签发时展示一次，丢失后只能吊销重发。
            </div>
            {visibleCredentials.length === 0 ? (
              <div className="empty">
                {selectedAppId > 0
                  ? '这个应用下还没有密钥。用上方表单签发一个，业务方拿它就能调模型了。'
                  : '这家企业还没有任何密钥。先在左边建好应用，再回来给应用签发密钥。'}
              </div>
            ) : (
              <div className="table-wrap">
                <table>
                  <thead>
                    <tr>
                      <th>名称</th>
                      <th>密钥前缀</th>
                      <th>应用</th>
                      <th>状态</th>
                      <th>有效期</th>
                      <th>最近使用</th>
                      {canWriteCredential && <th>操作</th>}
                    </tr>
                  </thead>
                  <tbody>
                    {visibleCredentials.map((c) => (
                      <tr key={c.id}>
                        <td>{c.name}</td>
                        <td className="mono">{c.key_prefix}…</td>
                        <td>
                          {applicationNameById.get(c.application_id) ??
                            `#${c.application_id}`}
                        </td>
                        <td>
                          <span className={credentialStatusTagClass(c.status)}>
                            {credentialStatusText(c.status)}
                          </span>
                        </td>
                        <td>
                          {c.expires_at ? formatTime(c.expires_at) : '永久有效'}
                        </td>
                        <td>{formatTime(c.last_used_at)}</td>
                        {canWriteCredential && (
                          <td>
                            {c.status === 'active' && (
                              <button
                                className="btn sm"
                                onClick={() => handleRevokeCredential(c)}
                              >
                                吊销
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
        </div>
      </div>

      <ConfirmDialog state={confirmBox} />
    </div>
  )
}
