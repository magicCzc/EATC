/**
 * 导航配置（P1 双视图结构）：MainLayout 侧栏与 CommandPalette 共用。
 *
 * 设计说明（IA 重组结论）：
 *   - 旧版 16 页按数据库表组织导航，页面多而杂；
 *     新版按「角色任务」收敛为 8 页，分两个视图：
 *     ① 企业工作台视图：租户管理员日常工作的 5 页；
 *     ② 平台运营视图：平台管理员运维的 3 页。
 *   - 平台管理员默认看平台视图，可切换到企业视图（选一家企业代入）；
 *     租户管理员永远只见企业视图。
 *   - 单一数据源原则：导航结构、权限码、图标只在这里定义一次。
 */

/** NavEntry 是一条导航项定义。 */
export interface NavEntry {
  /** path 是路由路径。 */
  path: string
  /** label 是显示名。 */
  label: string
  /** icon 是图标名（见 NAV_ICONS 的 key）。 */
  icon: string
  /** perm 是所需权限码，为空表示所有登录用户可见。 */
  perm?: string
  /**
   * desc 是导航项的一句话说明：侧栏悬浮提示与命令面板副标题共用，
   * 让「这页是干什么的」在跳转前就可见。
   */
  desc?: string
}

/** NavGroup 是一组导航。 */
export interface NavGroup {
  /** title 是分组标题。 */
  title: string
  /** items 是组内导航项。 */
  items: NavEntry[]
}

/** NAV_ICONS 是图标表：16px 内联 SVG path，避免引入图标库。 */
export const NAV_ICONS: Record<string, string> = {
  dashboard:
    'M8 1a7 7 0 1 0 0 14A7 7 0 0 0 8 1zm0 2a5 5 0 0 1 4.9 4H9.66L8 4.5 6.34 7H3.1A5 5 0 0 1 8 3zm0 10a5 5 0 0 1-4.9-4h3.24L8 11.5 9.66 9h3.24A5 5 0 0 1 8 13z',
  usage:
    'M2 13h12v1.5H2V13zm1-4h2v3H3V9zm3.5-3h2v6h-2V6zm3.5 1.5h2V12h-2V7.5zM12 3h2v9h-2V3z',
  cost: 'M8 1a7 7 0 1 0 0 14A7 7 0 0 0 8 1zm0 2.2a4.8 4.8 0 1 1 0 9.6 4.8 4.8 0 0 1 0-9.6zM7.3 4.5h1.4v1c.9.15 1.6.7 1.6 1.6h-1.3c0-.4-.4-.6-1-.6s-1 .2-1 .6c0 .5.6.6 1.3.8 1 .2 2.2.5 2.2 1.8 0 .9-.7 1.4-1.8 1.6v1H7.3v-1c-1-.2-1.7-.8-1.7-1.7h1.3c0 .5.5.7 1.1.7.7 0 1.1-.2 1.1-.6 0-.5-.7-.6-1.4-.8-1-.2-2.1-.5-2.1-1.7 0-.9.7-1.4 1.7-1.6v-1z',
  requests:
    'M3 2h10a1 1 0 0 1 1 1v10a1 1 0 0 1-1 1H3a1 1 0 0 1-1-1V3a1 1 0 0 1 1-1zm1 3v1.5h8V5H4zm0 3v1.5h8V8H4zm0 3v1.5h5.5V11H4z',
  org: 'M8 1l6 3v2L8 9 2 6V4l6-3zm-6 7l6 3 6-3v2L8 13 2 10V8z',
  policy: 'M3 1h10v3l-4 4 4 4v3H3v-3l4-4-4-4V1z',
  model:
    'M4 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2zm1.5 4a1.5 1.5 0 1 0 0 3 1.5 1.5 0 0 0 0-3zm5 0a1.5 1.5 0 1 0 0 3 1.5 1.5 0 0 0 0-3z',
  audit:
    'M4 1h6l3 3v11H4a1 1 0 0 1-1-1V2a1 1 0 0 1 1-1zm5.5 1.5V5H12L9.5 2.5zM5.5 8h5v1.2h-5V8zm0 3h5v1.2h-5V11z',
  key: 'M10.5 1a4.5 4.5 0 0 0-4.36 5.6L1 11.7V14h2.3l1-1v-1.5h1.5V10h1.5l1.2-1.2A4.5 4.5 0 1 0 10.5 1zm1.25 4.5a1.25 1.25 0 1 1 0-2.5 1.25 1.25 0 0 1 0 2.5z',
  alert:
    'M8 1.5a4 4 0 0 0-4 4v3l-1.5 2.5v1h11v-1L12 8.5v-3a4 4 0 0 0-4-4zM6.5 13a1.5 1.5 0 0 0 3 0h-3z',
  supply:
    'M2 4h5v2H2V4zm7 0h5v2H9V4zM2 7h5v2H2V7zm7 0h5v2H9V7zm-7 3h5v2H2v-2zm7 0h5v2H9v-2z',
  bill: 'M4 1h8a1 1 0 0 1 1 1v12l-2.5-1.5L8 14l-2.5-1.5L3 14V2a1 1 0 0 1 1-1zm1 3v1.2h6V4H5zm0 3v1.2h6V7H5zm0 3v1.2h4V10H5z',
  insight:
    'M8 1a7 7 0 1 0 0 14A7 7 0 0 0 8 1zm.9 3v3.3l2.4 1.4-.8 1.3-3.2-1.9V4h1.6zM4.6 8.2l1.4.5-.6 1.4-1.4-.5.6-1.4zm6.4 4.1l1.4-.5.6 1.4-1.4.5-.6-1.4z',
  config:
    'M6.5 1.5h3l.3 1.6c.4.15.8.35 1.1.6l1.5-.7 1.5 2.6-1.2 1.1c.05.4.05.8 0 1.2l1.2 1.1-1.5 2.6-1.5-.7c-.3.25-.7.45-1.1.6l-.3 1.6h-3l-.3-1.6c-.4-.15-.8-.35-1.1-.6l-1.5.7-1.5-2.6L3.3 7.9c-.05-.4-.05-.8 0-1.2L2.1 5.6l1.5-2.6 1.5.7c.3-.25.7-.45 1.1-.6l.3-1.6zM8 5.5a2.5 2.5 0 1 0 0 5 2.5 2.5 0 0 0 0-5z',
  agent:
    'M8 1a3 3 0 0 1 3 3v.6A2.4 2.4 0 0 1 12 6.8V9h.5a1.5 1.5 0 0 1 1.5 1.5v2A1.5 1.5 0 0 1 12.5 14h-9A1.5 1.5 0 0 1 2 12.5v-2A1.5 1.5 0 0 1 3.5 9H4V6.8A2.4 2.4 0 0 1 5 4.6V4a3 3 0 0 1 3-3zm0 1.6A1.4 1.4 0 0 0 6.6 4v.6c0 .4-.15.78-.4 1.08L6 5.9V9h4V5.9l-.2-.22A1.8 1.8 0 0 1 9.4 4.6V4A1.4 1.4 0 0 0 8 2.6z',
}

/**
 * TENANT_NAV_GROUPS 是企业工作台视图的导航。
 *
 * 说明：
 *   - 面向租户管理员的日常工作流：看板 → 用量成本 → 组织接入 → 策略额度 → 审计。
 *   - 旧版「用量分析 / 成本明细 / 调用流水」3 页合并为「用量与成本」1 页
 *     （聚合在上、流水同页切换）；「组织架构 / 成员管理 / 访问凭证」合并为
 *     「组织与接入」；「访问策略 / 额度预算」合并为「策略与额度」。
 *
 * 命名原则（对标 New API 等中转站控制台）：
 *   - 不用「XX中心」这种机构化后缀——「中心」不告诉用户能干什么，
 *     「配置中心」不如「配置发布」直观，「告警中心」不如「预算告警」直观。
 *   - 名字用用户会脱口而出的词：模型、密钥、用量、成本、策略、额度、审计。
 *   - 每个页面配一句「能干什么」的说明，悬停即可见。
 */
export const TENANT_NAV_GROUPS: NavGroup[] = [
  {
    title: '概览',
    items: [
      {
        path: '/',
        label: '概览看板',
        icon: 'dashboard',
        desc: '一眼看清本企业的用量、成本与异常',
      },
      {
        path: '/analytics',
        label: '效率分析',
        icon: 'insight',
        perm: 'usage:read',
        desc: '缓存省了多少、错在哪、哪个模型最慢',
      },
    ],
  },
  {
    title: '用量与费用',
    items: [
      {
        path: '/usage-cost',
        label: '用量与成本',
        icon: 'usage',
        perm: 'usage:read',
        desc: '花了多少 Token、多少钱，每次调用明细可查',
      },
    ],
  },
  {
    title: '组织与接入',
    items: [
      {
        path: '/workspace',
        label: '组织与接入',
        icon: 'org',
        perm: 'org:department:read',
        desc: '部门、项目、成员与访问密钥',
      },
    ],
  },
  {
    title: '管控策略',
    items: [
      {
        path: '/policy-budget',
        label: '访问策略与额度',
        icon: 'policy',
        perm: 'policy:read',
        desc: '谁能用哪些模型、每月最多花多少',
      },
      {
        path: '/agent-governance',
        label: '智能体管理',
        icon: 'agent',
        perm: 'agent:read',
        desc: '登记智能体、看它做了什么、必要时停用',
      },
    ],
  },
  {
    title: '运维与审计',
    items: [
      {
        path: '/config-center',
        label: '配置发布',
        icon: 'config',
        perm: 'config:read',
        desc: '改配置出新版本，发布后自动下发到网关',
      },
      {
        path: '/alerts',
        label: '预算告警',
        icon: 'alert',
        perm: 'alert:read',
        desc: '用量快超预算时提前收到提醒',
      },
      {
        path: '/audit',
        label: '操作审计',
        icon: 'audit',
        perm: 'audit:read',
        desc: '谁在什么时候改了什么，全部留痕',
      },
    ],
  },
]

/**
 * PLATFORM_NAV_GROUPS 是平台运营视图的导航。
 *
 * 说明：
 *   - 面向平台管理员：供给侧（模型/价格/组件）+ 财务侧（对账）+ 全局审计。
 *   - 平台管理员也能切到企业工作台视图（顶栏切换器），此时走 TENANT_NAV_GROUPS。
 */
export const PLATFORM_NAV_GROUPS: NavGroup[] = [
  {
    title: '概览',
    items: [
      {
        path: '/',
        label: '概览看板',
        icon: 'dashboard',
        desc: '全平台流量、成本与资源的运行视图',
      },
      {
        path: '/analytics',
        label: '效率分析',
        icon: 'insight',
        perm: 'usage:read',
        desc: '全平台缓存收益、错误根因与模型健康度',
      },
    ],
  },
  {
    title: '供给管理',
    items: [
      {
        path: '/supply',
        label: '模型与渠道',
        icon: 'supply',
        perm: 'model:read',
        desc: '接入哪些模型、怎么定价、贵不贵',
      },
      {
        path: '/tenants',
        label: '企业列表',
        icon: 'org',
        perm: 'org:tenant:read',
        desc: '平台上有哪些企业，各自状态如何',
      },
      {
        path: '/config-center',
        label: '配置发布',
        icon: 'config',
        perm: 'config:read',
        desc: '配置版本、发布下发与变更留痕',
      },
      {
        path: '/agent-governance',
        label: '智能体管理',
        icon: 'agent',
        perm: 'agent:read',
        desc: '全平台智能体注册表、行为审计与禁用熔断',
      },
    ],
  },
  {
    title: '财务与审计',
    items: [
      {
        path: '/reconciliation',
        label: '成本对账',
        icon: 'bill',
        perm: 'cost:reconcile:read',
        desc: '上游账单导入与成本对账',
      },
      {
        path: '/audit',
        label: '操作审计',
        icon: 'audit',
        perm: 'audit:read',
        desc: '全平台管理动作留痕',
      },
    ],
  },
]

/**
 * visibleNavGroups 按当前视图返回导航：权限码与视图身份双重校验。
 *
 * 参数说明：
 *   - hasPermission: [(code: string) => boolean] 权限判定函数
 *   - isPlatformAdmin: [boolean] 是否平台管理员（持有 system:admin）
 *   - platformView: [boolean] 平台管理员是否处于平台运营视图
 *
 * 返回说明：
 *   - [NavGroup[]] 当前视图的导航（逐项做权限过滤）
 *
 * 说明：
 *   - 租户主体（isPlatformAdmin=false）强制企业视图；
 *   - 平台管理员切企业视图时同样逐项过权限（企业页权限码平台管理员不一定持有，
 *     例如 component:write 不等于 org:credential:write）。
 */
export function visibleNavGroups(
  hasPermission: (code: string) => boolean,
  isPlatformAdmin: boolean,
  platformView: boolean,
): NavGroup[] {
  // 租户主体（非平台管理员）强制企业视图，忽略传入的 platformView。
  const usePlatform = isPlatformAdmin && platformView
  const groups = usePlatform ? PLATFORM_NAV_GROUPS : TENANT_NAV_GROUPS
  return groups.map((group) => ({
    ...group,
    items: group.items.filter(
      (item) => !item.perm || hasPermission(item.perm),
    ),
  })).filter((group) => group.items.length > 0)
}

/** ALL_NAV_ITEMS 是两个视图导航的并集（ pageTitleFor 与命令面板用）。 */
const ALL_NAV_ITEMS: NavEntry[] = [
  ...TENANT_NAV_GROUPS,
  ...PLATFORM_NAV_GROUPS,
].flatMap((g) => g.items)

/**
 * pageTitleFor 根据路径取页面标题：精确匹配优先，其次前缀匹配。
 *
 * 参数说明：
 *   - pathname: [string] 当前路由路径
 *
 * 返回说明：
 *   - [string] 页面标题，未匹配时返回「控制台」
 */
export function pageTitleFor(pathname: string): string {
  const current = ALL_NAV_ITEMS.find(
    (item) =>
      item.path === pathname ||
      (item.path !== '/' && pathname.startsWith(item.path)),
  )
  return current?.label ?? '控制台'
}
