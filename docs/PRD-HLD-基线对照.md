# PRD / HLD 基线对照表

> 文档定位：把 PRD 的每一条要求映射到当前实现状态，**明确标出未实现项**。
> 用途：防止开发跑偏；每轮迭代后更新本表。
>
> PRD 来源：`# Enterprise AI Traffic Center` V1.0
> 最后更新：2026-12-21

---

## 图例

| 标记 | 含义 |
|---|---|
| ✅ | 已实现，且有实测证据 |
| 🟡 | 部分实现，缺口已注明 |
| ⬜ | 未实现 |
| 🔀 | 与 PRD 有偏离，偏离理由已注明 |

---

## 一、强制开发原则逐条对照（PRD 第 0 节，14 条）

| # | 原则 | 状态 | 说明 |
|---|---|---|---|
| 1 | 不重新开发已有开源项目具备的基础网关能力 | 🔀 | 入口层代理自研，原因是 Higress 无 Windows 支持（详见 ADR-001）。代理只做 Higress 数据面职责：入口/路由/限流/熔断/SSE/请求 ID/基础指标，**未重写模型协议适配、供应商鉴权、计费** |
| 2 | 第一版不修改三大组件核心源码 | ✅ | New API / LiteLLM 均用官方发行版未改源码。LiteLLM 的用量回传通过**外部回调模块**（`deploy/litellm/eATC_callbacks.py`）实现，未侵入其代码 |
| 3 | 自研系统必须有独立数据库模型 | ✅ | 控制面独立 PostgreSQL Schema（28 表 / 7 迁移），与 New API 的 SQLite 完全隔离 |
| 4 | 不允许将开源组件数据库当作主数据库 | ✅ | New API 用独立 SQLite 且定位为渠道凭证层，LiteLLM 未接数据库，无混用 |
| 5 | 所有组件交互必须通过独立 Adapter | 🟡 | 已有 LiteLLM 回调适配器与 New API 渠道配置脚本；正式的 `ComponentAdapter` 接口尚未抽象（Phase 2 任务） |
| 6 | 所有关键配置必须支持版本管理 | ⬜ | 配置中心属 Phase 3 |
| 7 | 所有管理接口必须具备认证和权限检查 | ✅ | 管理端全部接口走「认证 + 权限码 + 租户边界」三层中间件；26 个权限点 / 3 个内置角色；越权测试覆盖 401/403/跨租户 403/令牌篡改/令牌类型混淆 |
| 8 | API Key、供应商密钥不得明文持久化 | ✅ | 入口代理侧凭证只做**哈希前缀脱敏**（`auth:` + FNV-1a 前缀）；控制面密码用 **argon2id** 哈希（PHC 格式，落库校验不含明文）；`api_credentials` 表只存哈希；New API 自身按其设计存令牌，属组件内部职责 |
| 9 | 所有 AI 请求必须尽可能关联统一 request_id 和 trace_id | ✅ | request_id 已贯穿四层（详见验证报告 3.1-3.4）；trace_id 待 OTel 接入 |
| 10 | **不允许伪造监控数据、请求记录或模型调用成功状态** | ✅ | Token 取自上游真实 `usage`；上游未返回 usage 时不记指标（不用估算值）；失败状态如实记录。见 `usage.go` 与 README「数据真实性」 |
| 11 | 不允许仅生成静态前端页面代替真实功能 | ✅ | 前端控制台每个页面都绑定真实后端接口（概览/用量/成本/流水/企业/成员/策略/额度/模型/审计），无任何假数据或写死页面；浏览器实测 9 个菜单页渲染正常、建企业/建策略/加规则三项写操作全部落库 |
| 12 | 每个功能必须有后端实现、数据持久化和测试 | ✅ | 数据面 55 项单测 + 84 项集成断言；控制面 **27 项 Go 测试**（其中 8 项连真实 PostgreSQL）+ **159 项端到端断言**（含 11 项前端静态资源断言）；额度状态有 Redis AOF 持久化，组织与用量数据有 PostgreSQL 持久化 |
| 13 | 遇到组件 API 不兼容先查官方文档，不得猜测 | ✅ | 全部踩坑均基于源码/实测定位，见验证报告第六节与 ADR-001 |
| 14 | 所有组件必须固定版本 | ✅ | New API v1.0.0-rc.53、LiteLLM v1.113.1、Go 1.25+；不使用 latest |
| 15 | 不得在没有测试的情况下宣称功能完成 | ✅ | 每项 ✅ 均有对应测试或实测脚本 |

---

## 二、Phase 0 技术风险验证（PRD 2.4 节，11 项必验）

> PRD 原文：「每项都必须形成测试报告。如果三层串联无法稳定工作，不允许继续基于假设开发业务系统。」

| # | 验证项 | 状态 | 证据 |
|---|---|---|---|
| 1 | OpenAI 兼容接口 | ✅ | `tests/verify-chain.ps1` 用例1，`/v1/chat/completions` 返回 200 |
| 2 | Chat Completion | ✅ | 用例1，响应含 choices/message |
| 3 | SSE | ✅ | 用例2，Content-Type 为 `text/event-stream`，收到多帧 |
| 4 | **Function Calling** | ✅ | `tests/verify-compat.ps1` 用例1，8 项断言：tools 透传、tool_calls 返回、类型/名称/参数正确、finish_reason=tool_calls、usage 仍存在 |
| 5 | 请求 ID 透传 | ✅ | 用例1/5/6，`req_xxx` 贯穿入口代理→New API `logs.upstream_request_id`→LiteLLM 用量事件 |
| 6 | 模型名称映射 | ✅ | 用例1，客户端请求 `eatc-main`，LiteLLM 侧映射到 `openai/mock-gpt-4o` |
| 7 | **上游错误码** | ✅ | `verify-compat.ps1` 用例2，9 项断言：上游 400/401/429 原样透传，响应体保持 OpenAI 兼容形状 |
| 8 | **超时处理** | ✅ | `verify-compat.ps1` 用例3，7 项断言：返回 408，错误体含超时语义，耗时 5-30 秒；用例4 验证超时后链路仍可用 |
| 9 | Fallback | ✅ | 用例3，`eatc-broken` 恒 500 后回退 `eatc-backup` 返回 200 |
| 10 | Token 统计 | ✅ | 用例1/6，Token 数与上游 `usage` 一致；网关侧指标同步采集实测一致 |
| 11 | 请求日志关联 | ✅ | 用例5/6，New API 日志与 LiteLLM 用量事件均含同一 request_id |

**验证脚本总览**（合计 243 项断言，全部通过）

| 脚本 | 断言数 | 覆盖 |
|---|---|---|
| `tests/verify-chain.ps1` | 17 | 四层链路贯通、request_id 关联、Token、日志 |
| `tests/verify-guard.ps1` | 8 | 限流、熔断 |
| `tests/verify-compat.ps1` | 26 | Function Calling、错误码、超时 |
| `tests/verify-quota.ps1` | 23 | 预算硬上限：预占先于转发、真实用量结算、异常释放、并发不超限、幂等防刷 |
| `tests/verify-tenants.ps1` | 10 | 多租户：租户独立桶、未注册兜底、限额热更新、坏文件保护 |
| `tests/verify-controlplane.ps1` | 159 | 控制面：迁移幂等、28 表建立、登录认证、RBAC 越权、租户边界、四级组织创建、管理端查询 API、策略/预算/成员写操作、审计留痕、**前端静态资源与 SPA 回落**、数据真实落库 |
| `tests/verify-dataplane-rules.ps1` | 25 | 下发链路：服务令牌 401、四级组织链预算桶链、预算修改热反映、继承截断、无预算应用继承祖先桶 |
| `tests/verify-org.ps1` | 10 | 组织层级 CRUD、级联拦截 409、主体链 4 级 |
| `tests/verify-catalog.ps1` | 19 | 模型三层资源写接口、Fallback priority/weight |
| `tests/verify-perm-gate.ps1` | 10 | 8 个页面写按钮权限门控 |
| `tests/verify-components.ps1` | 17 | 组件实例 CRUD、拒绝 latest 版本（422） |
| `tests/e2e-ingest.ps1` | 17 | 摄取链路：凭证 → 网关真实请求 → 三表落库 → 租户归属 |

额度层语义另有 46 项 Go 单测（store 25 + registry 16 + 守卫 5），含链路脚本
Redis 集成测试（多桶原子预占/超限无部分扣减/幂等/结算/超支记账/释放）、
200 并发预占不突破上限、热更新安全底线。
控制面另有 27 项 Go 测试（config 4 + auth 12 + store 11，其中 8 项连真实 PostgreSQL 跑）。

### 验证过程中修复的三个真实缺陷

| 缺陷 | 根因 | 修复 |
|---|---|---|
| 上游错误体泄漏内部细节 | LiteLLM 把 `timeout value=5.0`、`Deployment Info`、模型组名拼进 `error.message` | 入口代理 `sanitizeErrorBody` 清洗，保留 OpenAI 形状，原始细节只进服务端日志 |
| 用量事件静默不落盘 | `EATC_USAGE_EVENT_LOG` 未注入启动脚本，回调静默跳过 | 启动脚本补默认路径；回调在路径缺失时显式告警 |
| 超时验证断言口径错误 | 误以为数据面错误体应为 EATC 统一结构 | 修正断言：数据面走 OpenAI 兼容形状，统一结构仅适用于管理端 API |

---

## 三、功能模块对照（PRD 1.4 节，M01–M10）

| 模块 | 状态 | 说明 |
|---|---|---|
| M01 系统总览 Dashboard | ✅ | **前端控制台已落地**（React + Vite + TS，11 个页面）；首页 6 个统计卡片（24 小时请求/Token/成本/企业/策略/模型）+ 请求趋势与模型排行两张图，全部读 `/api/v1/overview` 与 `/api/v1/usage/stats` 真实数据，构建产物经 go:embed 内嵌进二进制，浏览器实测通过 |
| M02 企业组织管理 | ✅ | **组织层级 CRUD 已落地**（企业/部门/项目/应用四级）；**认证 + RBAC 已接入**（argon2id + JWT + 26 权限点 + 3 内置角色 + 租户边界强制）；**成员管理 API 与前端页面已落地**（添加成员含自动建用户、移除成员、成员列表） |
| M03 模型资源管理 | 🟡 | 渠道与模型映射已由 New API + LiteLLM 承载（`eatc-main` 等逻辑模型名 → 上游部署）；**Provider/Model/Deployment 三层数据模型已建**（`0003`），**查询 API 与前端页面已落地**；**模型/部署的增删改 API 未做** |
| M04 统一 API 凭证管理 | 🟡 | 入口代理侧已实现凭证脱敏与维度隔离（consumer）；**`api_credentials` 表已建**（只存 FNV-1a 哈希，与数据面 consumer 同源）；**签发/轮换/有效期 API 未做** |
| M05 模型策略管理 | ✅ | 已实现：模型白名单（LiteLLM model_list）、RPM 限流（令牌桶）、Fallback（三层）、流式透传、**预算硬上限（Redis Lua 原子预占—结算—释放—回收，23 项端到端断言）**、**四层聚合预算 + min(parent, child) 继承 + 控制面下发链路（reserve_chain.lua 多桶原子预占 + /api/v1/dataplane/quota-rules，25 项端到端断言）**、**策略 CRUD API 与前端页面（多态主体绑定 + RPM/TPM/MaxTokens 规则 + 发布版本自增）**、**TPM/RPM 策略限流端到端已落地**（控制面 `/api/v1/dataplane/policy-rules` 只下发 published 策略 + 网关 `tplimit` 滑动窗口限流器，Redis Lua ZSET+HASH 双键，基于真实 usage 结算，6 项集成测试 + deny 优先回归测试 + 端到端 17 项断言全过含 RPM 429/deny 403）；调用时间窗口未实现 |
| M06 多租户与配额管理 | ✅ | 已实现：**多租户动态配额**——按凭证哈希识别租户、租户独立 Redis 桶（hash tag 隔离）、按请求类别分设限额（chat/embedding/rerank）、限额热更新（mtime 轮询 2 秒 + 坏文件保护）、未注册消费方兜底规则（10 项端到端断言）。**四层聚合预算已落地**——`reserve_chain.lua` 在同一租户命名空间原子预占/结算/释放组织链上全部预算桶（企业→部门→项目→应用，任一桶耗尽即整体拒绝）；**min(parent, child) 继承已落地**（链上多桶各自强制 + `inherit_parents=false` 继承截断）；**控制面下发链路已落地**（`GET /api/v1/dataplane/quota-rules` 服务令牌鉴权 + 网关 `rules_source: "api"` 周期拉取热更新，25 项端到端断言 + 46 项 Go 单测）。**预算 upsert API 与前端页面**已落地 |
| M06 统一配置中心 | 🟡 | **表结构已建**（`config_revisions` 不可变版本快照 + `config_deployments` 下发记录 + `config_change_logs` 变更日志，支持「失败配置不覆盖最后有效配置」追溯）；**发布与热更新下发逻辑未做** |
| M07 统一用量中心 | 🟡 | request_id 已统一；LiteLLM 回调已落用量事件文件；**`request_events` / `usage_records` 表已建**（含 request_id / attempt_id 唯一约束防重复累加、measurement_type 区分 ACTUAL/ESTIMATED/UNKNOWN）；**聚合查询 API 与前端页面已落地**（按时间桶 × 模型聚合、P95 延迟）；**数据面事件落库通道未做**（表目前为空） |
| M08 成本中心 | 🟡 | New API 侧已配 `ModelRatio` 定价；**`model_prices`（带 price_version，调价不覆盖历史）+ `cost_records` 表已建**；**成本明细查询 API 与前端页面已落地**；**成本核算逻辑未做**（cost_records 目前为空） |
| M09 监控中心 | 🟡 | 网关侧指标已完整（PRD 十项指标中已覆盖 request_total / latency / ttft / input_tokens / output_tokens / provider_health / gateway_up）；**集成 Prometheus/Grafana/Loki/OTel 未做（用户决定用现有栈，接入配置已备好）**；控制面侧另有 `eatc_controlplane_*` 指标 |
| M10 审计中心 | 🟡 | **`audit_logs` + `alerts` 表已建**；**审计写入与查询 API 已落地**（策略/预算/成员写操作自动留痕，失败不阻断主流程）；**`alerts` 告警表未使用** |

### M09 指标对照（PRD 429–449 行）

| PRD 要求指标 | 网关侧对应 | 状态 |
|---|---|---|
| request_total | `eatc_gateway_request_total` | ✅ |
| request_success_total | 由 `request_total{status!~"5.."}` 聚合 | 🟡 |
| request_error_total | 由 `request_total{status=~"5.."}` 聚合 | 🟡 |
| request_latency | `eatc_gateway_request_duration_seconds` | ✅ |
| request_ttft | `eatc_gateway_first_token_seconds` | ✅ |
| input_tokens_total | `eatc_gateway_token_usage_total{direction="input"}` | ✅ |
| output_tokens_total | `eatc_gateway_token_usage_total{direction="output"}` | ✅ |
| provider_health | `eatc_gateway_upstream_health` | ✅ |
| gateway_up | `eatc_gateway_up` | ✅ |
| model_deployment_health | `eatc_gateway_upstream_health`（按上游名维度，近似） | 🟡 |

额度层新增指标（超额 PRD 要求，支撑预算治理）：

| 指标 | 含义 |
|---|---|
| `eatc_gateway_quota_reserved_total` | 累计预占额度 |
| `eatc_gateway_quota_settled_total` | 累计结算额度（按真实用量） |
| `eatc_gateway_quota_exceeded_total` | 因额度不足被拒绝的请求数 |
| `eatc_gateway_quota_error_total` | 额度层异常次数（Redis 故障等） |

---

## 四、数据库设计（PRD 第 3 节）

控制面主数据库 = PostgreSQL 16.4（本机源码运行，无 Docker），
Schema 由 `controlplane/migrations/` 的 7 个迁移脚本建立，共 **28 张业务表**。
迁移脚本用 `go:embed` 内嵌进可执行文件，由 `controlplane migrate` 幂等执行。

| 表组 | 状态 | 落地表 |
|---|---|---|
| 企业组织（tenants/departments/projects/applications/users/roles/permissions/role_permissions/memberships） | ✅ | 全部建成（`0001` + `0002` + `0007`）；组织层级 CRUD API 已可用；**认证 + RBAC 已接入** |
| 模型资源（providers/models/model_deployments/model_routes） | ✅ | providers/models/model_deployments 建成（`0003`）；model_routes 用 model_deployments 的 priority+weight 承载 |
| 组件管理（component_instances/component_credentials） | ✅ | 建成（`0005`），含「版本号禁止 latest」的字段约定 |
| API 凭证（api_credentials） | ✅ | 建成（`0001`），只存 FNV-1a 哈希 + 前缀，明文不入库 |
| 策略（policies/policy_rules/budgets） | ✅ | 建成（`0003`），策略与预算规则多态绑定到组织层级任一层 |
| 配置中心（config_revisions/config_deployments/config_change_logs） | ✅ | 建成（`0005`），含发布失败不覆盖最后有效配置的追溯结构 |
| 用量成本（request_events/usage_records/model_prices/cost_records） | ✅ | 建成（`0004`），request_id / attempt_id 唯一约束防重复累加 |
| 审计告警（audit_logs/alerts） | ✅ | 建成（`0002` + `0004`），**审计写入与查询已落地**（策略/预算/成员写操作自动留痕）；alerts 告警表未使用 |

**关键设计决策**

| 决策 | 理由 |
|---|---|
| 组织层级用物化路径 `path`（形如 `/1/4/9/`） | 前缀匹配即可取整棵子树，避免递归查询；四层聚合预算需要频繁向上回溯 |
| 策略与预算用多态引用（`subject_type` + `subject_id`） | 同一张表能表达租户级/部门级/项目级/应用级规则，支撑 `min(parent, child)` 继承 |
| `budgets.limit_amount` 与数据面 Redis 桶 `limit` 同口径 | 都是加权 Token 数，控制面下发与数据面执行无需换算 |
| `api_credentials.key_hash` 用 FNV-1a | 与数据面 `resolveConsumer` 同源算法，才能把凭证映射到租户；明文不落库 |
| `memberships.tenant_id` 可空，NULL 表示平台级作用域 | 平台管理员（`platform_admin`）不属于任何企业，必须有地方挂载；租户级角色则必须绑到具体租户，绑定方式由 `bootstrap-admin` 按角色性质区分 |
| `request_events.request_id` / `usage_records.attempt_id` 唯一 | 多组件重复上报时靠数据库唯一约束兜底，杜绝重复计费 |
| `model_prices` 带 `price_version` 且不覆盖历史 | 调价后历史成本仍可按当时价格准确重算 |
| `usage_records.measurement_type` 枚举 ACTUAL/ESTIMATED/UNKNOWN | 从数据结构上杜绝把估算值当实际值入库 |

**Schema 验证结论**：`tests/verify-controlplane.ps1` 实测 28 张表全部建立、
7 条迁移记录、15 个 `updated_at` 触发器生效、组织层级数据真实落库（非内存假数据）。

---

## 四·补、前端控制台架构

| 层次 | 选型 | 理由 |
|---|---|---|
| 框架 | React 18 + TypeScript 5 + Vite 5 | 团队熟悉度高；Vite 构建快（209KB / gzip 65KB）；TS 编译期就能发现接口字段不匹配 |
| 路由 | react-router-dom 6 | 标准方案，路由守卫用 `RequireAuth` 组件实现 |
| 样式 | 纯手写 CSS（单文件） | 不引入 UI 框架，控制台是内部工具，体积与维护成本都要低 |
| 图表 | 手写 SVG 组件（折线图 / 柱状图 / 环形图 / 堆叠面积图 / 横向条形图） | 数据形态简单（时间桶 × 模型），引 ECharts 会让产物膨胀到 MB 级 |
| 部署 | `go:embed` 内嵌进控制面二进制 | 单文件部署，前端与 API 同源免 CORS；改前端只需 `npm run build` 后重新编译 Go |

**页面与接口对应关系**

| 页面 | 路由 | 依赖接口 |
|---|---|---|
| 登录 | `/login` | `POST /auth/login` |
| 总览看板 | `/` | `GET /overview`、`GET /usage/stats` |
| 分析洞察（P3 新增） | `/analytics` | `GET /analytics/overview`（总览 / 趋势 / 错误码分布 / 模型健康度） |
| 用量与成本 | `/usage-cost` | `GET /usage/stats`（时间范围 + 模型筛选）、`GET /usage/events`、`GET /cost/records` |
| 企业管理 | `/tenants` | `GET/POST /tenants` |
| 成员管理 | `/members` | `GET/POST/DELETE /tenants/{id}/members`、`GET /roles` |
| 访问策略 | `/policies` | `GET/POST /policies`、`GET/POST /policies/{id}/rules`、`POST /policies/{id}/publish` |
| 额度预算 | `/budgets` | `GET/POST /budgets` |
| 模型资源 | `/models` | `GET /providers`、`GET /models`、`GET /models/{id}/deployments` |
| 审计日志 | `/audit` | `GET /audit-logs` |

**关键实现要点**

- 令牌存 `localStorage`，API 客户端统一注入 `Authorization` 头；
  收到 401 自动清会话并跳登录页。
- SPA 路由回落：静态处理器把「文件不存在」的路径一律回落到 `index.html`，
  但 `/api/v1/` 前缀由 API 兜底路由更早接管，不会被前端吞掉。
- 静态资源带 `immutable` 长缓存（Vite 产物含内容哈希），`index.html` 不缓存。
- 菜单按权限码过滤，没有权限的页面不渲染入口。
- **统一时间范围选择器**（P3）：`components/TimeRangePicker.tsx` 提供
  1 小时 / 24 小时 / 7 天 / 30 天四档，粒度随档位自动推导（≤2 天按
  小时、更长按天）——用户不需要理解「时间桶粒度」这个概念。
  已接入总览看板（趋势图与模型排行）、用量与成本页、分析洞察页。

---

## 五、API 规范（PRD 第 5 节）

### 统一返回结构

```json
{
  "code": 0,
  "message": "success",
  "data": {},
  "request_id": "req_xxx"
}
```

✅ 控制面管理端 API 已遵循该结构。
❗ **数据面（OpenAI 兼容入口）不走该结构**：数据面错误体必须保持 OpenAI 形状
（`error.message` / `error.type` / `error.code`），否则 OpenAI SDK 解析不了。

### 错误码

| 码 | 含义 | 网关侧实现 |
|---|---|---|
| 40400 | 资源不存在 | ✅ 路由未匹配 |
| 42900 | 请求过于频繁 | ✅ 限流拒绝（带 `Retry-After`） |
| 50200 | 下游组件错误 | ✅ 上游请求失败 |
| 50300 | 组件不可用 | ✅ 熔断中 |
| 40100 / 40300 / 40900 / 42200 / 50000 | — | ✅ 控制面已实现全部：40100 未认证/令牌过期、40300 权限不足或跨租户、40900 唯一约束冲突、42200 参数不合法、50000 服务内部错误 |

**409 的三种触发场景**（都是业务约束，不是服务端故障）：
- 唯一约束冲突（slug / 哈希重复）
- 组织节点仍有下级（`ErrOrgHasChildren`）——提示「请先删除下级节点」
- 资源仍被其它资源引用（`ErrHasReference`）——例如供应商下还挂着部署实例，
  提示「该资源仍被其它资源引用，请先删除相关依赖」

---

## 六、统一调用事件规范（PRD 第 6 节）

| 要求 | 状态 |
|---|---|
| 统一事件模型（含 request_id/trace_id/各层 ID/Token/延迟/状态） | 🟡 已有 request_id、model、Token、延迟、状态；组织层级 ID 待控制面 |
| **去重策略** | ✅ attempt_id 作为额度幂等键；request_id 作为事件唯一约束 |
| 不能把多组件记录重复累加 | 🟡 数据源优先级已明确（LiteLLM 实际调用统计为准），落库去重待实现 |
| measurement_type 区分 ACTUAL/ESTIMATED/UNKNOWN | ✅ 思路已落实：上游无 usage 时不记（等价于 UNKNOWN），绝不写 ESTIMATED |

---

## 七、非功能需求（PRD 第 8 节）

### 8.1 安全

| 要求 | 状态 |
|---|---|
| 所有管理 API 认证 | ⬜ |
| RBAC | ⬜ |
| 租户边界校验 | ⬜ |
| 密钥安全存储 | 🟡 入口代理侧已脱敏；自研凭证表未建 |
| 密钥不进日志 | ✅ `consumer` 用哈希前缀，不输出完整 Key |
| 凭证轮换 | ⬜ |
| 防止越权 / 跨租户泄露 | ⬜ |

### 8.2 可用性

| 要求 | 状态 |
|---|---|
| 管理后台不可用时数据面继续工作 | ✅ 数据面不依赖控制面（2.5 节要求已满足） |
| 已发布配置持久化 | ⬜ |
| 组件健康持续检查 | 🟡 熔断器承担了上游健康探测；独立健康检查任务未做 |
| 失败配置不覆盖最后有效配置 | ⬜ |
| 备份 / 回滚 | ⬜ |

### 8.3 性能

| 要求 | 状态 |
|---|---|
| 管理接口 P95 < 500ms | ⬜ 控制面未建，不虚构数据 |
| 控制面不参与每次调用的同步请求 | ✅ 数据面无控制面依赖 |
| 调用事件异步写入 | 🟡 LiteLLM 回调异步落文件 |
| 统计查询分页 | ⬜ |
| 高频指标不用数据库逐条查询 | ✅ 指标在内存聚合，Prometheus 拉取 |
| 基本并发测试 | ✅ 16 并发 × 100 次 ID 唯一性测试 |

> PRD 8.3 明确「具体数据面性能目标需要在 Phase 0 基准测试后确定，不提前虚构吞吐量」——
> 本项目当前**未做吞吐基准测试**，故不给出任何吞吐量数字。

### 8.4 兼容性

| 要求 | 状态 |
|---|---|
| OpenAI 兼容 Chat Completion | ✅ |
| SSE | ✅ |
| Function Calling | ✅ |
| 模型名称映射 | ✅ |
| 兼容不同上游错误码 | ✅ 上游 400/401/429 原样透传，错误体保持 OpenAI 形状 |
| 兼容不同 Token 统计来源 | ✅ 解析兼容 `prompt_tokens` / `input_tokens` 两种命名 |
| 组件版本固定记录 | ✅ |

---

## 八、最终验收 15 项（PRD 第 12 节）

| # | 验收项 | 状态 |
|---|---|---|
| 1 | 可以通过 Docker Compose 独立部署 | 🔀 **偏离**：用户明确要求不用 Docker，改为本机源码运行。交付形态改为启动脚本 + 组件版本清单 |
| 2 | 可以创建企业、部门、项目和应用 | ✅ 控制面 API 已实现（`POST /api/v1/tenants` + 三级子资源），前端有对应管理页面，159 项端到端断言通过 |
| 3 | 可以管理模型供应商和部署 | ✅ **providers/models/model_deployments 三层增删改 API 与前端页面已做**（含 priority+weight Fallback 在线编辑） |
| 4 | 可以管理应用 API 凭证 | ✅ **凭证签发/查询/吊销 API 与前端页面已做**（明文密钥仅签发时返回一次，库里只存哈希 + 前缀）；消费方哈希反查链路已通（数据面 → 控制面能定位租户与应用） |
| 5 | 可以发布模型访问策略 | ✅ **策略 CRUD + 规则绑定 + 发布（版本自增）API 与前端页面已做**；**控制面 → 数据面下发链路已做**（额度规则接口 + 网关 api 规则源热更新，25 项断言） |
| 6 | 可以管理三个开源组件 | ✅ **组件实例 CRUD API 与前端页面已做**（PRD 原则 14：版本禁止 latest，强制 422） |
| 7 | 可以通过统一入口调用模型 | ✅ 入口代理 :18080 |
| 8 | 可以关联一次请求的完整链路 | ✅ request_id 贯穿四层 |
| 9 | 可以查看部门和项目 Token 用量 | ✅ **数据面事件落库通道已通**（网关异步批量上报 → 控制面摄取 API → `request_events`/`usage_records`），聚合查询 API 与前端用量分析页均已做（按时间桶 × 模型，含 P95 延迟） |
| 10 | 可以查看模型成本 | ✅ **成本核算逻辑已做**（按事件时刻的生效价格版本计算，保留版本号）；模型价格版本化管理 API 与前端页面已做；调价追加新版本不覆盖历史 |
| 11 | 可以查看组件健康状态 | ✅ `eatc_gateway_upstream_health` + 熔断状态 |
| 12 | 可以查看审计记录 | ✅ **审计写入与查询 API 已做**，前端审计日志页可查；写操作自动留痕 |
| 13 | 可以执行基础安全测试 | ✅ 凭证脱敏已验证；**认证越权测试已落地**（未认证 401、权限不足 403、跨租户 403、令牌篡改 401、令牌类型混淆 401、只读用户写操作 403）；成员管理接口与页面已做 |
| 14 | 可以备份和恢复关键数据 | 🟡 PostgreSQL 已本机落地，`pg_dump` 备份脚本未做 |
| 15 | 有完整部署文档和测试报告 | ✅ README（含前端构建与嵌入说明）+ 验证报告 + 调研报告 + ADR 已具备 |

---

## 九、已确认的偏离 PRD 的决策

| 编号 | 偏离内容 | 理由 | 影响 |
|---|---|---|---|
| D1 | 入口层用自研 Go 代理，不用 Higress | Envoy 已终止 Windows 支持，Higress standalone 依赖 Docker | 生产形态保留 Higress 目标，需做能力映射 |
| D2 | 不用 Docker，本机源码运行 | 用户明确约束 | 验收项 #1 需调整交付形态 |
| D3 | New API 降级为渠道凭证层 | 其 `PreConsumeBilling` 属信任旁路事后扣费，与 PRD 预算硬上限冲突 | 额度层改由自研 quota sidecar 承担 |
| D4 | 监控栈不自建，用现有栈接入 | 用户明确约束 | M09 只交付网关侧指标 + 接入配置 |

---

## 十、当前缺口清单（按优先级）

### P0 —— 阻塞后续开发

（已清空）~~quota sidecar 额度层~~ → ✅ 已落地：`gateway/internal/quota` +
`proxy/quota_guard.go`，Redis Lua 原子预占—结算—释放—回收，
14 项语义单测（含并发不超限）+ 23 项端到端断言全部通过（`tests/verify-quota.ps1`）。
验证要点：预占发生在转发之前（额度不足时上游零调用）、结算只用真实 usage、
异常路径全额释放、幂等键绑定 consumer、Redis 故障默认 fail-close。

### P1 —— Phase 1 基础工程

2. ✅ 控制面 Go 服务骨架 + PostgreSQL Schema + 迁移
   → 已落地：`controlplane/` 独立 Go module（pgx v5 + Prometheus）、
   7 个迁移脚本共 28 张表、`go:embed` 内嵌迁移、`schema_migrations` 版本追踪、
   迁移幂等 + 序号连续性校验 + 历史脚本篡改检测。
   本机 PostgreSQL 16.4 无 Docker 运行（`scripts/start-postgres.ps1`）。
   验证：19 项单测 + 6 项真实数据库集成测试 + 端到端断言全部通过。
3. ✅ 登录认证 + RBAC
   → 已落地：argon2id 密码哈希（PHC 格式）、HS256 JWT 签发校验、
   26 个权限点 + 3 个内置角色（种子迁移 `0006`）、
   认证/权限/租户边界三层中间件、
   `POST /api/v1/auth/login` · `/refresh` · `GET /auth/me` ·
   `bootstrap-admin` 离线初始化子命令（解决「先有鸡还是先有蛋」）。
   安全要点：登录不区分「用户不存在」与「密码错误」、
   令牌类型隔离（刷新令牌不能当访问令牌用）、
   显式限定 HS256 防 alg 降级、密码以恒定时间比较。
4. ✅ 组织层级 CRUD（tenant/department/project/application）
   → 已落地：管理端 API + 物化路径 + 主体祖先链接口
   （`GET /api/v1/subjects/{type}/{id}/chain`，是四层聚合预算的数据基础）
   全部接口已接入认证与 RBAC，租户边界强制生效（跨租户 403）
5. ✅ 管理端查询 API（前端控制台的数据前提）
   → 新增 21 个接口：概览指标、用量统计（时间桶 × 模型聚合 + P95）、
   调用事件流水、成本明细、策略 CRUD + 规则 + 发布、预算 upsert、
   成员增删查、供应商/模型/部署查询、审计日志。
   全部走「认证 + 权限码 + 租户边界」三层中间件；
   写操作自动写审计日志（失败不阻断主流程）。
   验证：27 项 Go 测试（8 项连真实 PostgreSQL）+ 159 项端到端断言。
6. ✅ 前端控制台（React + Vite + TypeScript）
   → 14 个页面：登录/总览看板/用量分析/成本明细/调用流水/
   企业管理/组织架构/成员管理/访问策略/额度预算/模型资源/审计日志/
   访问凭证/模型价格。
   纯手写 CSS + 轻量 SVG 图表，不引入 UI/图表库，构建产物 236KB（gzip 71KB）。
   构建产物经 `go:embed` 内嵌进控制面二进制，单文件部署；
   SPA 路由回落 index.html，静态资源带 immutable 缓存头。
   **写操作权限门控**：所有写按钮按权限码显隐，
   无 `:write` 权限的用户看到的是「当前账号没有 X 写权限」的说明，
   而不是点了才收到 403（权限码常量集中在 `web/src/auth/permissions.ts`，
   与后端 `internal/auth/rbac.go` 一一对应）。
   验证：浏览器实测 12 个菜单页全部正常渲染、无 JS 报错；
   建企业 / 建策略 / 加规则 / 签发凭证 / 新增价格版本五项写操作全部落库并回显；
   只读账号（tenant_viewer）下 8 个页面的写按钮全部隐藏（10 项断言全过）。
7. ✅ 数据面事件落库通道（用量 / 成本的数据前提）
   → 网关侧 `gateway/internal/telemetry`：异步批量上报（队列满则丢弃并计数，
   绝不阻塞响应路径），失败落本地 spool 文件、进程重启自动补投。
   控制面侧 `POST /api/v1/ingest/events`：独立服务令牌认证
   （`X-Eatc-Service-Token` + 恒定时间比较，不用用户 JWT——网关不是「用户」）。
   落库侧 `store/ingest.go`：写 `request_events` / `usage_records` /
   `cost_records` 三表，成本按事件时刻的生效价格版本核算。
   **跨进程一致性契约**：消费方哈希用 FNV-1a64 对 Authorization 原始值
   （`"Bearer sk-xxx"`）求哈希，数据面输出 `auth:<hex>`，控制面
   `api_credentials.key_hash` 存同算法同输入的哈希；任一侧改动即静默失效。
   **幂等三约束**：`request_events.request_id`、`usage_records.attempt_id`、
   `cost_records.usage_id` 唯一，重复上报不重复计费。
   **降级原则**：非 ACTUAL 测量降级为 UNKNOWN 且 Token 置零；
   没匹配到生效价格不写成本记录；被拒绝事件只写请求事件不产生用量与成本。
   验证：17 项端到端断言（含幂等重放 3 次不翻倍、三类场景核对）
   + 7 项摄取集成测试 + 7 项上报器单测。
8. ✅ 凭证与模型价格管理
   → 凭证签发（明文仅返回一次）/ 查询 / 吊销 API + 前端页面；
   消费方哈希反查（`ResolveConsumerByHash`）打通租户归属；
   模型价格版本化 API + 前端页面：调价追加新版本，旧版本自动划入历史区间，
   保证历史成本仍能按当时价格重算。
   验证：浏览器 7 项实测（表格字段、状态标签、签发提示、新增版本、过滤不崩）
   + 端到端断言 + 前缀区分度单测。
9. ✅ 组织层级前端闭环（此前是「后端有、前端无」的死结）
   → 新增「组织架构」页（`/org`）：部门 → 项目 → 应用三级树的
   新建与删除，删除前按层级检查子节点并返回 409。
   **它解开了一个连锁死锁**：凭证必须挂应用（摄取时校验归属），
   而此前前端没有创建应用的入口 → 新建企业签不出任何凭证。
   策略页与预算页的「主体」从裸 ID 输入框换成真实下拉选项
   （`useSubjectOptions` 钩子），策略/预算终于能挂到任意层级。
   验证：浏览器 3 项实测全过 + 10 项 API 断言（含级联拦截 409、
   自底向上删除、主体链返回 4 级）。
10. ✅ 前端 token 自动续期
   → `client.ts` 的 401 分支改为「用刷新令牌换新令牌并重放原请求」，
   刷新失败才清会话跳登录页；并发 401 共享同一次刷新请求
   （避免后签发的令牌覆盖先签发的）。
   验证：端到端刷新断言（新访问令牌 871 字符、新刷新令牌 872 字符，
   后端轮换刷新令牌）。
11. ✅ 组件实例管理（PRD 最终验收项 #6）
   → `component_instances` 的增删改查 API + 前端「组件管理」页（`/components`）。
   PRD 原则 14 要求组件锁定版本号，后端强制拒绝 `version=latest`（422）。
   组件是全局资源（不属于任何租户），故其审计日志 `tenant_id` 记 0。
   验证：17 项 API 断言 + 浏览器 5 项实测（登记 / 拒绝 latest / 停用 / 删除）。

### P2 —— 策略与额度

9. ✅ TPM 限流
    → 已落地：控制面新增 `GET /api/v1/dataplane/policy-rules`
    （与 quota-rules 同构：服务令牌恒定时间比较 + fail-close），
    `BuildPolicyRules` 只装配 `policies.status='published'` 的规则，
    沿凭证组织链收集各主体限制（deny 终态优先；同主体同模型
    多条 allow 各维度取最小非零；全 0 空声明不下发）。
    网关新增 `tplimit` 包：Redis Lua 滑动窗口（ZSET 时间轴 + HASH 记账
    双键，60 秒窗口，出窗即释放），请求到达用「窗口内真实用量 + 预估」
    做准入，响应后用真实 usage 结算（幂等，拒绝请求不进窗口）；
    deny 规则 403，超限 429 + Retry-After；键前缀 `eatc:tl`
    与额度桶分开；`policy_rules.enabled` 配置开关 + 规则 5 秒轮询。
    验证：6 项 Redis 集成测试（TPM 窗口真实用量拒绝 / 结算幂等 /
    RPM 窗口 / deny / 精确优先于通配 / 无规则放行）
    + deny 优先于窗口检查的回归测试
    + `tests/verify-policy-rules.ps1` 端到端 17 项断言全过
    （服务令牌 401×2 / draft 不下发 / 发布下发 rpm=3 tpm=500 /
    deny 下发 / 真实链路 RPM 429 + Retry-After=60 / deny 403 policy_denied，
    全链路 网关→New API→LiteLLM→mock 上游 真实 2xx 结算）。
10. ✅ 多租户与配额维度（租户/部门/项目/应用四层预算）
    → 已落地：控制面 `BuildQuotaRules` 把每张生效凭证的组织链
    （tenant → department… → project → application）折算成预算桶链，
    数据面 `reserve_chain.lua` 在同一租户命名空间（同一 Redis hash tag）
    下一次性原子检查并冻结链上所有桶——任一桶耗尽即整体拒绝，
    叶子的生效上限天然等于链路 min。
    验证：`tests/verify-dataplane-rules.ps1` 25 项
    （四层 4 桶、预算修改热反映、继承截断、401、无预算应用继承祖先桶）
    + 链路脚本 Redis 集成测试（预占/超限无部分扣减/幂等/结算/超支记账/释放）。
11. ✅ 策略继承 `effective_limit = min(parent, child)`
    → 已落地：继承不需要显式算 min——链上每一层的桶各自强制自己的上限，
    叶子生效上限 = 链路 min（任一桶耗尽即整体拒绝）；
    `budgets.inherit_parents=false` 的预算是「预算根」：
    自身仍约束子树，祖先不再约束该子树（继承截断）。
    验证：25 项下发链路断言中的截断用例（截断后链只剩叶子桶）。
12. ✅ 控制面 → 数据面下发链路
    → 已落地：控制面新增 `GET /api/v1/dataplane/quota-rules`
    （X-Eatc-Service-Token 恒定时间比较，与摄取接口同一令牌）；
    网关新增 `quota.RemoteSource`（`quota.rules_source: "api"` 启用，
    默认 5 秒轮询、失败沿用旧快照），拉取后经 `Registry.ApplyRules`
    整体替换快照——快照机制与文件模式完全一致，
    `tenants.yaml` 退化为兜底（file 模式回归套件仍全过）。
    consumer 键 = `auth:` + `api_credentials.key_hash`，与网关
    resolveConsumer 同源（FNV-1a64 对 "Bearer <key>"）。
    验证：网关冒烟（启动日志 + 1 秒轮询热更新 rules=107
    + 极小预算真实请求被链路预占 429 拦截）。
13. ✅ 前端登录页的 token 刷新机制
    → 已落地：`client.ts` 的 401 分支自动用刷新令牌换新令牌并重放原请求，
    并发请求共享同一次刷新；刷新失败才清会话跳登录页。
14. ✅ 对账报表与差异定位
    → 已落地：外部账单导入（CSV，`bill_content` 空值 422 拒绝，
    禁止拿本地账本自对账）+ 周期管理 + 差异明细 + 模型快照四端点，
    四张表（`upstream_bill_entries` / `reconciliation_periods` /
    `reconciliation_diffs` / `reconciliation_snapshots`）已迁移入库，
    RBAC 权限码 `cost:reconcile:read/write` 已绑定角色（viewer 只读），
    前端 `/reconciliation` 页（列表→详情两级 + 导入账单 + 差异分页）。
    → 对齐口径（IMPORTANT）：按「模型 + 自然日」做残差比对——
    先按请求号贪心配对（配上的逐条精确归因），
    配不上的残差以日级总量为准绳判定缺失/数值差异。
    两侧请求号不同源（本地网关逻辑 ID vs 供应商 ID）时不会
    把「对不上」误判成缺失，同一笔差异只记一次。
    回归单测 6 例锁定语义（含「3 条账单恰好 3 条差异」）。
    验证：`runtime\verify-reconciliation.ps1` 23/23 全过
    （红线空账单 422、CSV 导入解析 3 条、差异 local_missing=3、
    重复导入幂等复用同一周期 ID）。
15. ✅ 备份与恢复
    → 已落地：`scripts/backup-restore.ps1`（backup / verify / restore
    三动作），备份 28 表 1395 行，Verify 与 Restore 实测全过。
16. ✅ 模型与组件的增删改 API
    → 已落地：`providers` / `models` / `model_deployments` 三层的
    增改删 API + 前端页面（`/models`），
    Fallback 的 `priority`（越小越优先）与 `weight`（同优先级分流）
    可直接在表格里编辑。
    → 已落地：`component_instances`（PRD 验收项 #6）的
    增删改查 API + 前端页面（`/components`），
    版本号禁止填 `latest`（PRD 原则 14），后端强制校验返回 422。
    验证：17 项 API 断言 + 浏览器 5 项实测（登记/拒绝 latest/停用/删除）。
17. ✅ 配置中心域（P4-5）
    → 已落地：`store/configcenter.go`（版本查询/发布记录/变更日志三域）
    + `api/configcenter.go`（6 端点，权限码 `config:read/write`）+
    前端 `/config-center` 配置中心页（配置版本按 config_key 分组、
    组内版本倒序 + 发布记录状态回写 + 变更日志 v0→v1 留痕 +
    新建版本表单 + 「查看内容」格式化 JSON 弹窗）。
    验证：后端端到端（创建 draft → 发布 status=published → 生成
    pending 下发记录 → 回写 succeeded → 变更日志落库）+
    浏览器实测三区块渲染与弹窗。
18. ✅ 告警中心（P2-1）
    → 已落地：`migrations/0011_alerts.sql`（`alert_rules` 预算阈值规则表
    + `alerts` 事件表补 `rule_id`/`day_key` + 每规则每日一条的部分唯一索引
    + viewer/admin/platform_admin 三角色权限 seed）。
    控制面 `store/alert.go`（规则 CRUD：创建前校验预算存在，同主体同指标
    upsert 覆盖；事件列表/标记解决）+ `api/alert.go`（四端点，权限码
    `alert:read/write`，平台管理员代入企业须显式传 `tenant_id`）+
    `alerter/alerter.go` 评估器（5 分钟周期：当日加权用量 ≥ 阈值 × 预算
    → 生成/复用当日事件 + `RecordAlertEvent` ON CONFLICT 幂等）。
    前端 `/alerts` 告警中心页（规则表 + 创建表单 + 事件区状态过滤 +
    删除二次确认 + 404/403/422 引导文案；启停请求显式带代入租户）。
    验证：Go 单测 + 双角色 API 冒烟（平台管理员 rules/events/resolve、
    租户角色 403 边界）+ 双角色浏览器回归全过（导航/创建 upsert/启停/
    删除确认框/事件空态/分页）+ 触发链路 E2E（灌 54K 用量 → 评估器
    18:50 自动触发 `预算用量达到 1%`（detail 含 5%（54.0K / 1.00M））
    → 前端展示 → 标记解决 → 已解决过滤可见 → last_fired_at 更新）。
19. ✅ 精确键响应缓存（P2-2 成本优化层）
    → 已落地：网关新增 `respcache` 包——非流式、确定性参数
    （temperature≤0、n=1）的 chat/completions 以
    `SHA-256(模型 + 归一化请求体)` 为键缓存完整响应快照（含 usage），
    键带租户 hash tag 隔离（跨租户绝不共享）；归一化剔除
    `metadata` 等逐请求可变字段。`proxy/cache_guard.go` 接入：
    命中回放（`X-Eatc-Cache: HIT`）+ 跳过额度预占（零结算）+
    遥测 `measurement=ESTIMATED`、`cached_tokens=输入 token`；
    未命中响应后回填（仅 2xx 且带真实 usage，响应体 >1MiB 不缓存）。
    三条红线：流式/非确定性绝不缓存；无真实 usage 的成功响应绝不缓存
    （PRD 原则 10）；Redis 故障降级为全量回源（成本优化失效 ≠ 业务失效）。
    遥测口径配套修正：`normalizeMeasurement` 放行 ESTIMATED
    （缓存命中携带的是缓存条目里的真实历史 usage，非伪造估算）。
    验证：respcache 9 项单测（可缓存判定矩阵/键确定性/归一化/超限跳过）
    + telemetry 测试更新（ESTIMATED 保留 Token）全过
    + 端到端实测：同请求第二次起 `X-Eatc-Cache: HIT`、不同问题 MISS、
    temperature=0.7 与 stream=true 不缓存、
    DB 落库 `ESTIMATED | deployment=cache | cached_tokens=11` vs
    `ACTUAL | newapi`、HIT 请求无 `eatc:q` 预占键（零结算）。
20. ✅ PII 脱敏护栏（P2-3 平台存储面保护）
    → 已落地：`guardrails` 包（网关与控制面各一份同构实现，
    独立 module 无法共享故复制，两端必须同步修改）。
    识别规则：手机号（11 位形状 `1[3-9]xxxxxxxxx`）+ 18 位身份证
    （行政区划码 + 19/20 世纪年份 + 合法月日形状 + GB 11643-1999
    加权校验位验证——校验不过不动，避免误伤长得像的订单号/时间戳）。
    关键实现：Go RE2 不支持环视断言，「前后不能是数字」的边界条件
    用手工 `digitBoundaryOK` 检查实现——12 位以上连续数字串绝不误切
    （实测 12 位订单号 `880012345678` 中嵌入的手机号形状正确保留）。
    掩码占位：`[手机号已脱敏]` / `[证件号已脱敏]`。
    三处接入（仅平台存储面，业务方与模型之间的原文一律不动）：
    ① 网关 proxy `上游返回错误` 日志 detail 脱敏（附 pii_hits 计数）；
    ② 遥测 spool 兜底文件落盘前对 `ErrorCode` 字段脱敏；
    ③ 控制面对账 unparsed 细节（`sanitizeUnparsedDetail` 统一处理，
    覆盖 API 返回 `unparsed_details` 与 `last_error` 落库双出口）。
    附带修复：proxy `ModifyResponse` 顺序缺陷——原实现
    「取 detail 头 → filterInternalHeaders → sanitizeErrorBody」
    导致 detail 日志永远为空（Get 在写之前）且 `X-Eatc-Internal-Detail`
    头泄漏给客户端（写头在删头之后）；修正为
    「sanitizeErrorBody → 取头记日志 → filterInternalHeaders」。
    验证：guardrails 15 项单测（手机号形状/边界/校验位/混合/空串）
    两端全过 + 端到端实测：含 PII 的 eatc-err400 错误场景经网关
    → New API → LiteLLM → mock 上游，网关日志
    `pii_hits=2`、detail 中手机号与身份证均为掩码、订单号保留；
    客户端响应无内部头泄漏；控制面导入金额列含 PII 的脏行账单，
    API `unparsed_details` 与 DB `last_error` 均为掩码形态。
21. ✅ SSO 单点登录（P2-4，OIDC 授权码流程）
    → 已落地（方案经确认：OIDC Authorization Code + 自建 mock IdP
    验证 + 签发自有 JWT + JIT 自动开通）。
    实现：`controlplane/internal/sso`（OIDC 客户端——发现文档缓存、
    JWKS 公钥缓存 5 分钟 + kid 未命中强制刷新、RS256 验签、
    iss/aud/exp 校验、alg 白名单限定 RS256 防混淆攻击）+
    `internal/api/sso.go`（status/login/callback 三端点）+
    `migrations/0012_sso_identities.sql`（身份绑定表，
    (issuer,subject) 唯一，user_id 级联删除）。
    会话融合：SSO 只负责「你是谁」，验证通过后签发控制面自有 JWT
    （与密码登录共用 `resolveTenantContextShared` 同一套租户上下文
    规则），RBAC/租户边界/前端刷新机制零改动；IdP token 不透传。
    JIT 建号：首次登录按 (issuer, subject) 自动建号（用户名
    `sso_<subject>` 前缀避免冲突；password_hash 存不可登录占位串，
    SSO 用户只能走 IdP 登录），挂 `sso.default_tenant_slug` +
    `default_role_slug`；并发首登撞唯一约束时自动回查绑定重试。
    安全细节：state 随机 32 字节 + HttpOnly SameSite=Lax cookie
    （10 分钟 TTL），一次性使用（回调后 MaxAge=-1 清除）；授权码
    一次性；access/refresh token 经 URL fragment 交付（不进服务器
    日志与 Referer，前端读后即清）。
    附带修复：`Server.ssoClient` 延迟赋值缺陷——routes() 在
    NewServer 构造期执行，WithSSOClient 在其后才调用，handler
    值拷贝拿到永久 nil；改为 handler 持有 Server 引用每次请求
    解引用（与 serviceToken 指针模式一致）。
    验证：sso 包 6 项单测（state 唯一性/授权 URL 组装/合法 token
    全链路/none-HS256 算法混淆拒绝/iss-aud-exp 不匹配拒绝/未知 kid
    拒绝）+ 控制面全量测试回归通过 + 端到端实测（curl 三步授权码
    流程：login 302 带 state cookie → IdP /authorize 签发 code →
    callback 换 token + 验签 + JIT 建号 → 302 回 /login#token=...；
    DB 落库 `sso_mock-user-001` 用户挂 default 租户 tenant_viewer
    角色、sso_identities 绑定正确；二次登录复用绑定不重复建号
    （用户数恒 1）；SSO 签发 JWT 调 /me 返回完整权限集；旧 state +
    旧 code 重放被正确拒绝「身份验证失败，请重新登录」）。
    mock IdP：`tests/oidcmock`（发现文档/JWKS/授权/令牌端点，
    RSA 2048 启动时生成，code 5 分钟一次性 + 凭证校验 + 
    redirect_uri 绑定，仅监听 127.0.0.1）。
    控制台前端接入（后端之外的前端闭环）：
    `web/src/api/auth.ts`（`fetchSSOStatus` 探测启用状态，异常静默
    降级为未启用；`startSSOLogin` 整页跳转并把回跳地址存
    localStorage）、`web/src/pages/LoginPage.tsx`（解析 fragment
    建会话 + 立即 `history.replaceState` 清地址栏；`?sso_error=`
    错误路径展示文案并清查询参数；回调处理中显示过渡态）、
    `web/src/auth/AuthContext.tsx`（`setSessionFromTokens` 直接灌
    用户与权限，不再重复请求 /me）。
    浏览器端到端验证（Chromium 实测）：① 登录页 SSO 按钮正确
    渲染（status 返回 enabled=true）；② 点击按钮 → 跳 mock IdP
    /authorize → 自动 302 回调 → 换 token 验签 → JIT 复用绑定 →
    302 回 /login#token=... → 前端建会话 → 落到总览看板，顶栏
    显示「SSO演示用户」；③ 地址栏无 token 残留（fragment 已清除），
    localStorage 中 username=sso_mock-user-001，/me 返回
    tenant_id=215、is_platform_admin=false；④ `?sso_error=
    state_expired` 展示「SSO 登录失败：state_expired」且查询参数
    被清除；⑤ 密码登录回归正常（平台管理员视图完整）。

### P3 —— 前端增强与分析洞察

22. ✅ 分析洞察（P3，前端增强 + 新增聚合接口）
    → 已落地（方案经确认：L1 只用已有数据——不动表结构、不动网关
    遥测；美化重点为图表能力 + 时间维度；新增独立「分析洞察」页，
    两个视图均可见）。
    后端：`controlplane/internal/store/analytics.go`（聚合层，
    四段查询：总览 / 趋势 / 错误码分布 / 模型健康度）+
    `controlplane/internal/api/analytics.go`（`GET
    /api/v1/analytics/overview`，权限码复用 `auth.PermUsageRead`，
    租户边界走 `resolveQueryTenant`——租户主体锁定本企业、平台管理员
    不传为全平台、显式传则校验 `CanAccessTenant`）。
    分析维度：缓存命中率（`usage_records.deployment_name='cache'`）、
    错误码 TOP 分布、降级重试率、Token 构成（输入/输出/缓存）、
    P95 延迟趋势、模型健康度排序。
    三个已踩的坑（务必保留注释）：① **JOIN 放大**——一个逻辑请求
    Fallback 多次尝试会产生多条 `usage_records`，直接 JOIN 会放大请求
    数，趋势查询改用 `LEFT JOIN LATERAL` 按 `request_id` 聚合；
    ② **FILTER 子句**——把缓存条件放进 `WHERE` 会连累 Token 合计，
    必须写成 `count(DISTINCT request_id) FILTER (WHERE ...)`
    单独统计；③ **表别名语义**——`(%s = 0 OR ...)` 中的别名会被当成
    列名（报 `operator does not exist: request_events = integer`），
    必须写成 `($1 = 0 OR %s.tenant_id = $1)`。
    健康分算法：满分 100，失败率按 60 分权重扣（1% 扣 0.6 分），
    P95 超 5 秒部分按 40 分权重扣（每秒 4 分），下限 0 上限 100，
    仅用于模型间相对排序，非 SLA 承诺。
    前端：纯 SVG 自绘图表（不引第三方图表库）——环形图（Token 构成）、
    堆叠面积图（请求构成趋势）、横向条形图（错误码分布），新增
    `web/src/components/TimeRangePicker.tsx` 统一时间范围选择器
    （1 小时 / 24 小时 / 7 天 / 30 天，粒度随档位自动推导：≤2 天按
    小时、更长按天），新增 `web/src/pages/AnalyticsPage.tsx` 分析
    洞察页（导航两个视图各加一条，权限码 `usage:read`），模型健康度
    表支持点行下钻（自动同步模型下拉 + 「清除下钻」按钮）。
    P3-4 现有页面接入统一选择器：用量与成本页移除自建的「时间范围 +
    时间粒度」双下拉（粒度改由档位推导），总览看板的趋势图与模型
    排行接入选择器（KPI 卡片仍为 `/overview` 接口固定的 24 小时口径，
    标签已写明，避免口径混淆）。
    验证：`analytics_test.go` 3 项单测（健康分算法 6 个用例、
    四段聚合正确性、多尝试不放大——断言 TotalRequests==1 且
    CacheHitRequests==1）+ 控制面全量测试 `go test -count=1 ./...`
    全绿 + `go vet` 干净 + 浏览器双角色实测（Chromium）：
    ① 平台视图「最近 30 天 · 全平台」213 请求 / 8 个错误码 /
    20 个模型健康度，与 DB 统计一致；② 企业视图代入租户 269 →
    7 请求（eatc-main 5 / eatc-deny-test 2），与 API 及 DB 一致；
    ③ 时间档位切换真实生效（网络请求 `from` 与 `interval` 随之变化：
    1 小时 → `interval=hour`，7 天 → `interval=day`）；
    ④ 点模型行下钻生效（下拉自动选中 + 出现「清除下钻」+ 作用域
    文案追加模型名 + 行高亮），清除后恢复；⑤ 用量与成本页旧双下拉
    已移除、选择器生效；⑥ 租户视图空数据态正确（Token 构成显示
    「该时间范围内没有 Token 用量」——对应 API 返回 token 总量为 0，
    属数据侧真实为空而非渲染缺陷）。

### P4 —— 交付风险修复 + 治理补全 + FinOps 深化

> 本阶段主线：把「表建了/字段有/配置在」但代码从未真正使用、
> 端到端从未验证过的「宣称能力」逐一变成真实可验证的交付能力。
> 产品定位按双主线并列：流量入口（数据面）+ 治理控制面。

23. ✅ 路由下发链路（P4-1）
    → 已落地：控制面 `GET /api/v1/dataplane/route-rules` 下发
    Fallback/权重/priority 路由规则，网关 `routing` 包轮询热更新，
    「策略规则在控制台改 → 网关 1 秒内生效」闭环打通。
24. ✅ 入口强制鉴权（P4-2）
    → 已落地：激活 `auth_required` 死字段——无凭证请求 401，
    凭证目录经 `GET /api/v1/dataplane/credential-catalog` 下发
    （5 秒轮询，fail-close）；新增凭证轮换端点。
    验证：无凭证 401 / 有效凭证放行 / 吊销后一个轮询周期内 401。
25. ✅ 调用链追踪（P4-3）
    → 已落地：`trace_id` 不再硬编码空串——网关生成
    `req_时间戳_随机` 形态 request_id 并透传 W3C `traceparent`，
    控制面遥测、日志、审计流水三处可按同一 ID 串联。
26. ✅ PII 扩面 + 提示词注入检测（P4-4）
    → 已落地：guardrails 在手机号/身份证基础上扩面
    邮箱 / 银行卡（Luhn 校验）/ API Key（`sk-` 前缀形状）；
    新增提示词注入特征检测（角色劫持/指令覆盖/系统提示词泄露
    等模式），命中计数随遥测上报。
27. ✅ 配置中心域（P4-5）—— 见上文第 17 条。
28. ✅ Agent 治理（P4-7：身份贯通 + 熔断下发 + 前端页）
    → 已落地三层：
    ① 身份贯通——调用方在 `X-Eatc-Agent` 头声明智能体 slug
    （声明式披露，对齐信通院《智能体治理研究报告(2026)》），
    网关随用量事件上报 `agent_slug`，控制面摄取后落
    `agent_audit_logs` 审计流水（result 三态
    success/failed/denied；被熔断拦下的调用也留痕——
    「谁在被禁用后还在尝试调用」正是熔断效果的证据）。
    ② 熔断下发——控制面 `GET /api/v1/dataplane/agent-blocklist`
    下发禁用名单，网关 `agentguard` 包轮询加载（5 秒），
    在「鉴权之后、缓存与额度之前」做熔断判定。
    关键设计：匹配键是 `(tenant_id, slug)` 二元组——slug 只在
    租户内唯一，只按 slug 匹配会跨租户误杀；名单是「例外清单」
    （只下发 disabled 项，数据面默认放行，名单为空不误杀）；
    fail-close（名单从未加载过 → 503 blocklist_unavailable），
    已加载但拉取失败沿用旧快照（fail-safe）；审计写入失败不阻断
    主流程。生效时延 = 一个轮询周期（5 秒）。
    ③ 前端页——`/agent-governance` 智能体治理页
    （注册表 CRUD + 行为统计 + 审计流水三块；禁用=停职：
    档案在、流水记、网关拦）。
    验证：agentguard 11 项单测（含跨租户隔离）全绿 +
    端到端（禁用 planner-bot → 名单下发 entries=1 → 声明该
    slug 的调用 403 agent_disabled，未声明/未禁用的对照组放行）
    + 审计流水 `resource=gpt-4o-mini` 与 `latency_ms` 落库正确
    （期间修复时序缺陷：熔断判定原在 captureRequestMeta 之前，
    被拒事件的模型名恒为空，已移到其后）。
    附带修复：`agents.go` 的 `agentColumns` 带 `a.` 表别名却在
    INSERT RETURNING 中使用（无 FROM 子句解析不到别名），
    INSERT 一律 500——拆出无别名的 `agentReturningColumns`。
29. ✅ 对账报表导出 + 定时调度（P4-6）
    → 已落地：
    ① CSV 导出——`GET /api/v1/reconciliation/periods/{id}/export`
    （section=diffs/snapshot/all，权限复用 `cost:reconcile:read`）。
    三个关键点：导出查询绕开页面分页的 200 条上限（财务核账
    少一条差异就是少核销一笔账）；响应头直写不走 writeOK JSON
    包装；UTF-8 BOM 前缀（Excel 打开中文不乱码）；金额以「元」
    两位小数输出（内部仍按「分」整数计算，避免浮点误差）。
    前端裸 fetch + blob + 隐形 `<a download>`（apiFetch 强制
    resp.json() 会把 CSV 当 JSON 解析报错）。
    ② 定时调度——`migrations/0014_reconciliation_schedule.sql`
    （`reconciliation_schedules` 规则表 + `reconciliation_export_artifacts`
    产物登记表）+ `internal/reconciler` 调度器（模式对齐 alerter：
    goroutine + ticker，默认 10 分钟扫描）+ 调度规则 CRUD 四端点
    + 前端「定时调度」区块。
    IMPORTANT 红线落实：调度器绝不代造账单——账单必须来自外部
    （bill_source_url / bill_source_file）；取不到时只标记
    `skipped` 等待人工上传。若用本地 usage_records 聚合出账单
    再对账就是「自对账」，自己跟自己核对永远对得上。
    设计细节：day_of_month 限 1-28（29/30/31 在小月不存在，
    允许配置会有一半时间静默不触发）；period_offset_days 表达
    账期偏移（0=上个月，1=上上个月，应对账单延迟到达）；
    next_run_at 落库（重启后接着跑）；执行前先推进 next_run_at
    （坏规则不死循环重试）；单条失败不影响整轮。
    验证：reconciler 11 项单测（账期/跨年/触发时间/取账降级）
    全绿 + 端到端（next_run_at 改过去 → 调度器自动创建
    period_id=7，trigger_type=scheduled、last_status=success、
    next_run_at 推进到下月 → 清空账单来源后正确降级 skipped）
    + 浏览器实测导出卡片三按钮与调度区块渲染。
    期间的教训（IMPORTANT）：迁移文件落库后不可再改——
    迁移校验和由 go:embed 在构建时固化，改注释也会导致
    启动失败「内容已被改动」，必须重建二进制。

### P5 —— 事实来源收拢 + 联调链路打通

> 本阶段两条主线：① 额度规则的控制面下发（消灭最后一处静态配置，
> 控制面成为唯一事实来源）；② 本机联调链路的凭证打通（控制台
> 签发凭证 → 真实调用成功 → 用量回流，全链无人工干预）。

30. ✅ 额度规则控制面下发（P5-1）
    → 已落地：调研发现下发链路代码早已完整实现
    （网关 `quota/httpsource.go` 轮询热更新 + 控制面
    `GET /api/v1/dataplane/quota-rules` 端点 + `BuildQuotaRules`
    按 budgets 表 + 生效凭证 + 组织链实时装配），唯一缺口是
    gateway.yaml 没配 `rules_source`——一直走文件模式。
    本次改动：启用 `quota.rules_source: api` + `rules_poll_interval: 5`，
    tenants.yaml 退化为「控制面不可用时的兜底基线」。
    验证：网关日志「额度规则来源已启用控制面下发 rules=121」；
    E2E——SQL 改租户预算 200000→777777，6 秒后网关 revision 从
    2026-12-23 跳到与 budgets.updated_at 精确一致的 14:24:11
    （已恢复原值）。
31. ✅ 凭证链路打通（P5-2）
    → 关键发现：凭证协议链路本就同源打通——sk-eatc- 凭证签发
    （存 `Bearer <明文>` 的 FNV-1a64 哈希）→ credential-catalog
    下发 → 网关 authn 目录校验（auth: 前缀）→ quota-rules 同哈希
    匹配额度规则；堵点不在协议，在运维：
    ① LiteLLM 进程早已死亡——新版拒绝弱 master key（启动期直接
    退出，表象是「上游 500 / do request failed」）；修复
    start-litellm.ps1 注入
    LITELLM_DANGEROUSLY_PERMIT_WEAK_OR_UNSET_MASTER_KEY。
    ② New API 渠道令牌只配了 eatc-* 系列模型权限，gpt-4o-mini
    不在白名单（403 属下游配置问题，eatc-main 可通）。
    验证（全链 E2E）：控制面登录 → 租户 13/应用 87 签发凭证
    id=132（明文全程内存态不落盘）→ 等 7 秒目录下发 → 明文凭证
    直打网关 18080 → 200 → New API→LiteLLM→mock 桩全链可达 →
    用量落库（req_20261225T063551_86a3fe19d49112aa，6+5 tokens，
    57ms）→ 审计 credential.issue 留痕。

### P6 —— 观测闭环补强（梯度告警 / 余量头 / 影子策略 / 降级链可视化）

> 本阶段四项均源自对照业界（Kong / Envoy / arXiv 2610.35509）
> 自我 review 出的差距：预算告警只有一条规则、余量只在日志里、
> 新限流策略直接上线拦生产、Fallback 链路明细只在日志里。

32. ✅ 预算梯度告警（P6-1）
    → 迁移 0015 把 alert_rules 唯一约束从 (tenant, subject, metric)
    放宽为含 threshold_pct 的五列键——同一主体可并存 80%/warning
    与 100%/critical 两条梯度规则；alerter 评估循环零改动
    （逐规则行评估 + (rule_id, day_key) 唯一索引天然按梯度各自去重）。
    前端告警中心加「一键梯度（80/100）」按钮（幂等可重复点击）。
    验证：迁移 applied；同主体双建 id=6/7 并存；SQL 造 85% 用量
    → 评估 tick 后 alerts 只出 80% 档事件（100% 档正确未触发）；
    测试用量与事件已清理，梯度规则保留作演示资产。
33. ✅ Usage 状态头（P6-2）
    → 每响应回写 X-Eatc-Quota-Remaining，取自额度预占返回值
    （原被 `_` 丢弃，零额外成本）：单桶=扣减后余量，链式预算=
    链上最紧桶；时序口径与业界 X-RateLimit-Remaining 一致（预占时点）。
    约定：-1（不限额）或 FailOpen 放行时不写头——头缺失明确表示
    「无有效余量可报告」。
    验证：租户 264 链式预算 100000 → 头值 6937（最紧桶）；
    租户 13 无预算 → 头缺失（正确行为）。
    排查插曲（运维）：E 盘 96% 超过 New API 默认 95% 磁盘保护阈值
    → 所有 relay 503 system_disk_overloaded；调
    performance_setting.monitor_disk_threshold=98 后恢复。
34. ✅ 策略 shadow 模式（P6-3）
    → 迁移 0016 给 policy_rules 加 shadow 列（规则级粒度，同一策略
    可混布强制+影子规则）。合并语义（IMPORTANT）：组内任一 shadow=true
    → 整组 shadow=true（保守方向：避免合并后影子标记丢失导致变强制）。
    网关行为：影子 deny/TPM/RPM 超限时 Allowed=true + Reason 带
    shadow_ 前缀 + ShadowHit=true，窗口计数照常累加（才能回答
    「若强制会拦多少」）；proxy 侧记 policy_shadow 指标 + Info 日志，
    不拒绝。注入检测无需此开关（默认就是只记录不阻断）。
    验证（E2E 双向）：shadow=true 的 TPM=1 规则 → 6 个请求全部 200
    放行，指标 eatc_gateway_rate_limited_total{upstream="policy_shadow"}=6，
    日志「策略影子命中（只记录不拦截）」；SQL 切 shadow=false 重新
    发布 → 同请求 429（policy 指标 +1）。规则 25 保留（shadow 态）。
35. ✅ Fallback 链路可视化（P6-4）
    → 探索发现三层缺口并全修：① 网关 attemptForward 的 base 是值传递，
    AttemptCount 改动传不回外层，attempt_count 恒为 1（真实 bug）——
    修复为挂 requestScope 指针回写；② 中间失败的尝试从不落库
    （只有最终事件）——转发循环内对失败尝试逐条上报（UNKNOWN 计量，
    usage_records 按 attempt_id 幂等）；③ 无详情接口与展示——迁移 0017
    给 usage_records 补 http_status/error_code 两列（IngestEvent 早已
    接收只是没落库），新增 GET /api/v1/usage/events/{request_id}/attempts
    （store 按 tenantID 强制过滤防跨租户探查），前端调用流水行
    attempt_count>1 显示徽标可点击，弹窗按时间升序展示
    「第几次→哪个上游→什么状态码→是否降级/成功」。
    验证：迁移 applied；单尝试请求新列落库（200/空）；详情 API 两步
    链路按序返回；浏览器实测 PASS（徽标「2 次 ↓」→ 弹窗
    503 降级 → 200 成功 → 关闭交互正常）。
    P6 收官回归：go vet 零告警；gateway 10 包 + controlplane 6 包
    go test 全绿；前端 npm run build 通过。

---

## 十一、配套文档

| 文档 | 内容 |
|---|---|
| [Phase0-组件调研报告.md](Phase0-组件调研报告.md) | 三大组件能力、接口、限制，含实测结论 |
| [Phase0-验证报告.md](Phase0-验证报告.md) | 四层链路实测证据、踩坑记录、复现步骤 |
| [架构决策-ADR-001-组件定位.md](架构决策-ADR-001-组件定位.md) | 组件定位与额度归属决策 |
| [../README.md](../README.md) | 快速开始、目录结构、注意事项 |
| [../deploy/obsv-integration/README.md](../deploy/obsv-integration/README.md) | 监控栈接入步骤与指标口径 |
