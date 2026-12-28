# EATC 企业级 AI 流量网关 —— 架构技术评审文档

> 文档类型：架构评审（Architecture Review）
> 评审对象：EATC（Enterprise AI Traffic Control）控制面 + 数据面网关
> 代码基线：本仓库 `magicCzc/EATC`，controlplane 版本 `0.1.0`
> 文档定位：面向大厂技术专家的架构分析底稿，全文结论均以代码实况取证为准，标注 `文件:行号` 供评审逐条核对
> 撰写日期：2026-12-25

---

## 目录

- [第一部分 项目概览](#第一部分-项目概览)
  - [1.1 业务背景](#11-业务背景)
  - [1.2 业务目标与核心价值定位](#12-业务目标与核心价值定位)
  - [1.3 当前发展阶段](#13-当前发展阶段)
- [第二部分 系统架构设计](#第二部分-系统架构设计)
  - [2.1 技术栈选型](#21-技术栈选型)
  - [2.2 部署拓扑与端到端链路](#22-部署拓扑与端到端链路)
  - [2.3 分层架构](#23-分层架构)
  - [2.4 模块划分清单](#24-模块划分清单)
  - [2.5 核心组件交互关系](#25-核心组件交互关系)
  - [2.6 数据面请求主链路](#26-数据面请求主链路)
  - [2.7 控制面契约与安全边界](#27-控制面契约与安全边界)
- [第三部分 前端专项设计](#第三部分-前端专项设计)
  - [3.1 前端技术体系](#31-前端技术体系)
  - [3.2 目录结构与分层](#32-目录结构与分层)
  - [3.3 核心模块设计](#33-核心模块设计)
  - [3.4 数据流方案](#34-数据流方案)
  - [3.5 状态管理策略](#35-状态管理策略)
  - [3.6 性能优化方案](#36-性能优化方案)
  - [3.7 工程化体系](#37-工程化体系)
  - [3.8 关键技术决策与权衡](#38-关键技术决策与权衡)
- [第四部分 设计考量与待优化方向](#第四部分-设计考量与待优化方向)
  - [4.1 架构设计考量](#41-架构设计考量)
  - [4.2 已解决的核心问题](#42-已解决的核心问题)
  - [4.3 现存技术痛点](#43-现存技术痛点)
  - [4.4 待优化方向与优先级建议](#44-待优化方向与优先级建议)
- [附录 A 取证索引](#附录-a-取证索引)

---

# 第一部分 项目概览

## 1.1 业务背景

EATC 服务于企业内多个业务线共用同一批大模型 API 供应商的场景。业务侧的现实约束有三个：

1. **供应商账号分散**：不同部门各自持有 OpenAI 兼容供应商的 API Key，密钥散落在代码仓库与个人电脑中，缺乏统一发放与吊销手段。
2. **成本不可见**：请求量、Token 消耗、金额归集散落在各上游账单系统中，无法按部门/项目/应用维度核算，技术团队拿不到"哪条业务线烧了多少钱"的答案。
3. **治理手段缺失**：无法按主体限制 Token 速率，无法在预算超支前预警，无法在某个应用出问题时快速熔断，也无法回答"谁在什么时候调用了哪个模型"。

EATC 的定位是把上述三件事收拢到一个控制点：**所有对模型供应商的调用必须经过 EATC 入口**，由 EATC 统一承担身份发放、流量整形、预算约束、成本归集与行为审计。

项目采用**自建而非采购**路线。README 明确记录了选型决策依据：

> "本项目是**自建** AI 网关，不是 Higress / LiteLLM / Portkey 的套壳或二次封装。理由是三者均不满足'本机源码运行、不用 Docker'的约束：Higress 基于 Envoy，Envoy 社区版已于 2023-08-31 终止 Windows 官方支持，standalone 模式依赖 Docker；LiteLLM / Portkey 是 Python 生态，与团队的 Go 技术栈错位。"

这条决策直接决定了后续所有的技术栈选择：Go 编写、自研数据面、控制面与前端全部自行实现，同时复用 New API 与 LiteLLM 作为**链路内的下游节点**而非架构核心。

## 1.2 业务目标与核心价值定位

### 1.2.1 核心目标

| 目标 | 落地机制 | 代码证据 |
| --- | --- | --- |
| 统一入口与密钥托管 | API 凭证签发/轮换/吊销，密钥哈希入库、明文仅展示一次 | `controlplane/internal/api/ingest.go:384,431,517`；`controlplane/internal/store/credential.go:18` |
| 流量治理 | 四级限流（实例级 RPM、租户级 TPM/RPM、额度桶、策略规则） | `gateway/internal/proxy/proxy.go:531-582`；`gateway/internal/tplimit/limiter.go:223-317` |
| 可靠性 | 多部署权重路由 + 故障降级 + 熔断 + 响应缓存 | `gateway/internal/proxy/proxy.go:584-703`；`gateway/internal/proxy/breaker.go:10-99` |
| 成本核算 | 三表落库 + 价格版本化 + 权重化预算 | `controlplane/internal/store/ingest.go:328-538`；`controlplane/internal/store/ingest.go:685-784` |
| 预算硬约束 | Redis 原子预占—结算—释放，Redis 不可用时 fail-close | `gateway/internal/quota/store.go:112-208`；`gateway/internal/quota/scripts.go` |
| 合规审计 | 21 类管理动作审计 + 智能体行为审计流水 | `controlplane/internal/api/manage.go:1020-1030`；`controlplane/migrations/0013_agent_governance.sql:71-89` |
| 身份统一 | 本地账号 + OIDC SSO（JIT 建号）+ RBAC 32 权限点 | `controlplane/internal/auth/rbac.go:8-99`；`controlplane/internal/sso/sso.go:260-339` |

### 1.2.2 价值定位

EATC 的价值不是"再做一个反向代理"，而是**把成本与合规从"事后查账单"变成"事中可控"**。具体体现为三个"前移"：

- **预算前移**：预算不是月末报表，而是 Redis 中的实时余额桶，超限直接拒绝请求（`gateway/internal/quota/store.go`）。
- **归因前移**：每一条请求在产生时就绑定 `tenant_id / subject_type / subject_id` 三元组，落库时即可按主体归集，不依赖事后 join 猜测（`controlplane/internal/store/ingest.go:328-381`）。
- **风险前移**：提示词注入检测、PII 脱敏、智能体禁用名单都在请求进入上游之前生效（`gateway/internal/proxy/proxy.go:454-500`）。

## 1.3 当前发展阶段

从代码实况判断，项目处于**功能闭环已完成、生产化尚未就绪**的阶段。判断依据如下：

### 1.3.1 已完成的能力

- **数据面**：22 步请求主链路全部落地，覆盖鉴权 → 智能体熔断 → 注入检测 → 响应缓存 → 两级限流 → 熔断 → 额度预占 → 转发降级 → 结算 → 遥测（`gateway/internal/proxy/proxy.go:304-798`）。
- **控制面**：92 条路由、13 个迁移文件、35 张表、21 类审计动作全部就位。
- **前端**：14 个功能页面、13 个 API 模块、32 权限点驱动的导航与操作级权限控制。
- **可观测性**：网关 16 个 Prometheus 指标 + 控制面指标 + 业务 recording rules + Grafana 看板（`gateway/internal/obsv/metrics.go`；`deploy/obsv-integration/prometheus-rules-eatc.yml`；`deploy/obsv-integration/grafana-dashboard-eatc-overview.json`）。
- **端到端链路**：6 个 PowerShell 验证脚本覆盖 chain / compat / controlplane / guard / quota / tenants（`tests/` 目录）。

### 1.3.2 尚未跨过的生产化门槛

评审时需重点关注以下事实，它们是"能跑"与"敢上生产"之间的距离：

| 门槛 | 现状（代码实证） | 风险 |
| --- | --- | --- |
| 密钥管理 | `auth.secret_key` 注释要求"生产必须由环境变量注入"，但**代码未实现任何 `os.Getenv` 覆盖**（`controlplane/internal/config/config.go:96`；全仓 `os.Getenv` 仅出现在 `main.go:428` 的 bootstrap 密码） | 明文开发密钥 `eatc-dev-secret-change-me` 可被直接带入生产 |
| 刷新令牌吊销 | 刷新时重新签发 access+refresh 一对，**旧 refresh 未作废**；无 jti、无黑名单、无存储表（`controlplane/internal/api/auth.go:234-249`） | 令牌泄露后 168 小时内无法止血 |
| SSO nonce | `verifyIDToken` 校验 `sub/iss/aud/exp/alg/签名`，**未校验 nonce**（`controlplane/internal/sso/sso.go:260-339`） | id_token 重放风险 |
| 租户边界一致性 | 4 个租户锁定变体中，`ingest.go:657-676` **先解析后校验**，与管理侧 `manage.go:888-915` 的硬边界不一致 | 租户主体传 `tenant_id=0` 可被放行 |
| 后台任务 | 全仓仅 1 个周期性任务（5 分钟预算告警评估），无对账调度、无用量聚合、无过期凭证清理（`controlplane/internal/alerter/alerter.go:25`） | 长期运行后数据膨胀与账单滞后 |
| 前端质量门禁 | 无 ESLint、无 Prettier、无单元测试、无 E2E、无 CI 流水线 | 回归全靠人工 |

---

# 第二部分 系统架构设计

## 2.1 技术栈选型

### 2.1.1 全栈选型表

| 层次 | 技术 | 版本 | 选型理由（代码实证） |
| --- | --- | --- | --- |
| 数据面网关 | Go | `go 1.25.1`（`gateway/go.mod:3`） | 与团队技术栈一致；单二进制、无运行时依赖，契合"本机源码运行、不用 Docker"约束 |
| 控制面 | Go | `go 1.25.1`（`controlplane/go.mod:3`） | 与网关同栈，共享 `internal/auth` 等设计模式 |
| HTTP 路由 | `net/http.ServeMux`（Go 1.22 方法路由） | 标准库 | `controlplane/internal/api/server.go:146-202`；`"GET /api/v1/..."` 方法内联，零第三方依赖 |
| 存储驱动 | pgx | — | `controlplane/internal/store`；支持 `ON CONFLICT` 原子 upsert，成本落库依赖此能力 |
| 数据库 | PostgreSQL | 16.4（`runtime/downloads/postgresql-16.4-win-x64.zip`） | 需要 JSONB、部分唯一索引、`date_trunc` 等能力支撑告警去重与预算聚合 |
| 缓存/额度 | Redis | 7.4.0（`runtime/redis/Redis-7.4.0-Windows-x64-msys2`） | Lua 脚本实现原子预占/结算；滑动窗口实现 TPM/RPM |
| 前端框架 | React | 18.3.1 | `controlplane/web/package.json` |
| 前端构建 | Vite | 5.4.9 | 产物 `dist/` 通过 `go:embed` 打进单一二进制（`controlplane/web/embed.go:20-21`） |
| 前端路由 | react-router-dom | 6.26.2 | 13 条路由（`controlplane/web/src/App.tsx`） |
| 前端语言 | TypeScript | 5.6.3 | `strict: true` 全量开启（`controlplane/web/tsconfig.json`） |
| 图表 | **无第三方库**，手写 SVG | — | `controlplane/web/src/components/Charts.tsx` |
| 指标 | Prometheus client_golang | — | 独立 `prometheus.Registry`（`gateway/internal/obsv/metrics.go:78-80`） |
| 链路内节点 | New API | `v1.0.0-rc.53` | `deploy/newapi/new-api-v1.0.0-rc.53.exe` |
| 链路内节点 | LiteLLM Proxy | `1.113.1` | `runtime/litellm-venv/Lib/site-packages/litellm-1.113.1.dist-info/METADATA` |

### 2.1.2 三处值得评审关注的关键取舍

**取舍一：HTTP 路由不用框架。**
控制面 92 条路由全部注册在标准库 `ServeMux` 上（`controlplane/internal/api/*.go`）。收益是零框架依赖、单一二进制体积可控；代价是没有路由分组、参数校验中间件、OpenAPI 自动生成，权限绑定必须靠每个 handler 显式调用 `guard(...)`，漏写即失去保护——这是真实的评审风险点（详见 4.3.3）。

**取舍二：图表零第三方依赖。**
`Charts.tsx` 手写 SVG 绘制折线图、柱状图、环形图、迷你走势图。收益是产物可控（`dist/assets/index-ZO6pKewk.js` 仅 305 KB，无图表库依赖）、风格完全可控、无版本升级风险；代价是缺少交互式 tooltip/缩放等高级能力，且图表代码需自行维护。

**取舍三：前端与后端由同一 Go 进程提供。**
`//go:embed all:dist`（`controlplane/web/embed.go:20-21`）将前端产物嵌入控制面二进制，启动时 `fs.Sub(web.DistFS, "dist")` 挂载（`controlplane/cmd/controlplane/main.go:272-278`）。收益是部署单元只有一个二进制、版本天然对齐、无跨域问题；代价是前后端耦合发布，且 SPA 回落与 API 404 的边界需要显式处理（详见 2.7.4）。

## 2.2 部署拓扑与端到端链路

### 2.2.1 进程拓扑

```
                      ┌──────────────────────────────────────────┐
                      │  控制面 controlplane.exe  (127.0.0.1:8081) │
                      │  ├─ 管理 API  /api/v1/*                  │
                      │  ├─ 数据面下发 /api/v1/dataplane/*        │
                      │  ├─ 摄取入口 /api/v1/ingest/events       │
                      │  ├─ 前端 SPA（go:embed dist/）           │
                      │  └─ /metrics                            │
                      └───┬──────────────┬───────────────┬───────┘
             go:embed    │              │ pgx           │ service token
                          │              ▼               │
                          │      ┌──────────────┐        │
                          │      │ PostgreSQL16 │        │
                          │      │  35 张表    │        │
                          │      └──────────────┘        │
                          │                              ▼
                          │                   ┌─────────────────────┐
                          │                   │ gateway.exe         │
                          └────规则/凭证目录───▶│ (127.0.0.1:18080)   │
                              (轮询 5s)        │ ├─ authn 鉴权       │
                                               │ ├─ agentguard 熔断  │
                                               │ ├─ guardrails 护栏  │
                                               │ ├─ respcache 缓存   │
                                               │ ├─ tplimit 限流     │
                                               │ ├─ quota 额度       │
                                               │ ├─ routing 路由     │
                                               │ ├─ proxy 转发       │
                                               │ └─ telemetry 上报   │
                                               └────┬─────────┬──────┘
                                                    │         │
                                    ┌───────────────┘         └──────────────┐
                                    ▼                                        ▼
                          ┌──────────────────┐                    ┌──────────────────┐
                          │ New API :3000    │                    │ Redis 7.4        │
                          │ v1.0.0-rc.53     │                    │ 额度桶/限流/缓存 │
                          └────────┬─────────┘                    └──────────────────┘
                                   ▼
                          ┌──────────────────┐
                          │ LiteLLM :4000    │ ──▶ 模型供应商
                          │ Proxy 1.113.1    │
                          └──────────────────┘
```

### 2.2.2 端口与组件职责

| 端口 | 组件 | 职责 |
| --- | --- | --- |
| 18080 | `gateway.exe` | 数据面入口，所有模型调用必经 |
| 8081 | `controlplane.exe` | 控制面：管理 API、规则下发、数据摄取、前端托管 |
| 3000 | New API v1.0.0-rc.53 | 链路内上游聚合节点 |
| 4000 | LiteLLM Proxy 1.113.1 | 链路内协议转换与多供应商路由 |
| 5432 | PostgreSQL 16.4 | 元数据、用量、成本、审计 |
| 6379 | Redis 7.4.0 | 额度原子桶、限流窗口、响应缓存 |

### 2.2.3 数据流的三条主路径

**路径 A：管理配置下发（控制面 → 网关）**
控制面写库 → 网关每 5 秒轮询 `/api/v1/dataplane/policy-rules`（`gateway/internal/tplimit/source.go:60-141`）→ 全量 `ApplyRules` 原子替换快照（`gateway/internal/tplimit/limiter.go:88-118`）。轮询失败**保留旧快照**，不降级为空规则集——这是有意的可用性设计。

**路径 B：用量上报（网关 → 控制面 → 库）**
网关 `telemetry` 异步批量 POST `/api/v1/ingest/events`（`gateway/internal/telemetry/reporter.go:306`）→ 控制面按 `request_id / attempt_id` 幂等落 `request_events / usage_records / cost_records` 三表（`controlplane/internal/store/ingest.go:128-196`）。

**路径 C：请求转发（客户端 → 网关 → 上游）**
见 2.6 节 22 步主链路。

## 2.3 分层架构

### 2.3.1 控制面分层

```
┌─────────────────────────────────────────────────────────────┐
│ 接入层  internal/api                                         │
│  server.go 路由装配 │ middleware.go 认证/权限/租户            │
│  response.go 统一响应 │ static.go SPA 回落                   │
│  各业务 handler: manage/org/agents/catalog/component/       │
│                   configcenter/alert/analytics/reconciliation│
│                   ingest/dataplane/sso/auth                  │
├─────────────────────────────────────────────────────────────┤
│ 领域服务层  internal/auth  internal/sso  internal/alerter    │
│  TokenManager/RBAC │ OIDC 客户端 │ 预算告警评估              │
├─────────────────────────────────────────────────────────────┤
│ 存储层  internal/store                                        │
│  migrate.go 迁移执行器 │ ingest.go 摄取/成本 │ users.go 权限  │
│  policy.go 审计 │ alert.go 告警 │ credential.go 凭证          │
├─────────────────────────────────────────────────────────────┤
│ 基础设施层  internal/config │ pgx 连接池 │ Prometheus        │
└─────────────────────────────────────────────────────────────┘
```

**调用链示例**（以"列出成本记录"为例）：

```
HTTP GET /api/v1/cost/records
  → server.go:1055  路由注册 guard(PermCostRead, handler)
  → middleware.go:64   authenticate()      解析 Bearer JWT → Principal
  → middleware.go:113  requirePermission() 校验权限码
  → manage.go:888      resolveQueryTenant() 锁定目标租户
  → manage.go handler  → store.ListCostRecords() → pgx
  → response.go:77     writeOK()  {code:0, message:"success", data, request_id}
```

### 2.3.2 数据面分层

```
┌─────────────────────────────────────────────────────────────┐
│ 代理层  internal/proxy                                        │
│  proxy.go 主链路 │ route.go 路由 │ attempt.go 上游尝试         │
│  usage.go 用量解析 │ quota_guard.go │ limiter.go              │
│  breaker.go 熔断 │ cache_guard.go │ injection_guard.go        │
│  requestid.go │ openai_error.go                              │
├─────────────────────────────────────────────────────────────┤
│ 治理层  internal/guardrails(护栏) internal/agentguard(智能体) │
│         internal/tplimit(限流) internal/quota(额度)            │
│         internal/routing(路由) internal/respcache(缓存)       │
├─────────────────────────────────────────────────────────────┤
│ 支撑层  internal/authn(鉴权) internal/trace(链路)              │
│         internal/telemetry(遥测) internal/obsv(指标)           │
├─────────────────────────────────────────────────────────────┤
│ 基础设施层  internal/redisx │ internal/config                  │
└─────────────────────────────────────────────────────────────┘
```

## 2.4 模块划分清单

### 2.4.1 数据面（gateway/internal）

| 包 | 核心文件 | 职责 |
| --- | --- | --- |
| `proxy` | `proxy.go:304-798` | 22 步请求主链路编排 |
| `proxy` | `breaker.go:10-99` | 按上游维度的连续失败熔断器 |
| `proxy` | `cache_guard.go:105-218` | 缓存查询与回填编排 |
| `tplimit` | `limiter.go:88-118` | 规则快照原子替换（`atomic.Pointer`） |
| `tplimit` | `limiter.go:223-317` | TPM/RPM 滑动窗口准入 |
| `tplimit` | `source.go:60-141` | 控制面规则轮询拉取（5 秒） |
| `quota` | `store.go:112-208` | Redis 原子预占 |
| `quota` | `scripts.go` | 7 个 Lua 脚本（单桶 + 链路桶各 reserve/settle/release/reclaim） |
| `routing` | `routing.go` | 多部署权重路由与 Fallback |
| `guardrails` | `guardrails.go` / `pii_patterns.go` / `injection.go` | PII 脱敏、提示词注入检测 |
| `respcache` | `respcache.go:135-293` | 响应缓存键构造与可缓存判定 |
| `agentguard` | `agentguard.go` | 禁用智能体名单熔断 |
| `telemetry` | `reporter.go:245-752` | 批量上报 + 本地 spool 兜底 |
| `obsv` | `metrics.go` | 16 个 Prometheus 指标 |
| `authn` | `authn.go` | 入口凭证鉴权 |
| `trace` | `trace.go` | W3C Trace Context 透传 |
| `redisx` | `client.go` / `key.go` / `script.go` | Redis 客户端与键构造 |
| `config` | `config.go` | 网关配置加载 |

### 2.4.2 控制面（controlplane/internal）

| 包 | 职责 |
| --- | --- |
| `api` | 92 条路由、认证/权限/租户中间件、统一响应、SPA 回落 |
| `auth` | JWT 签发校验、argon2id 密码、32 权限点 RBAC |
| `sso` | OIDC 客户端、JWKS 缓存、id_token 校验、state 生成 |
| `store` | 迁移执行器、摄取/成本核算、权限查询、审计写入 |
| `config` | YAML 配置加载与校验 |
| `alerter` | 预算阈值告警后台评估器 |

### 2.4.3 前端（controlplane/web/src）

14 个页面 + 13 个 API 模块 + 6 个组件 + 2 个 Context + 2 个 Hook + 1 个导航配置。详见第三部分。

## 2.5 核心组件交互关系

### 2.5.1 控制面内部：认证与租户边界的三段式

```
请求
 │
 ├─[1] authenticate(tm, handler)            middleware.go:64-98
 │     ├─ extractBearerToken(r)              RFC 6750，大小写不敏感
 │     ├─ tm.Parse(token, TokenTypeAccess)  强制 access 类型
 │     │                                     → 刷新令牌无法直接调 API
 │     └─ withPrincipal(ctx, principal)     middleware.go:47-49
 │
 ├─[2] requirePermission(code, handler)     middleware.go:113-129
 │     ├─ 无 Principal          → 401 CodeUnauthorized
 │     └─ !HasPermission(code)  → 403 CodeForbidden
 │
 └─[3] resolveQueryTenant(r, p)              manage.go:888-915
       ├─ 路径带 {tenant_id} → requireTenantAccess 中间件
       │                     middleware.go:145-176
       ├─ query 无 tenant_id → 租户主体返回 p.TenantID
       │                     平台管理员返回 0（查全部）
       └─ query 有 tenant_id → 先判权限，再解析参数 ★
```

★ 这个顺序是刻意的。`manage.go:900-902` 的注释写明：守卫必须放在参数解析之前；若先解析后校验，`raw="0"` 合法解析后经 `id!=0` 短路会直接放行，等于把全平台流水交出。

**但该规则未被统一执行**：`ingest.go:657-676` 的 `resolveIngestTenant` **先解析再校验**，导致租户主体传 `tenant_id=0` 时被放行并返回 0（不限租户）。这是本架构当前最明确的一致性缺陷，详见 4.3.1。

### 2.5.2 控制面 ↔ 数据面：单向拉取模型

数据面**不主动连控制面**，而是被动接受轮询。这个方向的选择带来三个性质：

- **无反向依赖**：控制面宕机不影响已在网关上运行的限流与额度逻辑（保留最后一份快照）。
- **规则延迟上界**：5 秒（`tplimit/source.go` 周期），即最坏情况下新配置 5 秒后生效。
- **无变更推送**：无法做"立即生效"语义，故配置中心用"发布 → 数据面拉取 → 状态回写"三段式补偿（`configcenter.go` 的 `config_deployments` 表状态机）。

### 2.5.3 数据面内部：上游选择与降级

```
候选上游列表（routing 规则：model_slug → [{provider, deployment, priority, weight}]）
  │
  ├─ 逐个检查熔断器状态  breaker.go:45-64
  │    └─ 打开且未过 cooldown → 跳过该上游
  │
  ├─ 按 weight 加权挑选首个  routing.go
  │
  ├─ 转发 → 失败则记录连续失败数  breaker.go:66-99
  │    └─ 达阈值 → 打开熔断
  │
  └─ 全部失败 → 返回 OpenAI 形状错误体  proxy.go:268-274
                HTTP 502 / 业务码 50200
```

关键点：**熔断器按上游名称维护**，而非按模型或租户。这意味着同一供应商的多个模型共享熔断状态——一个模型的故障可能连带影响该供应商的其他模型，这是可用性与隔离性的显式取舍。

## 2.6 数据面请求主链路

`gateway/internal/proxy/proxy.go:304-798` 完整 22 步，按执行顺序：

| # | 步骤 | 行号 | 失败行为 |
| --- | --- | --- | --- |
| 1 | 生成 RequestID / AttemptID / Consumer | 310-316 | — |
| 2 | 解析并回写 W3C trace | 330-338 | — |
| 3 | 构造遥测基线 | 344 | — |
| 4 | 解析 `X-Eatc-Agent` 声明 | 360 | — |
| 5 | 路由匹配 | 363-369 | 未命中 → 404 |
| 6 | 创建 request scope 并入 context | 374-375 | — |
| 7 | **入口鉴权** | 387-419 | 目录不可用 503 / 缺凭证 401 / 无效 401 |
| 8 | 采集请求元信息 | 441 | — |
| 9 | **智能体熔断校验** | 454-484 | 名单不可用 503 / 被禁用 403 |
| 10 | **提示词注入检测** | 494-500 | 依 action 决定拦截 |
| 11 | **响应缓存查询** | 511-529 | Redis 故障按 MISS 处理 |
| 12 | 实例级限流 | 531-544 | 依配置 failOpen/failClose |
| 13 | **租户级 TPM/RPM 策略限流** | 546-582 | Redis 故障 → `tplimit_unavailable` |
| 14 | 解析候选上游 + 熔断检查 | 584-620 | 跳过熔断中上游 |
| 15 | **额度预占** | 622-656 | 余额不足 → 拒绝 |
| 16 | 候选链转发与失败降级 | 658-703 | 全失败 → 502 |
| 17 | 指标与熔断状态更新 | 705-710 | — |
| 18 | Token 与首 token 延迟统计 | 712-730 | — |
| 19 | **额度结算或释放** | 732-760 | — |
| 20 | TPM/RPM 窗口结算（真实 usage） | 762-780 | — |
| 21 | 响应缓存回填 | 785-789 | 不满足条件不回填 |
| 22 | 上报完成事件 | 791-798 | 失败落 spool |

**顺序设计上的三个要害：**

1. **限流在缓存之后**（步骤 11 → 12/13）。缓存命中可绕过限流窗口，只消耗缓存读取成本；这是性能优先的取舍，代价是缓存命中不计入 RPM/TPM 计数。
2. **预占在转发之前，结算在之后**（步骤 15 → 19）。这是防超额的唯一手段——先扣后花，而非事后统计。代价是预占与实际消耗存在偏差，需要 settle/release 补偿。
3. **限流用真实 usage 结算**（步骤 20）。`limiter.go:353-405` 在响应后用真实 Token 回填窗口，拒绝请求不进入窗口，避免"被拒请求反而占用配额"。

## 2.7 控制面契约与安全边界

### 2.7.1 统一响应结构

`controlplane/internal/api/response.go:24-33`：

```go
type Response struct {
    Code      int    `json:"code"`       // 0=成功，非 0 为业务错误码
    Message   string `json:"message"`    // 可读描述
    Data      any    `json:"data"`       // 业务数据，失败时为 null
    RequestID string `json:"request_id"` // 本次请求的统一请求 ID
}
```

`response.go:22-23` 明确边界：数据面（OpenAI 兼容入口）**不走**此结构，错误体保持 OpenAI 形状，两者不可混用。这是正确的前后端契约隔离。

### 2.7.2 错误码分段

`response.go:36-53` 共 8 个错误码常量：

| 常量 | 数值 | 语义 |
| --- | --- | --- |
| `CodeOK` | 0 | 成功 |
| `CodeNotFound` | 40400 | 资源不存在 |
| `CodeUnauthorized` | 40100 | 未认证 |
| `CodeForbidden` | 40300 | 无权限 |
| `CodeConflict` | 40900 | 资源冲突 |
| `CodeInvalidParam` | 42200 | 参数不合法 |
| `CodeInternal` | 50000 | 服务内部错误 |
| `CodeUnavailable` | 50300 | 依赖组件不可用 |

**评审关注点**：全仓**不存在**统一的 `code → HTTP status` 映射函数，映射关系分散在 `writeStoreError` 的 switch（`response.go:124-154`）与各 handler 的显式传参中。这是可维护性隐患：新增错误码时容易出现"业务码 42200 但 HTTP 200"的不一致组合。

### 2.7.3 存储层哨兵错误映射

`response.go:117-155` 定义了统一的哨兵错误映射表：

| 哨兵错误 | HTTP | 业务码 |
| --- | --- | --- |
| `store.ErrNotFound` | 404 | 40400 |
| `store.ErrConflict` | 409 | 40900 |
| `store.ErrInvalidSubject` | 422 | 42200 |
| `store.ErrHasReference` | 409 | 40900 |
| `store.ErrOrgHasChildren` | 409 | 40900 |
| `store.ErrCredentialNotFound` | 404 | 40400 |
| default | 500 | 50000 |

`response.go:145-147` 的设计值得肯定：凭证不存在统一返回 404 而非 403，避免调用方通过状态码差异反推"该 ID 存在但属于别人"，泄露其他租户资源的存在性。default 分支（`response.go:150-153`）把真实错误写日志，对外只暴露"服务内部错误"。

### 2.7.4 请求 ID 与 SPA 回落边界

**请求 ID 由前端生成**：服务端 98 处只做 `r.Header.Get("X-Request-Id")` 透传，全仓无服务端生成逻辑。生成点在 `controlplane/web/src/api/client.ts:166` 的 `newRequestId()`，优先 `crypto.randomUUID()`，降级为 `web-${Date.now()}-${Math.random()}`。后果：不带该头的直连请求（如 curl 调试）响应体 `request_id` 为空串。

**静态资源与 API 的路由匹配**：

| 注册 | 行号 | 行为 |
| --- | --- | --- |
| `mux.HandleFunc("/api/v1/", s.handleAPIPrefix)` | `server.go:202` | `/api/v1/` 前缀 → JSON 404 |
| `mux.Handle("/", StaticHandler(distFS))` | `server.go:110` | 其余路径 → 静态资源或 SPA 回落 |

`server.go:102-107` 解释了为何用不带方法限制的 `"/"`：Go 1.22 `ServeMux` 规定"路径更泛但方法更少"会冲突，而 `/api/v1/` 匹配所有方法，`/` 与它同为全方法且路径更泛，不冲突。匹配按**最具体模式**进行，与注册顺序无关。

**已知缺口**：仅 `/api/v1/` 被显式兜底。`/api/v2/...` 等路径会落到静态处理器 → SPA 回落返回 index.html（HTTP 200 HTML），而非 JSON 404。全仓无 `"/api/"` 或 `/api/v2` 模式。

**缓存策略**（`static.go:44-48`）：
- `index.html` → `Cache-Control: no-cache`（避免发版后用户拿旧页面）
- 带内容哈希的静态资源 → `public, max-age=31536000, immutable`
- 非 GET/HEAD 方法 → 405，避免把 POST 返回成首页（`static.go:31-34`）

### 2.7.5 认证与令牌策略

| 维度 | 实现 | 证据 |
| --- | --- | --- |
| 算法 | HS256，显式限定 HMAC | `auth/token.go:162-163, 194-201` |
| 防降级 | keyfunc 内二次判定 `*jwt.SigningMethodHMAC` + `WithValidMethods` | `auth/token.go:186-187, 194-201` |
| access TTL | 2 小时 | `config/config.go:165`、`controlplane.yaml:29` |
| refresh TTL | 168 小时 | `config/config.go:166`、`controlplane.yaml:30` |
| 令牌类型 | `typ` claim 区分 access/refresh，解析时强制校验 | `auth/token.go:12-22`、`middleware.go:75` |
| 权限快照 | `perms` claim 写入令牌，避免每请求查库 | `auth/token.go:46-51` |
| 密钥强度 | `len(secret) < 16` 拒绝启动 | `auth/token.go:93-95` |
| 密码哈希 | argon2id，m=64MB t=3 p=2 salt=16B key=32B，PHC 格式 | `auth/auth.go:32-43, 70-87` |
| 哈希比较 | `subtle.ConstantTimeCompare` | `auth/auth.go:147` |
| 登录防枚举 | 用户不存在时执行 `dummyVerify` 抹平时序差异 | `api/auth.go:92-98` |

**权限快照的取舍**：`auth/token.go:46-51` 注释明确"角色调整后需重新登录才生效，是有意取舍，靠短 TTL 限制生效延迟"。2 小时是安全与实时性的折中——撤销一个用户的角色，最长 2 小时后才完全生效。

**刷新流程**（`api/auth.go:185-261`）：强制类型校验 → 重新查库取权限（`ListUserPermissions`，因"角色可能在签发后被调整过"）→ 签发新 access+refresh 对。**旧 refresh 未作废**，见 4.3.2。

### 2.7.6 RBAC 模型

32 个权限码（`auth/rbac.go:8-99`），命名统一 `资源:动作`，种子数据分散在 4 个迁移文件：

| 迁移文件 | 新增权限 | 累计 |
| --- | --- | --- |
| `0006_rbac_seed.sql:21-48` | 26 条基础权限 | 26 |
| `0010_reconciliation_rbac.sql:22-23` | `cost:reconcile:read/write` | 28 |
| `0011_alerts.sql:110-111` | `alert:read/write` | 30 |
| `0013_agent_governance.sql:126-127` | `agent:read/write` | 32 |

三个内置角色（`0006_rbac_seed.sql:53-60`）：

| 角色 | 权限范围 | 绑定规则 |
| --- | --- | --- |
| `platform_admin` | 全部 32 条 | `0006:69-74` CROSS JOIN |
| `tenant_admin` | 全部，**排除** `org:tenant:write` 与 `system:admin` | `0006:76-83` |
| `tenant_viewer` | 仅 `*:read` 类 | `0006:85-91` |

**作用域模型**：`memberships.tenant_id` 可空（`0007_platform_membership.sql:24-25`），NULL 表示平台级作用域；配套部分索引 `idx_memberships_platform ON memberships (user_id) WHERE tenant_id IS NULL`（`0007:38-40`）。

权限判定链：
```
is_platform_admin == true
  ⟺ Principal.HasPermission("system:admin")
  ⟺ 该权限来自 memberships.tenant_id IS NULL 的平台级成员关系
  ⟺ 绑定到 platform_admin 角色
```
`ListUserPermissions`（`store/users.go:338-371`）的 `tenantID > 0` 时取该租户角色 ∪ 平台级角色；`tenantID = 0` 时只取平台级角色。

**跨租户访问判定**（`auth/rbac.go:160-168`）：
```go
func (p *Principal) CanAccessTenant(tenantID int64) bool {
    if p.IsPlatformAdmin() { return true }
    return p.TenantID > 0 && p.TenantID == tenantID
}
```

### 2.7.7 SSO / OIDC 实现

| 维度 | 实现 | 证据 |
| --- | --- | --- |
| 端点 | `GET /api/v1/auth/sso/status` `/login` `/callback` | `api/sso.go:67-69` |
| state 生成 | `crypto/rand` 32 字节 → base64url | `sso/sso.go:403-409` |
| state 存储 | **仅客户端 HttpOnly Cookie**（`eatc_sso_state`），无服务端状态 | `api/sso.go:31, 107-114` |
| state 有效期 | 10 分钟，靠 Cookie `MaxAge=600` 强制 | `api/sso.go:39, 107-114` |
| state 一次性 | 回调比对成功即 `MaxAge=-1` 清 Cookie | `api/sso.go:150-157` |
| 签名算法 | **仅 RS256**，显式拒绝其它 alg | `sso/sso.go:277-280` |
| JWKS 缓存 | 5 分钟；kid 未命中强制刷新一次 | `sso/sso.go:345-346` |
| 发现文档缓存 | 无 TTL，进程内永久缓存 | `sso/sso.go:157-159` |
| claims 校验 | `alg`/`签名`/`sub`/`iss`/`aud`/`exp`（30s 时钟偏移） | `sso/sso.go:260-339` |
| JIT 建号 | 用户名 `sso_<sub>`，默认租户/角色来自配置 | `api/sso.go:234-262` |

成功回跳用 fragment 传 token（`/login#token=...&refresh=...`，`api/sso.go:284-292`），fragment 不进服务器日志与 Referer。

**缺口**：`nonce` 未校验；state 无服务端存储意味着多实例部署下的防重放依赖浏览器 Cookie 行为，服务端无法主动吊销。

### 2.7.8 数据面下发契约

`api/dataplane.go:40-60` 注册 5 个端点，全部走服务令牌（`X-Eatc-Service-Token`，恒定时间比较 `crypto/subtle.ConstantTimeCompare`），**不走用户 JWT**：

| 端点 | 内容 | 关键约束 |
| --- | --- | --- |
| `/api/v1/dataplane/quota-rules` | 额度规则 | 服务令牌 fail-close |
| `/api/v1/dataplane/policy-rules` | TPM/RPM 限流规则 | 同上 |
| `/api/v1/dataplane/route-rules` | 路由与 Fallback | 同上 |
| `/api/v1/dataplane/credential-catalog` | 凭证目录 | **只下发哈希，不下发明文**（`dataplane.go:49`） |
| `/api/v1/dataplane/agent-blocklist` | 禁用智能体名单 | **例外清单而非许可清单**，名单为空不误杀全部流量（`dataplane.go:54-57`） |

`agent-blocklist` 的设计语义值得肯定：数据面默认放行，仅名单内拒绝。这避免了"名单拉取失败导致全量流量被误杀"的灾难性故障模式。

### 2.7.9 摄取幂等与成本核算

**三表落库**（`store/ingest.go:128-196`）：

| 表 | 幂等键 | 冲突策略 | 行号 |
| --- | --- | --- | --- |
| `usage_records` | `attempt_id` UNIQUE | `ON CONFLICT DO NOTHING` | 328-381 |
| `request_events` | `request_id` UNIQUE | `ON CONFLICT DO UPDATE`（attempt_count/latency 取更大值） | 383-450 |
| `cost_records` | `usage_id` UNIQUE | `ON CONFLICT DO UPDATE`（更新金额与价格版本） | 452-538 |

**成本公式**（`store/ingest.go:495-506`），金额单位为分：
```
billable_input = input_tokens - cached_tokens
cost = billable_input/1000 × input_price
     + output_tokens/1000 × output_price
     + cached_tokens/1000 × cached_price
```

**价格版本化**（`store/ingest.go:685-784`）：调价时自动版本号 = 本模型最大版本 + 1，关闭旧版本 `effective_to`，以 `(model_slug, price_version)` UPSERT 新版本。查询时按**事件发生时间**选取生效价格（`lookupPrice`，`store/ingest.go:583-631`）。这保证了历史账单不被新价污染——这是财务系统必需的正确性保证。

**遥测侧的口径纪律**（`telemetry/reporter.go:356-368`）：仅 `ACTUAL` 保留 Token，`ESTIMATED` 保留历史真实用量但由业务侧标注缓存口径，其余置 `UNKNOWN` 且 Token 清零。网关侧亦有对应约束（`obsv/metrics.go:251-264`：只有拿到真实 usage 才记 Token，不用估算值冒充）。

---

# 第三部分 前端专项设计

## 3.1 前端技术体系

### 3.1.1 技术选型与版本

| 维度 | 选型 | 版本 | 依据 |
| --- | --- | --- | --- |
| 视图层 | React | 18.3.1 | `controlplane/web/package.json` |
| 开发语言 | TypeScript | 5.6.3 | `strict: true`，全量类型检查 |
| 构建工具 | Vite | 5.4.9 | 产物直接交由 `go:embed` 打包 |
| 路由 | react-router-dom | 6.26.2 | 13 条路由声明式注册 |
| HTTP 客户端 | 原生 `fetch` 封装 | — | `api/client.ts`，无 axios |
| 图表 | **手写 SVG** | — | `components/Charts.tsx`，零图表库 |
| UI 组件 | **零组件库**，原生 HTML + 自研样式 | — | `styles.css` 设计令牌 + 语义类名 |
| 状态管理 | **Context + Hooks**，无 Redux/Zustand | — | `auth/AuthContext.tsx` + `layouts/MainLayout.tsx` 内的 PlatformViewContext |
| 测试 | **无** | — | `web/` 下无任何 `*.test.*` / `*.spec.*` 文件 |
| Lint | **无 ESLint / Prettier** | — | `web/` 下仅有 `vite.config.ts` 一个配置文件 |

### 3.1.2 选型取向的定性判断

前端技术选型呈现**极简依赖**特征：运行时依赖仅 3 个（react / react-dom / react-router-dom），其余全部自研。这不是省事，而是三条明确约束推导出的结果：

1. **零依赖必须与 `go:embed` 产物一致**。前端产物会被打进 Go 二进制并随控制面一起分发，任何第三方库的传递依赖都会扩大攻击面与供应链风险。
2. **无 Docker 约束下的交付形态**决定了产物必须自包含——无运行时 CDN 依赖、无动态资源下载。
3. **控制台是内部系统**，视觉一致性要求低于外部产品，因此放弃组件库换取完全可控的样式与更小的体积。

产物实测（`web/dist/`）：

| 文件 | 体积 | 说明 |
| --- | --- | --- |
| `index-ZO6pKewk.js` | 305,231 B ≈ 298 KB | 全部 JS（含 React） |
| `index-BUqsJ8R3.css` | 18,155 B ≈ 17.7 KB | 全部样式 |
| `index.html` | 404 B | 入口壳 |

即 **单页应用总体积约 316 KB（未压缩）**，gzip 后通常在 90–100 KB 量级。对于内网管理控制台，这一水平完全可接受。

## 3.2 目录结构与分层

### 3.2.1 实际目录树

```
controlplane/web/
├─ index.html                     Vite 入口壳
├─ package.json                   依赖与脚本
├─ tsconfig.json                  strict 模式编译配置
├─ vite.config.ts                 构建配置（base './' + 代理）
├─ embed.go                       Go 侧 //go:embed all:dist
└─ src/
   ├─ main.tsx                    应用挂载入口
   ├─ App.tsx                     路由表 + 全局 Provider 装配
   ├─ styles.css                  设计令牌 + 全部组件样式
   │
   ├─ api/                        ── 数据接入层（13 个模块）
   │  ├─ client.ts                fetch 封装、令牌注入、错误归一
   │  ├─ types.ts                 全部 TS 类型定义
   │  ├─ auth.ts                  登录 / 刷新 / me / 角色
   │  ├─ manage.ts                概览、用量、成本、策略、预算、成员
   │  ├─ catalog.ts               供应商、模型、部署
   │  ├─ component.ts             组件实例
   │  ├─ configcenter.ts          配置版本与发布
   │  ├─ alert.ts                 告警规则与事件
   │  ├─ analytics.ts             分析洞察
   │  ├─ reconciliation.ts        对账财务
   │  ├─ agents.ts                智能体注册表与审计
   │  ├─ org.ts                   组织层级（部门/项目/应用）
   │  └─ (config/agent 相关)
   │
   ├─ auth/                       ── 认证与授权层
   │  ├─ AuthContext.tsx           登录态、权限判定、租户上下文
   │  └─ permissions.ts            32 权限码 → 前端常量映射
   │
   ├─ layouts/                    ── 布局层
   │  └─ MainLayout.tsx            侧栏、顶栏、命令面板、视图切换
   │
   ├─ pages/                      ── 页面层（14 个）
   │  ├─ LoginPage.tsx             登录（含 SSO 回调消费）
   │  ├─ DashboardPage.tsx         总览看板
   │  ├─ UsageCostPage.tsx         用量与成本
   │  ├─ AnalyticsPage.tsx         分析洞察
   │  ├─ PolicyBudgetPage.tsx      策略与额度
   │  ├─ SupplyPage.tsx            模型与供给
   │  ├─ ConfigCenterPage.tsx      配置中心
   │  ├─ AgentGovernancePage.tsx   智能体治理
   │  ├─ WorkspacePage.tsx         组织与接入
   │  ├─ ReconciliationPage.tsx    对账财务
   │  ├─ AlertCenterPage.tsx       告警中心
   │  ├─ AuditPage.tsx             审计日志
   │  └─ TenantsPage.tsx           （遗留，见 4.3.6）
   │
   ├─ components/                 ── 通用组件层
   │  ├─ Charts.tsx                手写 SVG 图表集
   │  ├─ CommandPalette.tsx        ⌘K 命令面板
   │  ├─ ConfirmDialog.tsx         确认对话框（Promise 化）
   │  ├─ Pager.tsx                 分页器
   │  └─ TimeRangePicker.tsx       时间范围选择器
   │
   ├─ hooks/                      ── 自定义 Hook 层
   │  ├─ useData.ts                通用数据加载 Hook 族
   │  └─ useSubjectOptions.ts      主体下拉选项 Hook
   │
   └─ config/
      └─ navConfig.ts              导航定义 + 可见性过滤
```

### 3.2.2 分层依赖规则

依赖方向严格单向，无循环引用：

```
pages ──→ components ──→ (无)
  │         │
  │         └──→ api/types
  ├──→ hooks ──→ api
  ├──→ api ──→ api/client ──→ api/types
  ├──→ auth/AuthContext
  └──→ config/navConfig
```

关键约束：`pages/` 不得直接 `fetch`，必须经 `api/` 模块；`api/` 模块之间不互相 import（`manage.ts` 与 `org.ts` 除外），避免形成 API 层的循环依赖。

### 3.2.3 目录组织的一个显著特征

`api/` 下按**后端资源域**切分，而非按技术职责切分（没有 `api/http.ts` / `api/serializer.ts` 这类分层）。同时，**类型定义统一收敛到 `api/types.ts`**，页面从 `api/types` 导入类型，从不从业务模块导入类型。

这一取舍保证了：新增后端字段只需改一处类型定义，所有引用页面立即获得类型检查。但代价是 `types.ts` 持续膨胀，当前已承载 30+ 领域类型，成为单文件热点（详见 4.3.5）。

## 3.3 核心模块设计

### 3.3.1 API 接入层：`api/client.ts`

这是前端最关键的基础设施，承担四件事：

**（1）统一错误模型。** 所有 API 错误归一为 `ApiError`，携带后端业务码与 message：

```ts
export class ApiError extends Error {
  status: number      // HTTP 状态码
  code: number        // 后端业务码（0=成功）
  requestId?: string  // 后端 request_id，便于排障
}
```

**（2）令牌注入与自动刷新。** `apiFetch` 在请求前读 token 并注入 `Authorization: Bearer`，遇 401 时自动走刷新流程并重放原请求。刷新令牌单独存储，access 令牌失效时用 refresh 换新 access。

**（3）请求 ID 生成。** `newRequestId()`（`api/client.ts:166`）优先 `crypto.randomUUID()`，降级为 `web-${Date.now()}-${Math.random().toString(36).slice(2)}`。在 `api/client.ts:112`（`apiFetch`）与 `:200`（原生 fetch 路径）两处注入 `X-Request-Id` 头，与后端 98 处 `r.Header.Get("X-Request-Id")` 透传形成完整链路。

**（4）查询串安全构造。** `queryString` 在值为 `undefined`/`null`/`''` 时**省略该键**，而不是序列化成空值或 `0`。这是前端配合后端租户边界的关键设计——详见 3.4.3。

### 3.3.2 认证与权限层：`auth/AuthContext.tsx` + `auth/permissions.ts`

**AuthContext 对外暴露：**

| 字段 | 类型 | 含义 |
| --- | --- | --- |
| `user` | `User \| null` | 当前用户 |
| `tenantId` | `number` | 会话绑定的租户（0 = 平台级身份） |
| `isPlatformAdmin` | `boolean` | 是否持有 `system:admin` |
| `permissions` | `string[]` | 权限码集合 |
| `hasPermission(code)` | `(code: string) => boolean` | 权限判定函数 |
| `loading` | `boolean` | 会话恢复中 |

**`auth/permissions.ts`** 将后端 32 个权限码映射为前端常量（如 `PERM.departmentWrite`），避免在页面里散落魔法字符串。这保证了拼写错误在编译期暴露，而非运行时表现为"按钮莫名不显示"。

**权限判定链路**：后端 `system:admin` → `is_platform_admin` 字段（`api/auth.go:288`）→ 前端 `isPlatformAdmin` → `hasPermission()` → 导航过滤 + 按钮级显隐。

### 3.3.3 视图模型：`MainLayout.tsx` 内的 PlatformViewContext

这是前端最值得单独说明的设计。

**问题背景**：平台管理员与租户管理员看到的是**同一套后端资源**，但关注点不同。平台管理员关心"全平台供给侧 + 财务侧"，租户管理员关心"本企业的用量 + 策略"。如果做成两套菜单、两个首页，代码会迅速分裂。

**解决方案**：单套页面 + 双套导航 + 一个视图开关。

`config/navConfig.ts` 定义两组导航：

| 导航组 | 内容 |
| --- | --- |
| `TENANT_NAV_GROUPS` | 概览（总览/用量与成本）、组织与接入、策略与额度（策略额度/配置中心/智能体治理）、安全与合规（告警中心/审计日志） |
| `PLATFORM_NAV_GROUPS` | 概览（总览看板/分析洞察）、供给运营（模型与供给/配置中心/智能体治理）、财务与合规（对账财务/平台审计） |

**可见性过滤函数**（`navConfig.ts:256-270`）：

```ts
export function visibleNavGroups(
  hasPermission: (code: string) => boolean,
  isPlatformAdmin: boolean,
  platformView: boolean,
): NavGroup[] {
  const usePlatform = isPlatformAdmin && platformView
  const groups = usePlatform ? PLATFORM_NAV_GROUPS : TENANT_NAV_GROUPS
  return groups.map((group) => ({
    ...group,
    items: group.items.filter((item) => !item.perm || hasPermission(item.perm)),
  })).filter((group) => group.items.length > 0)
}
```

三层判定的语义非常清晰：
- `isPlatformAdmin && platformView` → 平台运营视图；
- 否则 → 企业工作台视图；
- **每个条目再过一遍权限码**。

第三层过滤的必要性在 `navConfig.ts:252-254` 有明确注释：平台管理员切到企业视图时，企业页面的权限码平台管理员**不一定持有**（例如 `component:write` 不等于 `org:credential:write`）。即"是平台管理员"不等于"拥有全部租户级权限"，这是 RBAC 模型的固有性质。

**视图上下文**：`MainLayout` 内通过 `PlatformViewContext` 下发 `{ platformView, activeTenantId, setPlatformView, setActiveTenantId }`。平台管理员切到企业视图时需指定目标企业，`activeTenantId` 作为该视图下的租户过滤条件。

### 3.3.4 通用数据加载 Hook：`hooks/useData.ts`

这是前端**数据流方案的核心载体**，提供三个 Hook：

**（1）`useAsyncData`** —— 单次数据获取的通用封装：
- 内部维护 `data / loading / error` 三态；
- 通过 `cancelled` 标志避免组件卸载后 setState（`WorkspacePage.tsx:185-193` 可见该模式）；
- 依赖数组变化时自动重取；
- 提供 `reload()` 手动刷新。

**（2）`usePagedList`** —— 分页列表的专用封装：
- 统一管理 `items / page / total / loading`；
- 页码变化自动重新请求；
- 统一处理后端的 `limit + 1` 探测式分页。

**（3）`useConfirm`** —— Promise 化的确认对话框：
```ts
const confirmBox = useConfirm()
confirmBox.confirm('移除成员', '确认移除 xxx？', async () => { ... })
```
把"确认"从同步弹窗变成异步流，避免每个操作写两套 handler（确认前/确认后）。`WorkspacePage.tsx:475-485` 与 `:529-539` 是标准用法示范。

### 3.3.5 通用组件层

| 组件 | 职责 | 关键设计 |
| --- | --- | --- |
| `Charts.tsx` | 折线图、柱状图、环形图、迷你走势图 | 纯 SVG，props 驱动，无第三方依赖 |
| `CommandPalette.tsx` | ⌘K 全局命令面板 | 跨页面跳转 + 动作快捷执行，复用 `navConfig` |
| `ConfirmDialog.tsx` | 确认对话框 | Promise 化 API，配合 `useConfirm` |
| `Pager.tsx` | 分页控件 | 统一页码展示与翻页 |
| `TimeRangePicker.tsx` | 时间范围选择器 | 统一预设档位（今日/7 日/30 日等） |

**命令面板与导航配置复用**：`navConfig.ts:272-276` 的 `ALL_NAV_ITEMS` 是两组导航的并集，专门供 `pageTitleFor`（`:287-294`）与命令面板使用。这保证了"命令面板里能搜到的页面"与"侧栏里能看到的页面"永远一致，不会出现两条独立的导航真相来源。

### 3.3.6 页面层通用模式

14 个页面虽然业务各异，但遵循高度一致的骨架：

```
1. 读取会话与权限        useAuth() / usePlatformView()
2. 声明实体状态          useState<T[]>([])
3. 加载数据              useEffect + useAsyncData / usePagedList
4. 表单状态              useState（每个表单一个对象）
5. 操作处理              handleXxx() → await api → setMessage/setError → reload()
6. 渲染                  表格 + 表单 + 分页 + 确认对话框
```

以 `WorkspacePage.tsx` 为例：
- 7 个实体状态（`:147-153`）：tenants / departments / projects / applications / members / roles / credentials
- 5 个独立写权限位（`:141-145`）：`canWriteDepartment` / `canWriteProject` / `canWriteApplication` / `canWriteMember` / `canWriteCredential`
- `selectedKey` 作为左树右表的联动枢纽（`:159-160`）
- 签发凭证后明文仅在本次会话展示一次（`:178-179, 513`）

## 3.4 数据流方案

### 3.4.1 整体流向

```
用户交互
   │
   ├─→ 页面组件 (pages/*.tsx)
   │      │  useState（本地视图状态）
   │      │  useAsyncData / usePagedList（服务端数据）
   │      ↓
   ├─→ api/*.ts（按资源域拆分）
   │      │  构造参数 → queryString() → apiFetch()
   │      ↓
   ├─→ api/client.ts
   │      │  ① queryString 安全构造
   │      │  ② X-Request-Id 生成
   │      │  ③ Authorization 注入
   │      │  ④ fetch → 401 ? refresh : 解析
   │      │  ⑤ 统一错误 → ApiError
   │      ↓
   └─→ 后端 /api/v1/*
          ↓
      { code, message, data, request_id }
          ↓
   ⑥ 成功 → data 赋给组件 state
      失败 → ApiError.message 写入组件 error state
```

### 3.4.2 数据流的关键特征：单向 + 无全局数据缓存

前端采用**完全单向数据流**，且**没有全局数据缓存层**（无 React Query / SWR / Redux）。

- 服务端数据 → 组件 `useState`，单向流动；
- 组件间的数据共享通过 Context（仅 Auth 与 PlatformView 两类全局状态）或 URL 路径参数；
- 页面切换时数据重新拉取。

**这个选择的技术依据值得评审关注**：

| 维度 | 影响 |
| --- | --- |
| 优点 | 实现简单、行为可预测、无缓存一致性问题、无"数据什么时候过期"的判断成本 |
| 缺点 | 重复请求——同页多个组件可能拉同一资源；跨页跳转丢失状态；无请求去重与自动重试 |
| 缓解手段 | `usePagedList` 承载列表；`Promise.all` 批量并发（如 `WorkspacePage.tsx:186` 同时拉 tenants 与 roles）；`queryString` 保证参数最小化 |

对内部管理控制台而言，这个取舍是合理的——数据变更频率低、页面访问频率低、并发用户量小，引入缓存层带来的复杂度收益为负。

### 3.4.3 租户参数传递：一个必须讲清楚的前后端契约

前端与后端在"如何表达跨租户查询"上有一处**非显然但极其重要**的约定。

后端 `manage.go:888-915` 的 `resolveQueryTenant` 语义是：

| 请求形态 | 后端行为 |
| --- | --- |
| 不带 `tenant_id` | 租户主体 → 锁定自身租户；平台管理员 → 查全部 |
| 带 `tenant_id=<id>` | 平台管理员 → 查指定租户；租户主体 → 403 |

关键在于：**"查全部"是靠"不传该参数"实现的，不是靠"传 0"**。

前端因此在 `api/agents.ts` 中有明确注释：

> IMPORTANT: 租户主体查询时不能带任何 tenant_id 参数（后端 P0 约定：出现任何 tenant_id 含 0 都判 403）。平台管理员的"全平台"必须靠"不传该参数"实现，不能传 0 —— queryString 会把 0 序列化成 "tenant_id=0"。

于是形成了 `api/client.ts` 中 `queryString` 的行为规约：值为 `undefined` 时**省略键**，从而让"不传"与"传 0"在 HTTP 层被严格区分。

**这是前后端之间一条没有类型系统保护的隐式契约**，是当前架构的脆弱点（详见 4.3.4）：

- 后端改了参数语义，前端不会报错，只会运行时 403 或越权；
- 前端新增一个 API 模块时，开发者必须知道这条约定；
- `ingest.go:657-676` 的后端不一致（先解析后校验）正是在这条契约的"另一端"被埋下的隐患。

### 3.4.4 错误数据流

```
后端错误响应
   ↓
apiFetch 解析 { code, message, request_id }
   ↓
code !== 0 → throw new ApiError(message, status, code, requestId)
   ↓
页面 catch → setError(err.message)  → 页面顶部错误条
```

页面统一采用 `error` / `message` 两个 state 分别承载错误与成功提示（见 `WorkspacePage.tsx:155-156`），操作前先 `setError(''); setMessage('')` 清空（`:508-509`），保证不出现旧错误与新成功同时显示。

`ApiError` 携带 `requestId`，为线上排障提供了从"用户截图上的错误"反查"服务端日志"的路径——这依赖后端响应体的 `request_id` 透传，链路完整。

## 3.5 状态管理策略

### 3.5.1 三层状态分类

前端状态按生命周期与作用域分为三类，采用不同的管理手段：

| 类别 | 例子 | 管理方式 | 代表位置 |
| --- | --- | --- | --- |
| **全局会话状态** | 用户、权限、租户 | React Context + Provider | `auth/AuthContext.tsx` |
| **全局视图状态** | 平台/企业视图切换、当前租户 | React Context（置于 MainLayout） | `layouts/MainLayout.tsx` |
| **局部视图状态** | 表格数据、表单输入、分页 | `useState` + 自定义 Hook | 各 `pages/*.tsx` |

### 3.5.2 为什么没有引入 Redux / Zustand

| 候选方案 | 是否采用 | 理由 |
| --- | --- | --- |
| Redux Toolkit | 否 | 状态规模不需要 reducer/action/selector 三段式；样板代码成本远超收益 |
| Zustand | 否 | 同样不需要；Context 已能覆盖两类全局状态 |
| React Query | 否 | 引入缓存层需重新设计所有页面的加载逻辑；当前页面间无共享查询需求 |
| Jotai / Recoil | 否 | 与 Context 重叠，且原子化粒度无实际需求 |
| **Context + Hooks（采用）** | **是** | 全局状态仅 2 类且变更频率低；局部状态全部就近管理 |

这是一个**基于实际状态规模做出的克制决策**，而非因未跟进生态。

### 3.5.3 Context 设计的两个正确处理

**（1）Provider value 的引用稳定性。** `MainLayout.tsx:137` 的注释明确记录了这个约束：

> 视图状态对象：每次渲染重建，Provider value 需要稳定引用时用 useMemo。

这是 React Context 的经典陷阱：若 Provider 的 `value` 每次渲染都是新对象字面量，则所有消费该 Context 的组件都会在每次父组件渲染时重渲染，即使其实际关心的值未变。用 `useMemo` 固定引用是标准解法，代码中已遵循。

**（2）Context 消费失败时的降级。** `WorkspacePage.tsx:126-138` 展示了容错写法：

```ts
let activeTenantId = sessionTenantId
let isInPlatformView = false
try {
  const view = usePlatformView()
  if (isPlatformAdmin) {
    isInPlatformView = view.platformView
    if (!view.platformView && view.activeTenantId > 0) {
      activeTenantId = view.activeTenantId
    }
  }
} catch {
  // Provider 外直接用登录会话的租户。
}
```

这处理的是"组件在 Provider 外渲染"的情况（注释 `:123` 提到测试环境）。**但这段代码有 React 规则违背**：`usePlatformView()` 是 Hook，放在 `try/catch` 中调用在技术上是被允许的（Hook 本身不抛错，抛错的是 Context 读取），但把 Hook 调用置于条件路径（`if (isPlatformAdmin)` 内部虽然调用在 try 内但不在 if 内，尚属安全）仍属脆弱写法。若未来 Context 读取失败发生在 Hook 调用之后，会破坏 Hook 调用顺序。评审建议改为在 Context 提供侧做默认值兜底，而非在消费侧 catch。

### 3.5.4 局部状态的组织约定

各页面遵循一致约定：

- **实体数据**独立 state：`const [agents, setAgents] = useState<Agent[]>([])`
- **表单状态**按表单聚合为对象，避免多个散 state
- **操作反馈**统一 `error` / `message` 双 state
- **联动枢纽**独立 state：`selectedKey`（树表联动）、`selectedAppId`

`AgentGovernancePage.tsx:13-14` 的注释把后端 P0 约定直接写在页面头部：

> IMPORTANT: 租户主体查询时不能带任何 tenant_id 参数（后端 P0 约定：出现任何 tenant_id 含 0 都判 403）。

这类"把跨层契约写在最显眼位置"的注释约定值得肯定。

## 3.6 性能优化方案

前端性能优化集中在四个层面，且全部是**结构性优化**而非微优化。

### 3.6.1 构建层：零重型依赖 + Vite 分包

| 措施 | 效果 |
| --- | --- |
| 零 UI 组件库 | 避免引入整套样式与组件逻辑 |
| 零图表库 | `Charts.tsx` 手写 SVG，省去 ECharts/Recharts 数百 KB |
| 零 HTTP 库 | 原生 `fetch` |
| Vite 生产构建 | 产物带内容哈希，支持 `immutable` 长缓存 |
| `vite.config.ts` 设 `base: './'` | 相对路径引用，产物可部署在任意路径前缀下 |

实测产物 316 KB（JS 298 KB + CSS 17.7 KB），其中 React + ReactDOM 约占 130 KB，其余全部为业务代码。

### 3.6.2 运行时：SVG 图表的渲染成本控制

手写 SVG 图表避免了两类开销：图表库的运行时（Canvas 上下文管理、事件系统、动画调度）与 DOM 冗余。代价是要自己做数据点抽稀（downsample）与坐标轴刻度计算。

### 3.6.3 数据层：请求合并与最小化

| 手段 | 实现位置 | 效果 |
| --- | --- | --- |
| 并行请求合并 | `Promise.all([fetchTenants(), fetchRoles()])`（`WorkspacePage.tsx:186`） | 串行 2 次 → 并行 1 轮 |
| 查询参数最小化 | `queryString` 省略空值 | 避免后端收到无意义参数 |
| 分页而非全量 | `usePagedList` + 后端 `limit + 1` 探测 | 列表不随数据量增长而变慢 |
| 请求 ID 复用失败重试 | `api/client.ts` 401 自动刷新重放 | 避免因令牌过期导致的重复交互 |

### 3.6.4 渲染层：受控重渲染

| 手段 | 说明 |
| --- | --- |
| `useMemo` 固定 Provider value | `MainLayout.tsx:137` 注释记录，防止 Context 全树重渲染 |
| `useCallback` 稳定回调 | 传给子组件的 handler 保持引用稳定 |
| 派生状态用 `useMemo` | 而非每次渲染重新计算筛选/排序结果 |
| `cancelled` 标志 | 组件卸载后不 setState，避免 React 警告与无效更新 |
| `activeViewTenant` 下发 | `MainLayout` 通过 Outlet context 传递当前视图租户，避免逐层 props 透传 |

**评审需注意的一点**：`MainLayout` 提供的 Outlet context 中含 `activeViewTenant`，但页面实际是通过 `usePlatformView()` 读取 PlatformViewContext 拿到的——两者存在**双通道**。这意味着视图租户有两个来源，理论上可能不一致（详见 4.3.7）。

### 3.6.5 未采用的优化手段及原因

| 手段 | 是否采用 | 原因 |
| --- | --- | --- |
| 路由级代码分割（`React.lazy`） | 否 | 13 个路由全部静态导入。产物仅 298 KB，首屏一次加载优于多 chunk 请求往返；但**评审建议引入**，因 DashboardPage / Charts / ReconciliationPage 均为重组件，拆分收益明确 |
| 虚拟滚动 | 否 | 列表页均为分页加载，单页数据量有界 |
| `useTransition` | 否 | 无需要标记为非紧急的重更新 |
| 服务端渲染（SSR） | 否 | 内网控制台，SEO 无意义，且会破坏 `go:embed` 的单二进制交付模型 |

## 3.7 工程化体系

### 3.7.1 构建与交付链路

```
web/src/**/*.tsx
      ↓  npm run build  (tsc -b && vite build)
web/dist/
      ├─ index.html
      ├─ assets/index-*.js
      └─ assets/index-*.css
      ↓  go build（//go:embed all:dist）
controlplane.exe（单二进制，含前端）
      ↓  启动时 fs.Sub(DistFS, "dist")
http://127.0.0.1:8081/  → SPA
```

**交付模型的核心优势**：前后端版本天然对齐，不存在"前端已发版、后端未发版"的兼容问题；部署单元只有一个文件；回滚即替换一个二进制。

**代价**：前端与后端不能独立发版。前端修一个按钮也要重新构建整个控制面二进制。对内部系统可接受，对高频迭代场景则是负担。

### 3.7.2 TypeScript 配置

`tsconfig.json` 开启的严格项：

```json
{
  "strict": true,
  "noUnusedLocals": true,
  "noUnusedParameters": true,
  "noFallthroughCasesInSwitch": true,
  "paths": { "@/*": ["./src/*"] }
}
```

`strict: true` 覆盖 `strictNullChecks` / `noImplicitAny` / `strictFunctionTypes` 等全部子项。这意味着：

- `useState<T[]>([])` 必须显式标注类型（避免推成 `never[]`）；
- 所有 API 返回值必须与 `api/types.ts` 中的接口匹配，字段改名会立即编译报错；
- 可空字段（如 `user: User | null`）必须显式处理。

`noUnusedLocals` 与 `noUnusedParameters` 强制清理死代码，一定程度上弥补了缺少 ESLint 的部分缺口。

### 3.7.3 代码注释规范

前端代码的注释规范在团队内是**明确且一致**的，典型格式（`AgentGovernancePage.tsx:1-15`）：

```
/**
 * 智能体治理页。
 *
 * 说明：
 *   - 管的是「智能体注册表 → 行为审计流水 → 行为统计」这条治理链路；
 *   - 核心心智模型（类比公司人事档案）：
 *       - 注册表 = 花名册：...
 *   - IMPORTANT: 租户主体查询时不能带任何 tenant_id 参数
 *     （后端 P0 约定：出现任何 tenant_id 含 0 都判 403）。
 */
```

特征：
- **文件头块注释**说明模块职责与心智模型；
- **`说明：`** 分节说明关键设计；
- **`IMPORTANT:`** 标注跨层契约与易错点；
- **函数级 JSDoc** 统一 `功能描述 / 参数说明 / 返回说明` 三段式；
- **行内注释**解释非直觉逻辑（如 `useState` 中"仅在本次会话展示一次"的语义）。

这是值得推广的规范：注释记录的是"为什么"和"踩过什么坑"，而非复述代码。

### 3.7.4 质量门禁现状

| 门禁 | 状态 | 影响 |
| --- | --- | --- |
| 类型检查 | ✅ `npm run build` 内含 `tsc -b` | 编译期拦截类型错误 |
| 单元测试 | ❌ 无 | 工具函数、Hook、转换逻辑无回归保护 |
| 组件测试 | ❌ 无 | 14 个页面无自动化验证 |
| E2E 测试 | ❌ 无 | 关键路径（登录→发策略→看用量）全靠人工 |
| Lint / 格式化 | ❌ 无 ESLint / Prettier | 风格靠约定，格式漂移 |
| CI 流水线 | ❌ 无 | 无自动构建、无自动回归 |
| 后端验证脚本 | ✅ 6 个 | `tests/verify-{chain,compat,controlplane,guard,quota,tenants}.ps1` |

**这是当前工程化体系最突出的短板**：前端 14 个页面、约 3000 行 TSX 代码，零自动化测试，且无任何 CI 触发点。

## 3.8 关键技术决策与权衡

| # | 决策 | 备选方案 | 取舍分析 | 评价 |
| --- | --- | --- | --- | --- |
| 1 | **Context + Hooks**，不用 Redux/Zustand | Redux Toolkit / Zustand / Jotai | 状态仅 2 类全局、变更低频；引入 store 需重新设计 14 个页面的数据获取 | ✅ 合理 |
| 2 | **零第三方 UI 与图表库**，手写 SVG | Ant Design / MUI + ECharts | 换来 316 KB 产物与完全可控样式；代价是组件与图表需自维护，交互能力弱 | ✅ 合理（内网场景） |
| 3 | **原生 fetch 封装**，不用 axios | axios / ky | 省一层抽象与包体积；代价是需自己处理 401 刷新、错误归一 | ✅ 合理 |
| 4 | **无全局数据缓存** | React Query / SWR | 避免缓存一致性问题；代价是重复请求、跨页状态丢失 | ✅ 合理（低频管理场景） |
| 5 | **类型集中于 `api/types.ts`** | 按模块就近定义 | 单一修改点、引用统一；代价是单文件膨胀至 30+ 类型 | ⚠️ 需拆分 |
| 6 | **静态导入全部路由** | `React.lazy` 动态导入 | 首屏一次请求完成；代价是 Dashboard/Charts 等重组件全量进包 | ⚠️ 建议改进 |
| 7 | **双导航 + 视图切换**，不用双套页面 | 两套独立前端 | 复用页面代码；代价是视图态贯穿多层，需 Context 承载 | ✅ 合理且设计清晰 |
| 8 | **`queryString` 省略空值** | 统一传 0 或空串 | 严格区分"不传"与"传 0"，配合后端租户边界 | ✅ 正确但契约脆弱 |
| 9 | **单二进制交付**（前端 go:embed） | 前后端分离部署 | 版本天然对齐、部署单元单一；代价是前后端不能独立发版 | ✅ 符合约束 |
| 10 | **无前端测试与 CI** | Vitest + Playwright + CI | 当前无任何自动化质量门禁 | ❌ **主要短板** |
| 11 | **平台/企业视图共用页面** | 独立控制台 | 减少重复；代价是权限判定逻辑分散在导航、页面、按钮三处 | ✅ 合理 |
| 12 | **`usePlatformView` 用 try/catch 兜底** | Provider 侧默认值 | 容错友好；代价是 Hook 调用位于 try 内，属脆弱写法 | ⚠️ 建议调整 |

---

# 第四部分 设计考量与待优化方向

## 4.1 架构设计考量

### 4.1.1 五条贯穿全局的设计原则

**原则一：控制与数据分离，规则单向流动。**
控制面持有全部状态与规则，数据面持有热快照。数据面**不主动连控制面**，只被动接受轮询（`tplimit/source.go:60-141`，5 秒周期）。这个方向带来三个性质：控制面宕机不影响已在运行的限流与额度逻辑；规则生效存在最坏 5 秒延迟；无法实现"立即生效"语义。

这一取舍与"规则变更需极快生效"的诉求冲突，因此配置中心采用"发布 → 数据面拉取 → 状态回写"三段式补偿（`config_revisions` / `config_deployments` / `config_change_logs` 三表配合），用状态机弥补单向数据流的实时性短板。

**原则二：先扣后花，而非事后统计。**
额度通过 Redis Lua 脚本原子预占（`quota/store.go:112-208`），转发完成后按真实用量结算（`proxy.go:732-760`）。超预算请求在到达上游之前即被拒绝。这是"预算"区别于"报表"的根本实现差异。

**原则三：失败时保守（fail-close），但例外明确标注。**
Redis 不可用时，额度层 fail-close（拒绝请求），限流层可配置 failOpen/failClose（`tplimit/limiter.go:335-351`）。但**智能体禁用名单是例外清单而非许可清单**（`dataplane.go:54-57`）——名单拉取失败时默认放行，避免误杀全部流量。这说明团队在"安全默认"与"可用性默认"之间做了逐场景的显式判断，而非一刀切。

**原则四：口径唯一，禁止平行实现。**
成本计算只有一套（`store/ingest.go:495-506`），价格版本化只有一套（`store/ingest.go:685-784`），Token 统计只有一套口径纪律（`telemetry/reporter.go:356-368` + `obsv/metrics.go:251-264`：只有真实 usage 才计 Token，不用估算值冒充）。缓存命中产生的 `ESTIMATED` 事件被显式标注口径，不与真实用量混淆。这直接对应了团队既有的核心开发原则——"彻底消除同一功能的多套并行逻辑"。

**原则五：不泄露跨租户信息。**
多处以代码注释显式固化：
- 凭证不存在统一返回 404 而非 403（`response.go:145-147`）；
- 越权不返回租户是否存在（`manage.go:910-913`）；
- 凭证目录只下发哈希不下发明文（`dataplane.go:49`）；
- 密码比对恒定时间（`auth/auth.go:147`）；
- 登录防枚举（`api/auth.go:92-98`）。

### 4.1.2 前端专项的三条设计考量

**考量一：视图差异用配置解决，而非用分支解决。**
平台管理员与租户管理员的差异，本可用 `if (isPlatformAdmin) return <PlatformDashboard/>` 实现，但那样会迅速分裂成两套页面。实际方案是"单套页面 + 双套导航配置 + 视图上下文"，差异被压缩到 `navConfig.ts` 两个数组与一处 `visibleNavGroups` 过滤函数中。页面代码对"当前是哪个视图"保持无感知。

**考量二：权限控制下沉到"操作级"，而非"页面级"。**
`WorkspacePage.tsx:141-145` 声明了 5 个独立写权限位，页面可见性由 `navConfig` 的 `perm` 字段控制，操作按钮由 `hasPermission` 控制。三层粒度（导航 → 页面 → 按钮）对应后端 32 个权限码。前端只做**展示层控制**，真正的强制在后端——这是正确的分工：前端控制是体验，后端控制是安全。

**考量三：跨层契约显式注释化。**
前端多处注释直接引用后端约定（`AgentGovernancePage.tsx:13-14`、`api/agents.ts:10-14`、`api/client.ts` 的 `queryString` 行为）。这弥补了 TypeScript 无法覆盖 HTTP 契约的缺口，是一种务实的补偿手段。

## 4.2 已解决的核心问题

### 4.2.1 分布式额度一致性的完整闭环

**问题**：多实例网关下，如何保证"预算不会被并发请求击穿"？

**解法**：Redis 侧原子预占 + 响应后结算/释放 + 幂等键 + reclaim 补偿。

| 机制 | 实现 | 位置 |
| --- | --- | --- |
| 原子预占 | Lua 脚本在 Redis 内完成检查+扣减 | `quota/scripts.go:reserve.lua` |
| 幂等 | 幂等键命中返回 `Idempotent=true`，不重复扣减 | `quota/store.go:112-208` |
| 结算 | 用真实用量回填，多退少补 | `quota/scripts.go:settle.lua` |
| 释放 | 请求失败时归还 | `quota/scripts.go:release.lua` |
| 回收 | 默认 300 秒宽限期后回收孤儿预占 | `quota/store.go:57-82`（`reclaimGrace`） |
| 链路桶 | 多级桶（租户→应用）原子操作，要求同一 Redis hash tag | `quota/scripts.go:reserve_chain.lua` 等 3 个 |
| Redis 不可用 | 映射为 `ErrRedisUnavailable`，上层 fail-close | `quota/store.go` |

**关键细节**：7 个 Lua 脚本各自定义独立返回码，避免共用枚举导致错误分支错配（`quota/scripts.go`）。

### 4.2.2 上游故障的自动降级

**问题**：供应商接口抖动时，如何避免单点拖垮全部业务？

**解法**：三级容错叠加。

| 层级 | 机制 | 位置 |
| --- | --- | --- |
| 单上游 | 连续失败达阈值 → 熔断打开；cooldown 后自动恢复；成功立即清零失败计数 | `proxy/breaker.go:45-99` |
| 多上游 | 按 weight 选主，失败降级到候选链下一个 | `proxy/proxy.go:658-703` |
| 全局 | 响应缓存兜底，命中则完全不出网 | `proxy/cache_guard.go:105-157` |

**熔断粒度的取舍**：熔断器按**上游名称**维护（`breaker.go:66-99`），同供应商多模型共享熔断状态。好处是避免同一故障源的重复探测开销；代价是一个模型故障会连带影响该供应商其他模型。这是可用性与故障隔离间的显式取舍。

### 4.2.3 遥测上报的可靠投递

**问题**：网关不能因为上报失败而阻塞请求，也不能丢数据。

**解法**：异步有界队列 + 批量发送 + 本地 spool 兜底。

| 机制 | 参数 | 位置 |
| --- | --- | --- |
| 队列容量 | 4096 | `telemetry/reporter.go:64` |
| 批量大小 | 50 | `telemetry/reporter.go:67` |
| 刷新间隔 | 2 秒 | `telemetry/reporter.go:70` |
| 请求超时 | 5 秒 | `telemetry/reporter.go:73` |
| 投递方式 | 非阻塞；队列满则丢弃并计数 | `telemetry/reporter.go:319-337` |
| 失败兜底 | 写本地 JSONL spool | `telemetry/reporter.go:527-537` |
| spool 上限 | 32 MiB，超出保留最新 80% | `telemetry/reporter.go:79, 664-696` |
| 补投 | 启动时一次性全量重放 | `telemetry/reporter.go:544-561` |
| 补投去重 | 依赖控制面按 `request_id/attempt_id` 幂等 | 控制面 `store/ingest.go:328-381` |

**值得肯定的设计**：spool 补投后**无论成功与否都清空文件**（`reporter.go:544-561`），依赖控制面幂等去重来保证正确性。这避免了"补投失败但文件已清"导致的数据丢失——因为重放是幂等的，清空是安全的。

**同样值得肯定**：spool 写入前只对 `ErrorCode` 做 PII 脱敏（`reporter.go:603-609`），说明本地磁盘落盘也纳入了合规范围。

### 4.2.4 迁移的可重复执行与漂移防护

**问题**：13 个迁移文件在多环境反复执行，如何保证一致性？

**解法**：自研迁移执行器 + SHA-256 校验和。

| 能力 | 实现 | 位置 |
| --- | --- | --- |
| 顺序执行 | 按文件名数字前缀排序，拒绝重复序号 | `store/migrate.go:37-83` |
| 连续性校验 | 版本号必须连续，否则拒绝 | `store/migrate.go:184-238` |
| 漂移检测 | 校验历史迁移的 SHA-256，变化则拒绝继续 | `store/migrate.go:110-118, 194, 206` |
| 原子性 | 单条迁移与版本登记在同一事务 | `store/migrate.go:240-276` |
| 状态查询 | `migrate-status` 子命令 | `cmd/controlplane/main.go:320-385` |

**对比 ORM 自动迁移**：手写 SQL 迁移给了精确的控制力与可审计性，代价是需人工维护。35 张表规模下这个代价可接受。

### 4.2.5 费用核算的价格版本化

**问题**：模型价格调整后，如何保证历史账单不被新价污染？

**解法**：价格版本化 + 按事件发生时间选取生效价格。

- 调价时自动版本号 = 本模型最大版本 + 1（`store/ingest.go:685-784`）；
- 关闭旧版本 `effective_to`，以 `(model_slug, price_version)` UPSERT 新版本；
- 成本核算时按**事件发生时间**选取生效价格（`lookupPrice`，`store/ingest.go:583-631`）。

这是财务系统的必需正确性保证，也是"口径唯一"原则在成本维度的体现。

### 4.2.6 前端侧已解决的问题

| 问题 | 解法 | 位置 |
| --- | --- | --- |
| 令牌过期打断操作 | 401 自动刷新并重放原请求 | `api/client.ts` |
| 刷新请求并发 | 共享同一刷新 Promise，避免并发刷新 | `api/client.ts` |
| 线上排障缺线索 | 请求 ID 前后端贯通：`newRequestId()` → `X-Request-Id` → 响应 `request_id` → `ApiError.requestId` | `client.ts:166, 112, 200` |
| 危险操作误触 | `useConfirm` Promise 化确认，`WorkspacePage` 的吊销/移除均需二次确认 | `hooks/useData.ts`、`WorkspacePage.tsx:475-485, 529-539` |
| 大列表卡顿 | 分页 + 后端 `limit + 1` 探测 | `components/Pager.tsx`、`hooks/useData.ts` |
| 跨页导航低效 | ⌘K 命令面板 | `components/CommandPalette.tsx` |
| 页面标题不一致 | `pageTitleFor` 与命令面板共用 `ALL_NAV_ITEMS` | `navConfig.ts:272-294` |
| 视图切换后企业不一致 | PlatformViewContext 统一承载 `activeTenantId` | `layouts/MainLayout.tsx` |
| 凭证明文反复暴露 | 明文仅在签发后一次性展示 | `WorkspacePage.tsx:178-179, 513` |
| 组件卸载后 setState | `cancelled` 标志 | `WorkspacePage.tsx:185-193` |

## 4.3 现存技术痛点

以下问题**均有代码实证**，按风险等级排序。

### 4.3.1 【高危】租户边界实现不一致

**事实**：后端有 4 个租户锁定函数，语义不完全一致。

| 变体 | 位置 | 语义 | 与基线是否一致 |
| --- | --- | --- | --- |
| `resolveQueryTenant`（基线） | `manage.go:888-915` | **先判权限，再解析参数** | 基线 |
| `resolveQueryTenant`（对账） | `reconciliation.go:331-356` | 同基线 | ✅ |
| `resolveConfigTenant` | `configcenter.go:536-548` | 调基线后再加一道 `tenantID==0 && !IsPlatformAdmin` 闸 | ✅ 更严 |
| `resolveIngestTenant` | `ingest.go:657-676` | **先解析，再校验** | ❌ 不一致 |

**后果**：`ingest.go` 中租户主体携带 `tenant_id=0` 时，`id != 0` 短路不成立（`id` 就是 0），流程直接走到返回 0，而 0 在下游语义是"不限租户"。这与管理侧 `manage.go:900-902` 注释中明确警告的"等于把全平台流水交出"是同一类问题。

**根因**：租户锁定逻辑被复制了 4 份，没有单一实现。

**修复方向**：抽取单一的 `resolveTenantScope(r, p)` 到 `internal/api/tenant.go`，四种场景统一调用；删除各自变体。

### 4.3.2 【高危】刷新令牌无吊销机制

**事实**：`api/auth.go:234-249` 在刷新时签发新的 access + refresh 一对，但**旧 refresh 令牌未作废**。全仓无 `refresh_token` 存储表、无黑名单、无 `jti`；`auth/token.go:153-159` 签发时**未设置 `jti`**。

**后果**：refresh 令牌泄露后，在其 168 小时 TTL 内可无限次换取新 access 令牌，用户被禁用（`status != "active"`，`auth.go:219-223`）或角色变更虽会被刷新流程重新查库覆盖，但**令牌本身仍在有效期内**。

**已具备的缓解**：刷新时会重新查库校验用户状态与权限（`auth.go:212-232`），因此权限回收能较快生效。但**会话级吊销**（强制下线）无任何手段。

**修复方向**：引入 `token_version` 列，`users` 表每次改密/禁用/强制下线时自增；令牌携带版本，校验时比对。无需 jti 黑名单表，成本极低。

### 4.3.3 【中高危】权限绑定依赖人工，漏写即失守

**事实**：92 条路由的权限绑定全部靠 handler 处显式调用 `guard(perm, handler)`（如 `manage.go:1038-1088`）。标准库 `ServeMux` 不提供路由元数据，也不存在编译期检查。

**风险**：新增路由时忘记 `guard`，该路由将**完全无鉴权**暴露。当前无自动化手段能发现此类遗漏——无路由表快照测试、无 OpenAPI 与实现的一致性校验。

**已存在的部分缓解**：SSO 三端点与登录/刷新路由确实需要公开，这类路由目前靠"写在不同的文件里"来区分（`api/sso.go`、`api/auth.go` 的公开段），没有显式的"公开路由"标记。

**修复方向**：
1. 引入 `publicRoutes` 白名单机制，未显式标记的路由默认要求认证（fail-secure 默认）；
2. 增加路由表快照测试：枚举所有注册路由及其权限码，与预期基线比对；
3. 或引入轻量路由框架以获得声明式中间件链。

### 4.3.4 【中危】前后端租户契约无类型保护

**事实**：3.4.3 节所述的"不传 vs 传 0"契约，靠注释与代码评审维持。前端 `queryString` 省略 `undefined` 的行为，是这条契约的唯一实现点。

**风险**：
- 后端若将"不传"语义改为"默认 0"，前端所有"查全部"请求会静默变为租户查询或 403；
- 后端若放宽 `tenant_id=0` 的校验，前端的"防误传"约定将失效；
- 4.3.1 的后端不一致，正是这条契约在服务端侧失守的实例。

**修复方向**：
1. **API 层契约测试**：对每个接受 `tenant_id` 的端点，自动化验证"租户主体传 0 → 403"、"租户主体不传 → 只见自身"、"平台管理员不传 → 可见全部"三条路径；
2. 前端引入 `buildTenantQuery(tenantId?: number)` 统一构造函数，禁止页面直接拼 `tenant_id`；
3. 更彻底的方案：后端不再接受 `tenant_id` 查询参数，改为由"平台管理员 + 显式开关"或独立的管理端点承载跨租户查询，从协议层消除歧义。

### 4.3.5 【中危】前端零测试 + 零 CI

**事实**：`web/` 下无任何测试文件、无 ESLint/Prettier 配置、无 CI 配置；约 3000 行 TSX 承载 14 个页面与 13 个 API 模块。

**影响**：
- `api/client.ts` 的 401 刷新重放、`queryString` 的空值省略、错误码映射等**关键基础设施逻辑**无任何回归保护；
- `Charts.tsx` 的数据转换（空数组、单点、全零）无测试；
- 任何重构都依赖人工逐页验证。

**修复方向（建议按此顺序）**：
1. **先测基础设施**：`api/client.ts` 的 `queryString` 与错误归一、`useData.ts` 的三个 Hook —— 这三处出错影响面最大，测试成本最低；
2. **再补关键路径 E2E**：登录 → 建策略 → 签发凭证 → 查看用量与成本（可用 Playwright 对 `runtime/` 中运行的控制面做黑盒测试）；
3. **CI 最小闭环**：GitHub Actions / Gitea Actions 中执行 `npm run build`（含 `tsc -b`）+ Go 侧 `go test ./...` + `tests/verify-*.ps1`；
4. **可选 ESLint**：仅启用 `react-hooks/exhaustive-deps` 与 `react-hooks/rules-of-hooks` 两条规则即可捕获最危险的一类前端 Bug（Hook 规则违背）——注意这会直接暴露 3.5.3 节所述的 `usePlatformView` try/catch 问题。

### 4.3.6 【中低危】遗留文件与死代码

| 项 | 证据 | 说明 |
| --- | --- | --- |
| `pages/TenantsPage.tsx` | 全仓仅在自身文件内被引用（Grep 命中仅 `TenantsPage.tsx:16,18`），无任何路由引入 | 遗留页面，租户管理已并入 `WorkspacePage` |
| `sso.ErrInvalidState` | `internal/sso/sso.go:50` 定义，全仓无调用 | 死代码；state 校验实际在 API 层用 Cookie 比对完成 |
| `config.ResolvePath` | `internal/config/config.go:48-56`，Grep 仅命中自身与测试 | 相对路径解析能力已实现但未接入 |
| `MainLayout` 的 `activeViewTenant` | Outlet context 中提供，但页面实际走 `usePlatformView()` | 双通道，理论上可能不一致 |

**修复方向**：清理死代码；对 `activeViewTenant` 做二选一——统一走 PlatformViewContext，或统一走 Outlet context。

### 4.3.7 【中低危】`usePlatformView` 的 Hook 规则违背

**事实**：`WorkspacePage.tsx:126-138` 在 `try/catch` 中调用 `usePlatformView()`。

当前写法在 React 19 之前不会触发运行时错误（Context 读取抛错发生在 Hook 调用之后的 `useContext` 内部，且 `useContext` 本身不抛异常——抛错的是消费方读取 `context` 的默认值缺失场景）。但：

- 它掩盖了"Provider 缺失"这一真实的配置错误，将其降级为静默 fallback；
- 若未来 Context 结构调整导致 Hook 调用顺序变化，React 会抛 "Rendered more hooks than during the previous render"，但错误信息指向 try/catch，难以定位；
- `eslint-plugin-react-hooks` 的 `rules-of-hooks` 规则会直接报错——这正是引入该 lint 规则的收益所在。

**修复方向**：在 `PlatformViewContext` 的 `createContext` 时提供完整的默认值对象（含 `platformView: false`、`activeTenantId: 0` 及空操作函数），使消费方无需 try/catch 即可安全读取。

### 4.3.8 【中低危】`api/types.ts` 单文件膨胀

**事实**：`api/types.ts` 承载 30+ 领域类型（`Agent`、`AgentAuditLog`、`AgentAuditStats`、`Budget`、`Policy`、`Credential`、`ConfigRevision`、`ReconciliationPeriod`、`Tenant`、`Department`、`Project`、`Application`、`Membership`、`Role`、`UsageEvent`、`CostRecord`、`Model`、`Provider`、`Deployment`、`ComponentInstance`、`AlertRule`、`AlertEvent`、`AuditLog` 等），且被所有页面与 API 模块共享。

**风险**：
- 修改任一类型会触发大范围类型检查，影响面难以评估；
- 多人协作时高频冲突；
- 无按领域分组的导航能力。

**修复方向**：按资源域拆分为 `api/types/{org,policy,usage,catalog,config,alert,agent,reconciliation}.ts`，保留 `api/types/index.ts` 作为统一 re-export 出口，**不改变任何调用方的 import 路径**——这样是纯结构调整、零破坏性。

### 4.3.9 【低危但影响体验】首屏未做代码分割

**事实**：13 条路由全部静态导入（`App.tsx`），`DashboardPage` / `Charts` / `ReconciliationPage` 均为重组件。产物 JS 298 KB 一次性加载。

**修复方向**：对 `DashboardPage`、`AnalyticsPage`、`ReconciliationPage`、`ConfigCenterPage`、`AgentGovernancePage` 使用 `React.lazy` + `Suspense`（配合已有的 `Charts.tsx` 骨架屏思路）。预期首屏 JS 降至 200 KB 以内。

### 4.3.10 【低危】配置校验覆盖不全

**事实**：`config.Validate()`（`internal/config/config.go:218-241`）仅 7 条规则，**不校验** `auth.refresh_ttl`、`sso.*`、`ingest.service_token`、`log.level`、`log.format`。

`auth.refresh_ttl <= 0` 只会在 `auth.NewTokenManager` 处才被拒（`auth/token.go:96-98`），错误信息不指向配置项。

`log.level` 非法值静默降级为 info（`cmd/controlplane/main.go:129-137`），无告警。

**修复方向**：把校验补全到 `Validate()`，错误信息带上完整配置路径（如 `auth.refresh_ttl`），使排障可直接定位。

### 4.3.11 【低危】密钥管理缺环境变量注入

**事实**：`config.go:96` 注释明确"生产环境必须由环境变量注入"，但**代码中未实现**。全仓 `os.Getenv` 仅出现在 `cmd/controlplane/main.go:428`（`EATC_BOOTSTRAP_PASSWORD`，仅 bootstrap-admin 子命令使用）。

`controlplane.yaml:28` 明文写着 `secret_key: "eatc-dev-secret-change-me"`。

**修复方向**：在 `config.Load()` 中实现 `EATC_AUTH_SECRET_KEY` / `EATC_AUTH_TOKEN_TTL` / `EATC_AUTH_REFRESH_TTL` / `EATC_INGEST_SERVICE_TOKEN` / `EATC_SSO_CLIENT_SECRET` 的覆盖逻辑（环境变量优先级高于 YAML），并在启动日志中输出"当前 secret_key 来源为环境变量"的提示（不输出值）。同时对默认值做生产环境检测：若 `secret_key` 仍为默认值且 `listen` 非回环地址，直接拒绝启动。

### 4.3.12 【低危】SSO 未校验 nonce

**事实**：`verifyIDToken`（`internal/sso/sso.go:260-339`）校验 `alg` / 签名 / `sub` / `iss` / `aud` / `exp`，**未校验 `nonce`**（全仓 Grep 在 sso 包与 api/sso.go 零命中）。

**风险**：id_token 重放。攻击者若能截获一次合法的 (id_token, state) 组合，可在有效期内重放。

**修复方向**：授权 URL 中加入随机 `nonce`，与 state 一并写入 HttpOnly Cookie；回调时同时校验 `payload.nonce == cookie.nonce`。改动量小，且与现有 state 机制同构。

### 4.3.13 【低危】数据面下发与静态兜底的边界缺口

**事实**：仅 `/api/v1/` 被显式兜底为 JSON 404（`server.go:202`）。`/api/v2/...`、`/api/xxx` 等路径会落到 `StaticHandler` → SPA 回落 → 返回 index.html（HTTP 200 HTML）。

**修复方向**：将兜底模式从 `/api/v1/` 改为 `/api/`（Go 1.22 ServeMux 支持前缀模式），并在 `StaticHandler` 内额外拒绝以 `/api/` 开头且未匹配任何路由的路径。

### 4.3.14 【低危】后台任务单一，长期运行有数据膨胀风险

**事实**：全仓仅 1 个周期性任务——预算告警评估，5 分钟周期（`internal/alerter/alerter.go:25`）。**无对账调度、无用量聚合任务、无过期凭证清理、无审计日志归档**。

**风险**：
- `usage_records` / `request_events` / `cost_records` / `audit_logs` 只增不减，长期运行后 PostgreSQL 膨胀，查询变慢；
- `api_credentials` 中 `expires_at` 已过期的凭证不会被自动标记为 expired；
- 对账需要人工触发导入，无周期化对账。

**修复方向**：增加每日凌晨的归档/清理任务（按 `occurred_at` 保留期分区删除或转冷表）、凭证状态刷新任务、以及按月的自动对账任务。归档策略需先与业务确认保留期。

### 4.3.15 【低危】部分模块缺少审计留痕

**事实**：审计写入覆盖 21 类动作（`manage.go:1020-1030` 的 `h.audit`、`ingest.go:692-702` 的 `h.auditIngest`、`reconciliation.go:372` 的 `h.auditReconciliation`）。但：

- `internal/api/org.go`（组织层级 CRUD）**无任何 audit 调用**，仅 `log.Info`（如 `org.go:140, 193, 245, 288, 312, 336`）；
- `internal/api/agents.go` **无 audit 写入**（仅有 `agent_audit_logs` 的查询）。

**评估**：组织层级变更（增删部门/项目/应用）属于高敏感操作，缺少留痕是审计缺口。智能体注册/禁用有 `agent_audit_logs` 表承接行为流水，但"谁在何时创建/禁用了哪个智能体"这一**管理动作**本身未进 `audit_logs`，形成了两种审计体系的割裂。

**修复方向**：`org.go` 与 `agents.go` 补齐 `h.audit` 调用；或明确设计文档说明"智能体治理走独立的 agent_audit_logs 体系，不进通用审计表"，并让审计查询页能聚合展示两类记录。

## 4.4 待优化方向与优先级建议

### 4.4.1 优先级矩阵

| 优先级 | 事项 | 涉及章节 | 预估影响 | 实施成本 |
| --- | --- | --- | --- | --- |
| **P0** | 统一租户边界实现（单一 `resolveTenantScope`） | 4.3.1 | 消除跨租户数据泄露风险 | 低（重构 + 契约测试） |
| **P0** | 密钥环境变量注入 + 默认值生产检测 | 4.3.11 | 避免默认密钥上生产 | 低 |
| **P1** | 引入 `token_version` 实现会话级吊销 | 4.3.2 | 满足"强制下线"与密钥轮换需求 | 中（表结构 + 校验路径） |
| **P1** | 租户参数契约测试 + 前端统一构造器 | 4.3.4 | 防止跨层契约漂移 | 中 |
| **P1** | 前端基础设施单测 + CI 最小闭环 | 4.3.5 | 建立回归防线 | 中 |
| **P1** | 路由默认鉴权 + 路由表快照测试 | 4.3.3 | 消除"漏写 guard"风险 | 中 |
| **P2** | SSO nonce 校验 | 4.3.12 | 消除 id_token 重放 | 低 |
| **P2** | 路由级代码分割 | 4.3.9 | 首屏体积优化 | 低 |
| **P2** | `api/types.ts` 按域拆分 | 4.3.8 | 降低协作冲突 | 低（纯结构调整） |
| **P2** | 修复 `usePlatformView` 的 Hook 规则违背 | 4.3.7 | 消除潜在渲染错误 | 低 |
| **P2** | 配置校验补全 + 错误信息带配置路径 | 4.3.10 | 提升排障效率 | 低 |
| **P3** | 后台归档/清理/对账调度任务 | 4.3.14 | 长期运行稳定性 | 中 |
| **P3** | 补齐 org/agents 审计留痕 | 4.3.15 | 审计完整性 | 低 |
| **P3** | 清理遗留文件与死代码 | 4.3.6 | 可维护性 | 低 |
| **P3** | `/api/` 全前缀 JSON 404 兜底 | 4.3.13 | 契约一致性 | 低 |

### 4.4.2 分阶段实施建议

**阶段一（安全基线，建议立即执行）**
聚焦 P0 两项 + P2 的 nonce 与 API 前缀兜底。共同特征是"改动面小、消除的是安全或正确性缺陷"。配套动作：为租户边界与密钥配置补上自动化验证，避免回归。

**阶段二（工程化防线）**
P1 三项。此阶段的产出应包含一条可运行的 CI 流水线，它既是质量门禁，也是后续所有改动的安全网。**建议在本阶段同时落地前端的三条基础设施单测**（`queryString`、错误归一、三个 Hook），它们投入最小、回报最高。

**阶段三（结构优化）**
P2 三项 + P3 的审计补全与死代码清理。均为不改变外部行为的内部重构，可与功能开发并行。

**阶段四（长期运行能力）**
P3 的后台任务体系。此项需要先与业务方确认数据保留期与对账周期，再动手。

### 4.4.3 评审需重点确认的开放问题

以下问题代码无法给出答案，需业务或架构决策：

1. **数据保留期**：用量、成本、审计日志各保留多久？是否需要冷热分层？
2. **对账周期**：账单导入是人工触发还是月度自动？上游账单格式是否稳定？
3. **令牌策略**：access 2 小时 / refresh 168 小时是否符合安全要求？是否需要"操作即踢下线"？
4. **多实例部署**：当前架构的控制面是否需要多副本？若需要，SSO 的 state 无服务端存储（依赖 Cookie）会成为限制，需改为 Redis 存储。
5. **熔断粒度**：按上游名称共享熔断状态是否可接受？是否需要细化到模型级？
6. **缓存口径**：`ESTIMATED` 事件保留历史真实用量并标注缓存口径（`telemetry/reporter.go:356-368`）——需确认业务侧对"缓存命中请求的成本归属"的预期。

---

# 附录 A 取证索引

## A.1 前端关键文件

| 主题 | 文件 |
| --- | --- |
| 路由与 Provider 装配 | `controlplane/web/src/App.tsx` |
| 布局、视图上下文、命令面板入口 | `controlplane/web/src/layouts/MainLayout.tsx`（`:137` Provider value 注释） |
| HTTP 封装、错误模型、请求 ID | `controlplane/web/src/api/client.ts`（`:112`、`:166`、`:200`） |
| 类型定义总集 | `controlplane/web/src/api/types.ts` |
| 认证上下文 | `controlplane/web/src/auth/AuthContext.tsx` |
| 权限码常量 | `controlplane/web/src/auth/permissions.ts` |
| 导航配置与可见性过滤 | `controlplane/web/src/config/navConfig.ts`（`:256-270` 过滤、`:272-294` 并集与标题） |
| 通用 Hook 族 | `controlplane/web/src/hooks/useData.ts` |
| 主体选项 Hook | `controlplane/web/src/hooks/useSubjectOptions.ts` |
| SVG 图表集 | `controlplane/web/src/components/Charts.tsx` |
| 组织与接入页（多模式参考实现） | `controlplane/web/src/pages/WorkspacePage.tsx`（`:126-145` 视图与权限、`:147-160` 状态、`:475-539` 操作） |
| 智能体治理页 | `controlplane/web/src/pages/AgentGovernancePage.tsx`（`:1-15` 头部约定注释） |
| 智能体 API（租户参数约定注释） | `controlplane/web/src/api/agents.ts`（`:10-14`） |
| 样式与设计令牌 | `controlplane/web/src/styles.css` |
| 构建配置 | `controlplane/web/vite.config.ts`、`tsconfig.json`、`package.json` |

## A.2 后端关键文件

| 主题 | 文件与位置 |
| --- | --- |
| 统一响应与错误码 | `controlplane/internal/api/response.go:24-53, 117-155` |
| 中间件与租户边界 | `controlplane/internal/api/middleware.go:64-98, 113-129, 145-176` |
| 租户锁定四变体 | `manage.go:888-915`、`reconciliation.go:331-356`、`configcenter.go:536-548`、`ingest.go:657-676` |
| 路由装配与静态兜底 | `controlplane/internal/api/server.go:88-202, 287-291` |
| SPA 回落与缓存头 | `controlplane/internal/api/static.go:20-66` |
| 前端嵌入 | `controlplane/web/embed.go:20-21`、`cmd/controlplane/main.go:266-278` |
| JWT 签发与校验 | `controlplane/internal/auth/token.go:12-22, 42-60, 153-163, 186-201` |
| argon2id 密码 | `controlplane/internal/auth/auth.go:32-43, 70-87, 113-148` |
| 32 权限点与判定 | `controlplane/internal/auth/rbac.go:8-99, 102-118, 133-168` |
| 登录与刷新 | `controlplane/internal/api/auth.go:76-173, 185-261` |
| SSO 实现 | `controlplane/internal/sso/sso.go:191-203, 260-339, 342-400`；`internal/api/sso.go:31-39, 63-70, 126-215, 218-275` |
| 配置加载与校验 | `controlplane/internal/config/config.go:48-56, 143-173, 188-212, 218-241`；`configs/controlplane.yaml` |
| 迁移执行器 | `controlplane/internal/store/migrate.go:37-83, 110-118, 184-276` |
| 摄取与成本 | `controlplane/internal/store/ingest.go:128-196, 328-538, 583-631, 685-784` |
| 权限查询 | `controlplane/internal/store/users.go:338-371` |
| 审计写入 | `controlplane/internal/api/manage.go:1020-1030`、`store/policy.go:653-669` |
| 后台告警评估 | `controlplane/internal/alerter/alerter.go:25, 49-74, 93-167` |
| 数据面下发 | `controlplane/internal/api/dataplane.go:40-60` |
| 网关主链路 | `gateway/internal/proxy/proxy.go:304-798` |
| 熔断器 | `gateway/internal/proxy/breaker.go:10-99` |
| 缓存编排 | `gateway/internal/proxy/cache_guard.go:105-218`；`gateway/internal/respcache/respcache.go:135-293` |
| 限流与规则热更新 | `gateway/internal/tplimit/limiter.go:88-118, 223-317, 353-405`；`source.go:60-141` |
| 额度原子操作 | `gateway/internal/quota/store.go:57-82, 112-208`；`scripts.go` |
| 遥测与 spool | `gateway/internal/telemetry/reporter.go:64-82, 245-337, 416-521, 527-561, 664-696` |
| 指标 | `gateway/internal/obsv/metrics.go:78-102, 251-264, 375-380` |
| 监控规则与看板 | `deploy/obsv-integration/prometheus-rules-eatc.yml`、`grafana-dashboard-eatc-overview.json` |
| 迁移 SQL | `controlplane/migrations/0001` ~ `0013`（35 张表） |
| 验证脚本 | `tests/verify-{chain,compat,controlplane,guard,quota,tenants}.ps1` |
| 部署脚本 | `scripts/{build,start-all,start-litellm,start-newapi,start-postgres,start-redis,start-mockupstream,setup-newapi-channel,backup-restore}.ps1` |

## A.3 组件版本

| 组件 | 版本 | 位置 |
| --- | --- | --- |
| New API | `v1.0.0-rc.53` | `deploy/newapi/new-api-v1.0.0-rc.53.exe` |
| LiteLLM Proxy | `1.113.1` | `runtime/litellm-venv/Lib/site-packages/litellm-1.113.1.dist-info/METADATA` |
| Redis | `7.4.0` | `runtime/redis/Redis-7.4.0-Windows-x64-msys2/` |
| PostgreSQL | `16.4` | `runtime/downloads/postgresql-16.4-win-x64.zip` |
| Go | `1.25.1` | `controlplane/go.mod:3`、`gateway/go.mod:3` |

---

**文档结束**

> 说明：本文档所有结论均来自对本仓库代码的直接取证，标注的行号对应取证时的代码状态。代码演进后行号可能偏移，评审时建议以文件名 + 符号名定位。
