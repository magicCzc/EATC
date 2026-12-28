# EATC — 企业级 AI 流量中心

> Enterprise AI Traffic Center：面向企业的私有化 AI 模型流量网关与治理控制面。
> 左手管流量——统一入口、模型路由与降级、限额熔断、预算硬上限；
> 右手管治理——多租户与凭证、智能体注册与熔断、对账报表、全链路审计。

---

## 一、这是什么

EATC 承担两个互补的角色，二者共享同一套租户与凭证体系：

1. **流量入口（数据面）**：业务应用只对接 EATC 一个地址，
   EATC 负责把请求路由到合适的模型，并在流量激增、上游故障、预算超限等情况下
   做出正确决策。
2. **治理控制面**：运营与财务通过控制台管理企业、凭证、额度、
   智能体身份与禁用熔断、对账报表导出与定时调度；
   治理决策通过数据面下发通道（禁用名单 / 凭证目录 / 策略规则）实时生效。

用生活化的比喻：**EATC 像是企业大楼的水电总管兼物业办公室**。
每个部门（业务应用）从总管取水（调用模型），
总管负责计量（Token 与成本）、限流（防止某部门把水龙头开太大）、
在水源故障时自动切换到备用水源（Fallback），
并且所有用水记录都带统一单号（request_id），出了事能一路查到源头；
物业办公室（控制台）则管入伙登记（租户与凭证）、
停水停电（智能体禁用熔断）、月底对账（对账报表）。

---

## 二、架构

```
                    ┌──────────────────────────────────────┐
   业务应用 ───────▶│  自研 Go 入口代理        :18080       │
                    │  · 统一入口与路由                       │
                    │  · request_id / attempt_id 注入        │
                    │  · 令牌桶限流 + 三态熔断                │
                    │  · 预算硬上限（Redis Lua 原子预占—结算）  │
                    │  · /healthz /readyz 探针              │
                    │  · Prometheus 指标暴露                 │
                    └───────────────┬──────────────────────┘
                                    │ metadata.request_id
                    ┌───────────────▼──────────────────────┐
                    │  New API v1.0.0-rc.53     :3000       │
                    │  渠道凭证层：渠道 / 令牌 / 日志          │
                    │  （不参与额度判定，见 ADR-001）        │
                    └───────────────┬──────────────────────┘
                    ┌───────────────▼──────────────────────┐
                    │  LiteLLM Proxy v1.113.1    :4000       │
                    │  供应商适配 / 路由 / 三层 Fallback      │
                    │  自定义回调 → 用量事件落盘              │
                    └───────────────┬──────────────────────┘
                    ┌───────────────▼──────────────────────┐
                    │  模型供应商（OpenAI 兼容）               │
                    └──────────────────────────────────────┘

   控制面 :8081  ←── HTTP 摄取通道（用量事件 / 成本落库）
     · 组织层级（企业/部门/项目/应用）与 RBAC
     · 策略与预算下发（额度规则 / TPM-RPM 策略，5 秒热更新）
     · 对账调度与差异定位、智能体治理、告警中心
     · React 控制台（构建产物 go:embed 进二进制，单文件部署）
```

### 为什么不用 Higress

Higress 数据面基于 Envoy，Envoy 已于 2023-08-31 终止官方 Windows 支持，
其 standalone 部署脚本强依赖 Docker。本项目约束是**本机源码运行、不使用 Docker**，
因此数据面入口层由自研 Go 代理平替。Higress 仍是生产形态的目标架构，
后续阶段做能力映射。

---

## 三、快速开始

### 前置条件

| 组件 | 版本 | 说明 |
|---|---|---|
| Go | 1.25+ | 编译入口代理与控制面 |
| Node.js | 20+ | 构建前端控制台 |
| Python | 3.12 | 运行 LiteLLM Proxy |
| uv | 最新 | 创建 Python 虚拟环境 |
| PostgreSQL | 16.4 | 控制面主数据库（脚本自动下载） |
| Redis | 7.4 | 额度层存储（脚本自动下载） |

### 1. 克隆并拉取外部组件

仓库只收录源码、脚本与配置模板。体积大的第三方二进制（New API 约 140MB、
PostgreSQL 约 300MB、Redis 约 10MB）不入库，按需下载：

```powershell
git clone https://github.com/magicCzc/EATC.git
cd EATC
powershell -ExecutionPolicy Bypass -File scripts\download-components.ps1
```

只下载单个组件：`-Component newapi` / `-Component redis` / `-Component postgres`。

### 2. 配置环境变量

仓库内 **不含任何明文密钥**。所有敏感配置通过环境变量注入，
YAML 里写成 `${变量名:-默认值}` 形式，未设置时回退到内置开发默认值（仅本机可用）。

```powershell
copy .env.example .env
# 编辑 .env 填入真实值
```

变量清单见 [.env.example](.env.example)，主要几项：

| 变量 | 用途 |
|---|---|
| `EATC_AUTH_SECRET_KEY` | 控制面令牌签名密钥，泄露即等于任意伪造访问令牌 |
| `EATC_INGEST_SERVICE_TOKEN` | 数据面上报服务令牌（网关与控制面必须同值） |
| `EATC_UPSTREAM_CREDENTIAL` | 网关转发到 New API 时使用的渠道凭证 |
| `EATC_DATABASE_DSN` | PostgreSQL 连接串（含账号密码） |
| `LITELLM_MASTER_KEY` | LiteLLM master key（New API 渠道密钥须与之一致） |

### 3. 准备 LiteLLM 虚拟环境（首次）

```powershell
uv venv --python 3.12 runtime\litellm-venv
& runtime\litellm-venv\Scripts\pip.exe install "litellm[proxy]==1.113.1"
```

### 4. 构建

```powershell
powershell -ExecutionPolicy Bypass -File scripts\build.ps1
```

产出 `runtime\gateway.exe`、`runtime\mockupstream.exe` 与 `runtime\bin\controlplane.exe`。
前端产物会被 `go:embed` 内嵌进控制面二进制，因此只需一个可执行文件即可部署。

### 5. 启动全栈

```powershell
powershell -ExecutionPolicy Bypass -File scripts\start-all.ps1
```

脚本按依赖顺序启动全部组件并等待就绪：PostgreSQL → Redis → 测试桩 → New API →
LiteLLM → 控制面 → 网关。已运行的组件会自动跳过（幂等），前端与二进制也会自动构建。
加 `-SkipBuild` 可跳过构建。

**手动分步启动**（各自独立终端）：

```powershell
# Redis（额度层存储，额度层启用时网关强依赖它）
powershell -ExecutionPolicy Bypass -File scripts\start-redis.ps1

# 协议测试桩（模型供应商替身）
runtime\mockupstream.exe -listen 127.0.0.1:4100

# New API
deploy\newapi\new-api-v1.0.0-rc.53.exe --port 3000 --log-dir runtime\logs

# LiteLLM（首次启动约 25 秒，需等就绪）
powershell -ExecutionPolicy Bypass -File scripts\start-litellm.ps1

# 控制面（监听 127.0.0.1:8081）
runtime\bin\controlplane.exe -config controlplane\configs\controlplane.yaml serve

# 入口代理（quota.enabled=true 时启动即连 Redis，连不上会拒绝启动）
runtime\gateway.exe -config gateway\configs\gateway.yaml
```

> **注意**：LiteLLM 启动时会尝试拉取远程价格表，网络不通时会重试 3 次
> （约 20 秒）后回退到本地备份表。**必须等就绪后再发起验证**，否则会得到 500。
>
> **IMPORTANT（2026-12-25 踩坑）**：新版 LiteLLM 拒绝弱 master key——
> 启动期直接退出且只有一行提示，表象是「上游 500 / do request failed」。
> `scripts\start-litellm.ps1` 已内置
> `LITELLM_DANGEROUSLY_PERMIT_WEAK_OR_UNSET_MASTER_KEY=true`；
> 手工启动时也必须带上这个环境变量，否则进程会静默死亡。

### 6. 初始化渠道与令牌（首次）

```powershell
powershell -ExecutionPolicy Bypass -File scripts\setup-newapi-channel.ps1
```

脚本会：登录 New API → 配置模型定价 → 创建 LiteLLM 渠道 → 测试连通性 →
清理同名旧令牌 → 创建业务令牌 → 落盘 `runtime\newapi-channel.json`。

执行完需要把渠道凭证写回环境变量（网关要靠它替换调用方凭证）：

```powershell
$state = Get-Content runtime\newapi-channel.json | ConvertFrom-Json
$env:EATC_UPSTREAM_CREDENTIAL = $state.appKey
```

### 7. 创建控制台管理员（全新库必经）

全新库里没有任何用户，而注册接口本身需要认证，
所以提供离线子命令直接写库：

```powershell
# 密码优先走环境变量，避免留在 shell 历史里
$env:EATC_BOOTSTRAP_PASSWORD = '你的强密码'
runtime\bin\controlplane.exe -config controlplane\configs\controlplane.yaml `
    bootstrap-admin -username admin
```

### 8. 验证

```powershell
powershell -ExecutionPolicy Bypass -File tests\verify-chain.ps1         # 四层链路 17 项断言
powershell -ExecutionPolicy Bypass -File tests\verify-guard.ps1         # 限流熔断 8 项断言
powershell -ExecutionPolicy Bypass -File tests\verify-compat.ps1        # Function Calling / 错误码 / 超时 26 项
powershell -ExecutionPolicy Bypass -File tests\verify-quota.ps1         # 额度硬上限 23 项断言（需 Redis）
powershell -ExecutionPolicy Bypass -File tests\verify-tenants.ps1       # 多租户动态配额 10 项断言（需 Redis）
powershell -ExecutionPolicy Bypass -File tests\verify-controlplane.ps1  # 控制面端到端断言（需 PostgreSQL）
powershell -ExecutionPolicy Bypass -File tests\e2e-ingest.ps1            # 数据面事件落库端到端（17 项断言）
powershell -ExecutionPolicy Bypass -File tests\verify-dataplane-rules.ps1 # 额度规则下发链路（25 项断言）
powershell -ExecutionPolicy Bypass -File tests\verify-policy-rules.ps1    # TPM/RPM 策略限流端到端（17 项断言）
```

### 9. 前端开发模式（可选）

```powershell
cd controlplane\web
npm install
npm run dev      # http://127.0.0.1:5173，/api 自动代理到 127.0.0.1:8081
```

---

## 四、目录结构

```
EATC/
├── gateway/                            自研 Go 入口代理（数据面）
│   ├── cmd/gateway/main.go             程序入口
│   ├── internal/
│   │   ├── config/                     配置加载与校验（含 ${VAR} 环境变量展开）
│   │   ├── proxy/                      转发、限流、熔断、ID 体系、额度守卫
│   │   │   ├── proxy.go                核心转发逻辑（预占→转发→结算/释放编排）
│   │   │   ├── quota_guard.go          额度守卫（预占/结算/释放/fail-open-close）
│   │   │   ├── cache_guard.go          响应缓存接入（命中回放/未命中回填/零结算遥测）
│   │   │   ├── openai_error.go         数据面 OpenAI 形状错误体
│   │   │   ├── requestid.go            request_id / attempt_id / consumer
│   │   │   ├── limiter.go              令牌桶限流
│   │   │   └── breaker.go              三态熔断
│   │   ├── quota/                      额度层（PRD 预算硬上限）
│   │   │   ├── scripts/*.lua           reserve/settle/release/reclaim 原子脚本
│   │   │   │                           + *_chain.lua 链路原子脚本（四层聚合预算）
│   │   │   ├── store.go                Redis Store（EVALSHA + NOSCRIPT 自愈；ChainStore 多桶原子预占）
│   │   │   ├── types.go                Scope / Reservation / 加权计费 / ChainBucket
│   │   │   ├── registry.go             租户规则注册表（快照热更新 + 坏文件保护 + ApplyRules）
│   │   │   ├── httpsource.go           控制面规则源（rules_source=api，周期拉取热更新）
│   │   │   └── store_test.go           语义单测（含链路脚本集成测试与并发不超限）
│   │   ├── telemetry/                  用量事件上报（异步批量 + 本地 spool 兜底）
│   │   ├── redisx/                     Redis 客户端封装（脚本自愈/key 构造）
│   │   ├── respcache/                  精确键响应缓存（P2-2 成本优化层）
│   │   ├── guardrails/                 PII 脱敏护栏（P2-3 平台存储面）
│   │   └── obsv/                       Prometheus 指标
│   └── configs/
│       ├── gateway.yaml                主配置
│       └── gateway-guard.yaml          限流熔断验证专用配置
├── controlplane/                       自研 Go 控制面（管理端）
│   ├── cmd/controlplane/main.go        程序入口（serve / migrate / migrate-status / bootstrap-admin）
│   ├── internal/
│   │   ├── config/                     配置加载与校验（含 ${VAR} 环境变量展开）
│   │   ├── auth/                       认证核心（argon2id 哈希 / HS256 JWT / 权限判定）
│   │   ├── api/                        HTTP 层（统一返回结构、健康检查、认证、组织 CRUD、管理端查询）
│   │   ├── sso/                        OIDC 客户端（发现文档/JWKS RS256 验签/授权码交换）
│   │   ├── guardrails/                 PII 脱敏护栏（与网关侧同构，独立 module 故复制）
│   │   ├── store/                      PostgreSQL 存储层 + 迁移执行器 + 用户/角色/成员关系
│   │   ├── reconciler/                 对账定时调度器
│   │   └── alerter/                    告警规则引擎
│   ├── web/                            前端控制台（React + Vite + TypeScript，13 个功能页）
│   │   ├── embed.go                    go:embed 内嵌 dist 构建产物
│   │   └── dist/                       构建产物（npm run build 生成，仓库只留 .gitkeep 占位）
│   ├── migrations/                     迁移脚本（17 个，内嵌进可执行文件）
│   └── configs/controlplane.yaml       控制面配置
├── deploy/
│   ├── litellm/
│   │   ├── config.yaml                 LiteLLM 配置（模型组 + Fallback）
│   │   └── eATC_callbacks.py           用量事件回调 + 请求 ID 回写
│   ├── newapi/                         New API 可执行文件（由 download-components.ps1 下载）
│   ├── redis/redis.conf                Redis 配置（noeviction 是额度正确性的硬要求）
│   ├── quota/tenants.yaml              多租户额度规则（file 模式下发；api 模式下退化为兜底）
│   └── obsv-integration/               对接现有监控栈的配置（不含组件本体）
│       ├── README.md                   接入步骤 + 指标口径说明
│       ├── prometheus-rules-eatc.yml   记录规则（PRD 六维度）
│       └── grafana-dashboard-eatc-overview.json  总览看板
├── scripts/
│   ├── download-components.ps1         外部组件下载（New API / Redis / PostgreSQL）
│   ├── build.ps1                       构建
│   ├── start-all.ps1                   一键启动全栈（按依赖顺序，自动等就绪）
│   ├── setup-newapi-channel.ps1        渠道与令牌初始化
│   ├── start-postgres.ps1              PostgreSQL 启停
│   ├── start-redis.ps1                 Redis 启停
│   ├── start-litellm.ps1               LiteLLM 启动（含必需环境变量）
│   ├── start-newapi.ps1                New API 启动（工作目录固定到 runtime/newapi）
│   ├── start-mockupstream.ps1          测试桩启动
│   └── backup-restore.ps1              控制面数据库备份与恢复
├── tests/
│   ├── mockupstream/                   协议测试桩（供应商替身）
│   ├── oidcmock/                       Mock OIDC IdP（SSO 本地验证）
│   ├── verify-*.ps1                    各链路验证脚本
│   ├── e2e-ingest.ps1                  数据面事件落库端到端
│   ├── sql/                            测试用 SQL（种子数据、修正脚本）
│   └── fixtures/                       测试用请求样例
├── docs/
│   ├── 项目深度评审报告.md              两轮深度评审（含联网行业对标）
│   ├── EATC-架构技术评审文档.md          面向大厂技术专家的架构分析底稿
│   ├── PRD-HLD-基线对照.md              PRD 要求逐条对照实现状态
│   ├── 架构决策-ADR-001-组件定位.md      组件定位与额度归属决策
│   ├── Phase0-组件调研报告.md           组件能力与接口调研（含实测结论）
│   ├── Phase0-验证报告.md               Phase 0 实测证据与踩坑记录
│   └── fde/                            FDE 交付包（调研/部署/接入/验收/交接）
├── runtime/                            运行期产物（不入库，见 .gitignore）
├── .env.example                        环境变量模板
└── go.work                             Go 多模块工作区
```

---

## 五、核心设计要点

### 5.1 统一请求标识

三层 ID，职责严格区分，不可混用：

| ID | 层级 | 稳定性 | 用途 | 参与额度 |
|---|---|---|---|---|
| `request_id` | 逻辑请求 | 跨尝试稳定 | 观测、对账、日志关联 | 否 |
| `attempt_id` | 单次尝试 | 每次打上游唯一 | **额度预占幂等键** | 是 |
| `consumer` | 消费方 | 稳定（凭证哈希） | 租户/令牌维度 | 是 |

**attempt_id 为什么必需**：网关遇 429/5xx 会重试。若额度按 `request_id` 预占，
第二次命中幂等不扣额度，但上游照样真实消耗 —— 账上记 1 倍、上游花 N 倍，静默超卖。

**为什么幂等键要绑定 consumer**：客户端可任意设置 `x-request-id`，
直接当幂等键则重复提交同一 id 就能反复获得免费额度。

### 5.2 跨组件关联走 metadata 而非 HTTP 头

New API 强制自生成 `X-Oneapi-Request-Id`，不采纳客户端传入，
也不把自定义头转发给上游 —— **HTTP 头透传路径不通**。

因此统一 ID 走**请求体 `metadata.request_id`**：这是 OpenAI 兼容协议的标准透传字段，
New API 的 OpenAI 适配器不拦截不改写，LiteLLM 也能从 `litellm_params.metadata` 读出。

实测链路（四层同一 ID）：

| 层 | 位置 | 值 |
|---|---|---|
| 入口代理 | 响应头 `X-Request-Id` | `req_e2e_ns_101` |
| New API | `logs.upstream_request_id` | `req_e2e_ns_101` |
| LiteLLM | 用量事件 `request_id` | `req_e2e_ns_101` |
| LiteLLM | 用量事件 `upstream_request_id` | `mockup-1797822625117644900`（供应商侧） |

### 5.3 额度硬上限

PRD 硬约束：**预算上限必须在请求路径做可靠的额度预留或原子检查**。

New API 的 `PreConsumeBilling` 是「信任旁路 + 事后补扣」，
对余额充足的账号直接跳过预扣 —— 而企业客户恰恰余额充足、调用量大，
最该被保护的客户成了唯一被跳过保护的客户。

因此额度层由自研 **quota sidecar + Redis Lua 原子预占—结算**承担，
New API 降级为渠道凭证层。详见 `docs/架构决策-ADR-001-组件定位.md`。

**完整闭环**（`gateway/internal/quota` + `gateway/internal/proxy/quota_guard.go`）：

```
请求进入 → 元信息采集（模型名/max_tokens/请求体大小）
        → 额度预占（Redis Lua 原子脚本，幂等键 = consumer|attempt_id）
        → 不够 → 429 insufficient_quota（OpenAI 形状错误体）
        → 够   → 冻结额度 → 转发上游
        → 成功且有真实 usage → 按真实 Token 加权结算（多退少补）
        → 上游失败（4xx/5xx）→ 全额释放预占
        → 成功但无 usage → 保持冻结，由回收脚本按 deadline 归还
```

关键语义（都有测试锚定，`internal/quota/store_test.go` 14 项 + `tests/verify-quota.ps1` 23 项）：

- **预占发生在转发之前**——额度不足时上游根本不会被调用（端到端验证过）。
- **结算只用上游返回的真实 usage**，绝不用估算值；无 usage 时宁可冻结待回收。
- **实际用量 > 预占时多消耗部分记账**（不只退还），否则账本替租户免单。
- **幂等键绑定 consumer**，客户端伪造 `x-request-id` 无法重复领取免费额度。
- **Redis 故障默认 fail-close**（拒绝请求），预算硬约束优先于可用性。
- **悬挂预占回收**：进程崩溃遗留的冻结额度按 deadline 扫描归还。

Redis 硬要求（见 [deploy/redis/redis.conf](deploy/redis/redis.conf)）：
`maxmemory-policy noeviction`（配额计数器被 LRU 驱逐 = 配额凭空重置 = 超卖）、
`appendonly yes`（重启不丢已冻结额度）。

**多租户动态配额**（`gateway/internal/quota/registry.go` + [deploy/quota/tenants.yaml](deploy/quota/tenants.yaml)）：

- 按消费方凭证哈希（`auth:<FNV-1a>`）精确匹配租户规则，
  每个租户在 Redis 里是独立 hash tag 桶，限额互不影响。
- **凭证只存哈希不存明文**（PRD 硬约束），setup 脚本自动注册。
- **规则来源**：`quota.rules_source: api`——
  控制面 `GET /api/v1/dataplane/quota-rules` 按 budgets 表 + 生效凭证 +
  组织链实时装配下发，网关 5 秒轮询整体替换快照（失败沿用旧规则）；
  **控制台改预算 → 网关 5 秒内生效**（E2E 已验证）。
  tenants.yaml 退化为「控制面不可用时的兜底基线」，不再承载租户明细。
- **热更新**：api 模式轮询 5 秒；file 模式 mtime 轮询 2 秒感知，改限额无需重启网关；
  **坏文件保护**：解析失败沿用旧快照，不清空线上规则。
- 未注册消费方落 default 兜底规则；`class_limits` 支持按请求类别
  （chat / embedding / rerank）分设限额。
- 策略每请求解析一次并贯穿预占→结算→释放，杜绝热更新竞态导致跨桶记账。

### 5.4 数据面事件摄取通道

网关**不直连 PostgreSQL**，而是通过 HTTP 把用量事件上报到控制面（`ADR-001` 的
「组件间必须经独立 Adapter 交互」原则）。这条通道由三部分构成：

| 环节 | 位置 | 说明 |
|---|---|---|
| 采集与上报 | `gateway/internal/telemetry` | 异步批量上报，不阻塞响应路径；失败落本地 spool 文件，重启自动补投 |
| 摄取入口 | `POST /api/v1/ingest/events` | 独立服务令牌认证（`X-Eatc-Service-Token`），恒定时间比较 |
| 落库与核算 | `controlplane/internal/store/ingest.go` | 写 `request_events` / `usage_records` / `cost_records` 三表 |

**为什么走 HTTP 而不是直连数据库**：

- 网关保持零数据库依赖（`go.mod` 里没有 pgx），故障面更小；
- 租户归属要查 `api_credentials` 表（控制面数据），网关侧没有这份数据；
- 控制面是主数据库的唯一 owner，网关直连会破坏数据所有权边界。

**consumer 哈希同源契约**（跨进程一致性的关键）：数据面用 FNV-1a64 对
Authorization 头的**原始值**（如 `"Bearer sk-xxx"`）求哈希，输出 `auth:<hex>`；
控制面 `api_credentials.key_hash` 存同算法同输入的哈希（不带 `auth:` 前缀）。
两边任何一侧改了算法或输入格式，租户归属就会静默失效。

**幂等三约束**：请求事件按 `request_id`、用量按 `attempt_id`、成本按 `usage_id`
唯一，重复上报不会重复计费。

**降级原则**（数据真实性底线）：

- `measurement_type` 非 `ACTUAL` 一律降级为 `UNKNOWN` 且 Token 置零；
- 没匹配到生效价格时**不写** `cost_records`（成本为空，不猜）；
- 被拒绝（`rejected`）的事件只写 `request_events`，不产生用量与成本。

### 5.5 策略限流（TPM/RPM）

控制面把 `published` 策略装配为凭证级规则集，
网关经 `GET /api/v1/dataplane/policy-rules`（同一服务令牌，fail-close）周期拉取热更新；
网关侧以 Redis Lua 滑动窗口执行，到达时按请求预估做准入，响应后按真实 usage 结算入窗
（拒绝的请求不进窗口）。配置见 `gateway/configs/gateway.yaml` 的 `policy_rules` 段：
`fail_open: true` 时 Redis 故障放行（可用性优先），改 `false` 则故障拒绝（约束优先）。
draft 策略不下发（发布闸门）；deny 规则为终态 403，优先于窗口检查。
端到端验证：`tests/verify-policy-rules.ps1`（17 项断言，需全栈运行）。

### 5.6 精确键响应缓存

对非流式、确定性参数（`temperature<=0`、`n=1`）的 `chat/completions` 请求，
用 `SHA-256(模型 + 归一化请求体)` 做键缓存完整响应快照（含 usage），
键按消费方哈希隔离——跨租户绝不共享。命中直接回放（响应头 `X-Eatc-Cache: HIT`），
跳过上游推理与额度预占（零结算）；遥测照常上报，
`measurement=ESTIMATED`、`cached_tokens=输入 token`（成本核算按缓存口径，
不重复计费）。三条红线：流式/非确定性请求绝不缓存；只缓存带真实 usage
的 2xx 响应（绝不伪造）；Redis 故障自动降级为全量回源（成本优化失效
≠ 业务失效）。

### 5.7 PII 脱敏护栏

错误信息回显是 PII 落入平台存储的主要通道——上游把请求原文拼进错误消息
（如「invalid content: <原文>」）、账单解析失败回显原始行内容，
这些文本会写进网关日志、遥测 spool 兜底文件、对账 `last_error`。
护栏（`guardrails` 包，网关与控制面各一份同构实现）在三个出口统一脱敏：
① 网关 `上游返回错误` 日志的 `detail` 字段（附 `pii_hits` 计数）；
② 遥测事件 `ErrorCode` 落 spool 前；③ 控制面对账 unparsed 细节（API 返回与
`last_error` 落库双出口）。识别规则：手机号（11 位形状 + 数字边界检查）与
18 位身份证（行政区划码 + 日期形状 + GB 11643-1999 校验位验证，不通过不动——
避免误伤订单号/时间戳）；12 位以上连续数字串绝不误切。

**边界**：只保护平台存储面，业务方与模型之间的原文一律不动。

### 5.8 SSO 单点登录

企业用户可用自有 IdP（企业微信/钉钉/Azure AD/Keycloak 等任何 OIDC 兼容方）
登录控制台。三端点：`GET /api/v1/auth/sso/status`（前端探测是否显示按钮）、
`GET /api/v1/auth/sso/login`（生成 state 写 HttpOnly cookie 后 302 跳 IdP）、
`GET /api/v1/auth/sso/callback`（验 state → 授权码换 id_token →
JWKS RS256 验签 + iss/aud/exp 校验 + alg 白名单防混淆 →
JIT 建号 → 签发自有 JWT）。

**会话融合**：SSO 只回答「你是谁」，验证通过后控制面签发自有 JWT，
与密码登录完全同构——RBAC/租户边界/前端刷新机制零改动，IdP token 绝不透传给前端。

**JIT 自动开通**：首次登录按 `(issuer, subject)` 自动建号（`sso_identities` 表绑定，
无本地密码），挂配置指定的默认租户与角色
（`sso.default_tenant_slug` / `default_role_slug`）；二次登录复用绑定不再新建。

安全细节：state 一次性使用（回调后立即清 cookie，重放拒绝）；授权码一次性；
token 经 URL fragment 交付（不进服务器日志与 Referer）。
本地验证用 `tests/oidcmock`（自建 mock OIDC IdP，
完整实现发现文档/JWKS/授权/令牌端点）。

### 5.9 配置的环境变量注入

配置文件里所有敏感字段写成 `${VAR}` 或 `${VAR:-默认值}`：

```yaml
auth:
  secret_key: "${EATC_AUTH_SECRET_KEY:-eatc-dev-secret-change-me}"
```

加载顺序：**环境变量 > YAML 展开值 > 内置默认值**。
未注入时使用内置开发默认值并在 stderr 打印 WARN 提示。

---

## 六、可观测性

网关自身只做一件事：**把 PRD 要求的监控维度，以标准 Prometheus 格式从 `/metrics` 暴露出去**。

监控栈（Prometheus / Grafana / Loki / OTel Collector）用你现有的即可，网关不绑定任何一家。
接入所需的规则组与看板已备好，见 [deploy/obsv-integration](deploy/obsv-integration/README.md)。

### PRD 六个维度 → 指标对照

| PRD 监控维度 | 指标 | 记录规则 |
|---|---|---|
| 上游可用性 | `eatc_gateway_request_total` | `eatc:upstream_availability_ratio:5m` |
| 错误率 | `eatc_gateway_request_total{status=~"5.."}` | `eatc:upstream_error_ratio:5m` |
| 延迟分位 | `eatc_gateway_request_duration_seconds_bucket` | `eatc:request_duration:p95:5m` / `p99` |
| Token 消耗速率 | `eatc_gateway_token_usage_total` | `eatc:token_input_per_second:5m` |
| 缓存命中率 | `eatc_gateway_token_usage_total{direction="cached"}` | `eatc:cache_hit_ratio:5m` |
| 并发连接数 | `eatc_gateway_in_flight_requests` | `eatc:in_flight_requests` |

### 数据真实性

PRD 明确要求「不允许伪造监控数据」。网关侧的三条底线：

- **Token 数取自上游返回的真实 `usage` 字段**，
  上游没返回就不记，而不是用估算值补齐。
- **首 token 延迟只在真正写出过响应字节时观测**，
  非流式响应不计入（它的首字节即全部内容，记进去会污染分位数）。
- **缓存命中率的分母是实测输入 Token**，上游未报告缓存命中时为 0，不做补值。

### 网关探针语义

网关提供两个**无需认证**的探针端点，语义严格区分：

| 端点 | 检查内容 | 失败含义 |
|---|---|---|
| `/healthz` | 只看进程是否活着 | 进程挂了，需要重启 |
| `/readyz` | 进程活着 **且** 额度层（Redis）可用 | 实例应退出流量 |

**为什么要分开**：`/healthz` 如果也检查 Redis，Redis 一抖就会把实例标记成不健康并触发重启；
但额度层本来就是 fail-close 的，重启也救不回来——重启反而丢掉了已冻结的预占额度。
所以存活与就绪必须分开：重启策略看 `/healthz`，流量调度看 `/readyz`。

实测：停掉 Redis 后 `/healthz` 仍返 200，`/readyz` 转 503；Redis 恢复后自动回到 200。

---

## 七、当前进度

| 阶段 | 状态 | 说明 |
|---|---|---|
| Phase 0 组件调研 | 完成 | 三大组件能力、接口、限制摸清 |
| Phase 0 本机验证 | 完成 | 四层链路贯通，request_id 全链路关联 |
| 架构决策 | 完成 | ADR-001 组件定位与额度归属 |
| 网关侧指标补齐 | 完成 | Token 速率、并发数、首 token 延迟、缓存命中 |
| PRD/HLD 基线 | 完成 | PRD 要求逐条对照实现状态 |
| quota sidecar 额度层 | 完成 | Lua 原子预占—结算—释放—回收 |
| 多租户动态配额 | 完成 | 租户注册表（凭证哈希规则 + 热更新 + 坏文件保护） |
| 控制面骨架 | 完成 | Go 服务 + PostgreSQL Schema（17 个迁移）+ 迁移执行器 + 组织 CRUD |
| 登录认证 + RBAC | 完成 | argon2id 密码哈希 + HS256 JWT + 26 权限点 / 3 内置角色 + 认证/权限/租户边界三层中间件 + `bootstrap-admin` 初始化子命令 |
| 管理端查询 API | 完成 | 概览/用量统计/调用流水/成本明细/策略 CRUD + 发布/预算 upsert/成员增删/模型资源/审计日志 |
| 前端控制台 | 完成 | React + Vite + TypeScript，13 个页面；构建产物经 go:embed 内嵌进二进制，单文件部署；写操作按权限码显隐 |
| 组织层级前端闭环 | 完成 | 「组织架构」页（部门→项目→应用三级树增删）；策略/预算页主体换成真实下拉 |
| 数据面事件落库 | 完成 | 网关异步批量上报 → 控制面摄取 API → `request_events`/`usage_records`/`cost_records` 三表 |
| 凭证与价格管理 | 完成 | 凭证签发/查询/吊销（明文密钥一次性返回）+ 模型价格版本化管理 |
| 模型目录写接口 | 完成 | `providers`/`models`/`model_deployments` 三层增改删 API + 前端页面 |
| token 自动续期 | 完成 | 401 自动用刷新令牌换新令牌并重放原请求 |
| 策略与额度下发 | 完成 | 控制面装配 → 数据面 5 秒热更新（额度规则 + TPM/RPM 策略） |
| 四层层级预算 | 完成 | 部门→项目→应用聚合的 Lua 链路原子脚本 |
| 组件实例管理 | 完成 | `component_instances` CRUD + 前端「组件管理」页；版本号禁止 `latest` |
| 对账与成本 | 完成 | 定时调度拉取外部账单比对 + 差异定位 + 报表导出 |
| 智能体治理 | 完成 | 智能体注册、身份映射与禁用熔断 |
| 告警中心 | 完成 | 告警规则分级、触发与处置闭环 |
| SSO 单点登录 | 完成 | OIDC 授权码流程 + JIT 建号 + 会话融合 |
| 分析洞察 | 完成 | `/api/v1/analytics/overview` 聚合接口 + 独立「分析洞察」页 |
| 配置中心 | 完成 | 组件配置集中托管与下发 |
| 影子策略 | 完成 | `policy_shadow` 表支撑策略灰度对照 |
| 供应链视图 | 完成 | 供应商/模型/部署三层资源的可视化 |
| 版本控制与开源 | 完成 | `git init` + 公开仓库 + 密钥全量脱敏 + 大体积产物移出版本库 |

详细评审与后续路线图见 [docs/项目深度评审报告.md](docs/项目深度评审报告.md)。

---

## 八、注意事项

- **PowerShell 5 编码**：`.ps1` 必须存为 **UTF-8 with BOM**；
  读 JSON/日志必须显式 `[System.IO.File]::ReadAllText($path, [System.Text.Encoding]::UTF8)`，
  默认的 `Get-Content` 按 GBK 读会破坏中文导致解析失败。
- **凭据不内联命令行**：用 `$env:` 传参，避免被安全策略拦截。
- **仓库零明文密钥**：新增敏感配置时一律写 `${VAR:-默认值}`，
  并在 `.env.example` 补一行；不要把真实值写回 YAML 或脚本。
- **LiteLLM 回调挂载**：必须写在 `litellm_settings.callbacks` 且指向**模块级实例**
  （`proxy_handler_instance = EATCUsageSink()`），挂在 `success_callback` 会被静默跳过。
- **New API 模型定价**：调用前必须配 `ModelRatio`，
  不要用自用模式绕过（会跳过计费，与预算硬约束冲突）。
- **原生进程的 `-flag=value` 写法**：PowerShell 5 会把 `-config.file` 截断成 `-config`，
  启动第三方组件时一律用 `--flag=value` 形式。
- **msys2 版 redis-cli 的花括号坑（实测踩坑）**：msys2 运行时对程序参数做 bash 风格
  花括号展开，`eatc:q:{tenant}:bucket:x` 会被剥成 `eatc:q:tenant:bucket:x`——
  而网关写入的是带花括号的 hash tag key。用 redis-cli 检查额度 key 必须转义：
  `\{tenant\}`（翻倍花括号 `{{a}}` 无效，会被全部剥掉）。
- **PostgreSQL 不能跑在含中文的路径下（实测踩坑）**：Windows 版 PG 处理命令行参数时
  用系统 ANSI 代码页（本机 GBK），项目路径里的中文其字节被当 UTF-8 解析，
  直接报 `FATAL: invalid byte sequence for encoding "UTF8"`。`subst` 映射盘符也无效
  （同样是 ANSI 传参）。**二进制目录与数据目录都必须避开非 ASCII 字符**，
  本项目统一放在 `%USERPROFILE%\.cache\EATC\postgres`。
- **PG 的 `LANG` 环境变量**：`LANG=zh_CN.UTF-8` 会被 PG 映射到 GBK 编码，
  与 `-E UTF8` 冲突。启动脚本会清掉 `LANG`/`LC_*`，并用 `--no-locale` 禁用 locale 推导。
- **PS 5 的 `Invoke-WebRequest` 丢错误响应体**：非 2xx 时它会提前消费并丢弃 body，
  导致断言读不到 `code` 字段。验证脚本改用 .NET `HttpWebRequest`，
  成功与失败两条路径都能拿到完整 body。
- **PS 5 的 `initdb` 参数写法**：`-U/-A/-E` 必须用位置参数形式，
  `--flag=value` 会被 PG 自己的参数解析截断。
- **Go 的 `flag` 包遇到非 flag 参数就停止解析（实测踩坑）**：`flag.Parse(os.Args[2:])`
  会把 `-config` 的路径值当成位置参数，导致后面的 `-username` 被静默忽略。
  子命令参数必须从**子命令名之后**开始解析（本项目用 `subcommandArgs()` 提取）。
- **PostgreSQL 的 UNIQUE 约束对 NULL 不生效**：平台级成员关系（`tenant_id IS NULL`）
  不受 `(user_id,tenant_id,role_id)` 唯一约束保护，必须在存储层**显式查重**，
  否则重复调用会插入多条。删除时用 `IS NOT DISTINCT FROM` 才能匹配 NULL。
- **psql 扫 NULL 到 `*int64` 会报错**：查询 `tenant_id` 时要用
  `COALESCE(m.tenant_id, 0)` 转成非空值再扫进 Go 指针。
- **PS 5 的断言函数参数类型**：`[bool]$Condition` 遇到 `$null` 会抛参数绑定异常，
  把「断言失败」变成「脚本崩在断言上」。应声明为 `[AllowNull()]$Condition`，
  由 `if ($Condition)` 自行判断。
- **Go 1.22 ServeMux 的模式冲突规则（实测踩坑）**：`"GET /"` 与 `"/api/v1/"`
  会冲突并 panic（`multiple registrations for GET /`）——Go 规定「路径更泛但方法更少」
  的模式与既有模式互斥。前端静态资源要注册成不带方法限制的 `"/"`，
  且静态处理器内部自己挡掉非 GET/HEAD 请求。
- **SPA 回落不能吞掉 API 404**：前端静态处理器挂在 `"/"` 上，
  所以未匹配的 `/api/v1/xxx` 必须由 API 兜底路由更早接管，
  否则前端会拿到 index.html 而不是 JSON 错误体（验证脚本专门断言了这一点）。
- **PowerShell 5 发送中文 JSON 会乱码**：`Invoke-WebRequest` 的 `-Body` 默认按
  ANSI 编码，中文字段会变成 `????` 落库。浏览器与 .NET `HttpWebRequest` 不受影响；
  验证脚本因此统一用 ASCII 字段名。
- **Go 结构体没加 json tag 时返回的是字段名原样**（`KeyPrefix` 而非 `key_prefix`），
  前端按 snake_case 读会拿到 `undefined`，表现为「表格全空」「状态误判」。
  对外暴露的响应结构体必须显式写 json tag。
- **`jsonb` 列只接受合法 JSON**：审计日志的 `detail` 是 jsonb，
  传纯文本（如 `"version=1"`）会报 `invalid input syntax for type json`。
  存储层统一做规整：空值写 `{}`，合法 JSON 原样保留，其余包装成 JSON 字符串。
- **`go:embed` 在编译期固化前端产物**：改了前端必须先 `npm run build`
  再 `go build`，否则二进制里还是旧 bundle，新路由 404。
- **msys2 版 redis-server 会做 POSIX 路径转换**：传含中文的绝对路径会被拼成
  `/cygdrive/e/xxx/E:\xxx\...` 这种废串，报 `can't open config file`。
  解法是 `Push-Location` 到配置目录再用相对文件名启动（见 `scripts/start-redis.ps1`）。
- **New API 的 SQLite 跟着工作目录走**：在错误的目录启动会新建一个空库
  （表现为「鉴权失败」，因为渠道与令牌都不在新库里）。必须在
  `runtime\newapi` 目录下启动，与 `one-api.db` 同级。
- **LiteLLM 缺 `MOCK_UPSTREAM_KEY` 会报「Missing credentials」**：这个环境变量
  是 `config.yaml` 里 `os.environ/MOCK_UPSTREAM_KEY` 的来源，
  启动时必须设置（`scripts/start-litellm.ps1` 已处理）。
- **额度层是 fail-close 的**：Redis 没起时网关返回 429 `quota_unavailable`，
  而不是「不限额放行」。这是 PRD 预算硬约束的必然结果，排查时先看 Redis 端口。

更完整的踩坑清单见 [docs/Phase0-验证报告.md](docs/Phase0-验证报告.md) 第六节。

---

## 九、许可

本项目代码遵循 MIT 许可证，见 [LICENSE](LICENSE)。

第三方组件各自遵循其原有许可证：
New API（AGPL-3.0）、LiteLLM（MIT）、Redis（BSD-3-Clause）、PostgreSQL（PostgreSQL License）。
