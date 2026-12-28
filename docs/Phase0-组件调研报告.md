# EATC Phase 0 组件调研报告

调研时间：2026-12-18
实测补充：2026-12-21（全部 P0 项已在本机跑通，详见 `Phase0-验证报告.md`）
调研方式：联网核实官方文档 / GitHub Release / 源码，未查到的一律标注"需实测"
目标环境：Windows 11 本机源码运行，不使用 Docker

> **实测结果标注约定**：✅ = 已实测通过；❌ = 已实测不可行；⚠️ = 实测与文档/预期有差异。

---

# 一、总体结论

| 组件 | 本机（Win11 无 Docker）可行性 | 定位 |
|---|---|---|
| Higress | ❌ 不可行（强依赖 K8s/Docker） | 生产形态目标架构，本机用自研 Go 入口代理平替 |
| New API | ✅ 可行（Go 单二进制 + SQLite 零依赖） | 应用凭证 / 渠道 / 基础用量层 |
| LiteLLM | ✅ 可行（pip 安装，uvloop 未遇问题） | 供应商适配 / 路由 / Fallback 层 |
| Prometheus/Grafana/Loki/OTel | 未启动调研（非 Phase 0 阻塞项） | 可观测性，后续阶段接入 |

本机 Phase 0 数据面形态（**已实测贯通**）：

```
业务应用
  → 自研 Go 入口代理 (:18080)      ← 平替 Higress 数据面入口
  → New API  (:3000, Go 单二进制, SQLite)
  → LiteLLM  (:4000, Python pip 运行)
  → 模型供应商（OpenAI 兼容）        ← 本机用协议测试桩替身
```

自研入口代理已实现并实测通过：OpenAI 兼容转发、SSE 流式、
模型名映射、多模型 Fallback、令牌桶限流、三态熔断、
统一 request_id 注入与回写、Prometheus 指标暴露。

---

# 二、Higress 调研结论

## 2.1 版本与形态

- 当前稳定版 v2.2.8（2026-11-30 发布），官方镜像在阿里云 ACR：`higress-registry.cn-hangzhou.cr.aliyuncs.com/higress/*`。
- 部署方式仅两种：K8s Helm、Docker Compose（higress-standalone）。`get-higress.sh` 脚本开头即检查 Docker，缺失直接退出。
- 无独立 K8s Operator；官方 CRD 只有 WasmPlugin / Http2Rpc / McpBridge。

## 2.2 Windows 不可行的依据链

1. 数据面 = Envoy，Envoy 于 2023-08-31 终止官方 Windows 支持；Istio 同样不支持 Windows。
2. higress-standalone 官方 README 明示"部署方案基于 Docker Compose"。
3. 官方 FAQ：虚拟机/物理机运行 = 只支持 Docker Compose。
4. hgctl 三个 profile（local-k8s / k8s / local-docker）全部依赖 Docker 或 K8s。
5. higress-console Releases 资产仅有 provenance JSON，无 Windows 包；控制台是 JDK 17+ Spring Boot，且依赖 Higress 核心（mock apiserver + controller），脱离 Docker/K8s 无法独立启动。

## 2.3 AI 网关能力（生产形态参考）

- ai-proxy 插件 v2.0.5，适配 30+ 供应商；modelMapping 支持精确/前缀/正则+捕获组。
- Fallback 三层：控制台 AI 路由降级（RAND/SEQ）、ai-proxy failover（阈值 3 / 5000ms）、retryOnFailure（仅非流式请求可重试，官方明示）。
- SSE 流式支持；Token 级限流 ai-token-ratelimit 依赖 Redis。
- 请求 ID：Envoy 原生注入 x-request-id；自定义生成规则官方未覆盖。
- 管理 API：Console REST（swagger openapi.json，/v1/ai/routes 等），Session Cookie + Basic Auth 兜底，可被自研控制面 Adapter 调用。
- 指标：route_upstream_model_consumer_metric_* 系列（input_token / output_token / llm_first_token_duration 等），抓取网关 15020 端口 /stats/prometheus。

## 2.4 已知坑（社区 issue）

- 多模态接入不完善（#5332）；MCP tool calling 仍是设计提案（#5050）。
- Claude 流式 message_delta token 累计语义问题（#5559）、ai-statistics 统计偏差（#5485）。
- 请求体重复 model 字段被直接拒绝（#5124）。

## 2.5 能力差距清单（若本机不用 Higress，入口层需自研补齐）

| Higress 能力 | 差距等级 | 补齐归属 |
|---|---|---|
| 协议转换 / provider 适配 | 低 | New API + LiteLLM 已覆盖 |
| 模型名映射 | 低 | New API model_mapping / LiteLLM model_name 别名 |
| 多模型 fallback / 熔断 | 高 | LiteLLM fallbacks 部分补齐，语义不完全等价 |
| Token 级限流 / 配额 | 高 | 需自研或 LiteLLM budget |
| 语义缓存 | 中 | 无平替，MVP 不做 |
| 统一 AI 指标体系 | 中高 | 需自研指标命名 |

---

# 三、New API 调研结论

## 3.1 版本与运行

- 最新稳定版 v1.0.0-rc.53（2026-12-17），仓库已迁移至 QuantumNous/new-api（Calcium-Ion 重定向）。
- Go + Gin + GORM 单二进制，前端 go:embed 内置；go.mod 声明 go 1.26.10；AGPL-3.0。
- 默认端口 3000；Windows 有官方 release exe（new-api-v1.0.0-rc.53.exe，自带前端）。
- 数据库：SQLite 默认零依赖（SQLITE_PATH 变量，DSN 自带 busy_timeout+WAL+immediate）；PG/MySQL 走 SQL_DSN；ClickHouse 仅日志库。

## 3.2 初始化（无头，不需网页点击）

- GET /api/setup 查状态；POST /api/setup 创建 root（body 含 username/password/confirmPassword/SelfUseModeEnabled）。
- 兜底逻辑：DB 空时自动建 root/123456。

## 3.3 管理 API（Adapter 对接依据）

- 认证：Bearer access_token（PAT 带 scope），建议控制面用 PAT 不依赖会话。
- Token CRUD：POST/PUT/DELETE /api/token/，创建响应不含 key；明文 key 存库可经 POST /api/token/:id/key 随时取回（列表只给掩码）。
- Token 字段直接支撑 M04/M05：remain_quota（额度）、unlimited_quota、model_limits_enabled + model_limits（模型白名单）、group（分组）、expired_time（-1 永不过期）、allow_ips。
- Channel CRUD：POST/PUT /api/channel/，GET /api/channel/test/:id 测试，GET /api/channel/fetch_models/:id 拉模型。
- 日志：GET /api/log/（Admin）、/api/log/self、/api/log/stat、/api/log/export（NDJSON）。

## 3.4 请求 ID 关联（去重的关键发现）

- New API 本地生成 request_id，写回响应头 X-Oneapi-Request-Id，落库 logs.request_id（有独立索引）。
- 上游 ID 捕获逻辑：service/http.go 中，仅当上游响应头名为 X-Oneapi-Request-Id 时捕获为 upstream_request_id 落库。
- ⚠️ **实测修正**：`middleware/request-id.go` 中 `common.NewRequestId()` **无条件生成新 ID，
  不采纳客户端传入的 `X-Oneapi-Request-Id`**。客户端 ID 在 New API 这一层即被丢弃，
  且 New API 也不会把自定义头转发给上游 —— **HTTP 头透传路径不通**。
  最终改用请求体 `metadata.request_id` 承载（详见第五节与验证报告 3.3）。
- ✅ **实测通过**：上游响应头携带 `X-Oneapi-Request-Id` 时，
  New API 确实捕获为 `logs.upstream_request_id` 落库（流式与非流式均生效）。
  实测值示例：`upstream_request_id = req_e2e_ns_101`，与入口代理注入的 ID 完全一致。

## 3.5 usage 读取与计费时序

- 非流式：上游 usage.prompt_tokens == 0 时 New API 本地估算（tokenizer），并回写进返回给客户端的响应体。
- 流式：SSE 无 usage 时用 ResponseText2Usage 估算；兼容网关把 usage 放倒数第二个事件的场景有回退读取。
- 影响：必须保证 LiteLLM 侧始终返回 usage（流式开 stream_options.include_usage），否则两侧 token 数不可比、且 New API 记的是估算值。
- 计费时序：PreConsumeBilling 预扣（不足 403 拒绝）→ SettleBilling 多退少补 → 失败 Refund；进程中途崩溃预扣不自动退。
- 渠道重试会产生多条日志（admin_info.use_channel 记录链路），统计必须按 request_id 聚合，不能按条数。

## 3.6 接 LiteLLM 作上游渠道

- 可行：渠道类型 1 = OpenAI，base_url 填 http://host:4000（不含路径）+ key。
- 渠道字段含 model_mapping、status_code_mapping（有安全确认门槛）、param_override、header_override、priority/weight。

## 3.7 需实测验证清单（已实测结论）

| # | 项 | 实测结论 |
|---|---|---|
| P0 | 让 LiteLLM 返回 X-Oneapi-Request-Id，验证 `logs.upstream_request_id` 落库 | ✅ 通过（非流式与流式均生效） |
| P0 | 客户端传入 X-Request-Id 是否被采纳 | ❌ **不采纳**，强制自生成；改走 metadata 通道 |
| P0 | release exe 是否自带前端、SQLite 下无头初始化 | ✅ 通过（exe 146MB 含前端；SQLite 零依赖启动） |
| P0 | 模型未配置定价时调用 | ❌ 拒绝：`Model xxx price not configured`，须配 `ModelRatio` |
| P0 | 渠道测试接口对 LiteLLM 的兼容性 | ⚠️ 需先配好定价，否则测试失败 |
| P1 | 令牌明文 key 获取路径 | ✅ `POST /api/token/:id/key` → `data.key`（长度 48） |
| P1 | 令牌列表返回结构 | ⚠️ 分页数据在 `data.items`，**不是** `data.records` |
| P1 | 创建渠道的请求体结构 | ⚠️ v1.0.0-rc.53 为嵌套 `{"channel":{...},"mode":"single"}`，平铺会报 `channel cannot be empty` |
| P1 | SQLite 并发写日志压力（database is locked） | 未压测，留待 Phase 1 |
| P1 | 429/500 错误码透传 | ✅ 渠道级 `header_override` 可配置；503 熔断由自研代理侧产生 |
| P2 | AGPL-3.0 私有化交付的法务边界 | 待法务确认 |

## 3.8 计费与额度（PRD 硬约束相关）

- ⚠️ **实测确认**：`ModelRatio` 是 `model → 系数` 的映射，
  需通过 `PUT /api/option/` 以 `{"key":"ModelRatio","value":"{...JSON...}"}` 写入。
- ⚠️ **不要用自用模式绕过定价报错**：`SelfUseModeEnabled` 会让
  `controller/model.go:242` 走 `acceptUnsetRatioModel` 分支跳过计费，
  与 PRD 要求的「预算硬上限必须在请求路径做可靠额度预留」直接冲突。
- 计费时序（源码确认）：`PreConsumeBilling` 预扣（不足 403 拒绝）→
  `SettleBilling` 多退少补 → 失败 `Refund`；**进程中途崩溃预扣不自动退**。
  这正是「事后扣费」语义的风险点，与既有项目
  `基于Higress的ai网关` 的否决理由一致（见验证报告 8.1 待决事项）。
- 渠道重试会产生多条日志（`admin_info.use_channel` 记录链路），
  统计必须按 `request_id` 聚合，不能按条数计。

---

# 四、LiteLLM 调研结论

## 4.1 版本与运行

- GitHub 最新 Release v1.113.1（2026-12-09）；文档站 API 标注 1.113.4；OpenAPI 规范 1.114.1。生产建议锁 v1.113.x。
- 端口 4000；config.yaml 五大顶层块：model_list / router_settings / litellm_settings / general_settings / environment_variables；支持 include 拆分。
- Windows 无官方支持声明；uvloop 仅 Unix，pip install "litellm[proxy]" 历史上有编译失败记录，需实测（缓解：waitress 或纯 asyncio 入口启动 litellm.proxy.proxy_server）。
- 不配 DATABASE_URL 可纯转发启动（master key 可用、OpenAI 兼容转发正常）；虚拟密钥请求报 No connected db，budget 不生效。
- SQLite 官方示例全部是 PostgreSQL；SQLite 支持未覆盖，需实测（并发写锁风险高）。

## 4.2 管理 API

- /v1/models 轻量列表；/model/info 详细部署信息（定价、mode、model_info.id）。
- /health/liveliness 无鉴权；/health/readiness 查 DB 连接，不可达 503。
- /key/generate、/key/update、/key/delete、/key/regenerate：POST，Bearer master_key（sk- 前缀），前置条件 master key + PostgreSQL。
- /spend/logs：支持 start_date/end_date、summarize、request_id 过滤；/global/spend/* 系列需实测确认。
- /config/update 存在（热更新 routing_groups）；曾有 CVE-2026-35029 鉴权缺失 RCE，必须升级修复版并对管理端口做网络隔离。/config/reload 官方未覆盖。

## 4.3 路由与容错

- model_name = 客户端别名（同名即负载均衡组）；litellm_params.model = 实际上游模型串；model_info.id = 部署唯一 ID（响应头 x-litellm-model-id 回显）。
- routing_strategy：simple-shuffle（默认）、least-busy、usage-based-routing（官方标注 bad for perf）、latency-based-routing、cost-based-routing；order 字段做部署优先级。
- fallbacks 写法：router_settings.fallbacks: [{"主模型名": ["备模型名"]}]，触发条件 = 组内重试耗尽后切组；响应头 x-litellm-attempted-fallbacks / x-litellm-fallback-reason 可观测。
- allowed_fails / cooldown_time 在 router_settings 收录，支持 Redis 共享冷却状态；具体默认值需实测。

## 4.4 用量事件推送（自研用量中心关键路径）

- Custom Callback（推荐）：Python 类继承 CustomLogger，实现 async_log_success_event / async_log_failure_event，自行 httpx POST 到自研用量中心；逐条实时，免轮询 DB。
- ⚠️ **实测修正：挂载位置与形式**。必须写在 `litellm_settings.callbacks`（**不是** `success_callback`），
  且必须指向**模块级实例**而非类：

  ```yaml
  litellm_settings:
    callbacks: ["eATC_callbacks.proxy_handler_instance"]
  ```
  ```python
  # eATC_callbacks.py 文件末尾
  proxy_handler_instance = EATCUsageSink()
  ```

  踩坑过程：用 `success_callback` 时能力检测扫描的是 `litellm.callbacks`（空），
  `has_post_call_response_headers=False`，hook 被**整体静默跳过**（无任何报错）；
  改用 `callbacks` 后指向类又报 `resolved to the class ..., which is neither a CustomLogger instance nor a callable`。
- ⚠️ **实测修正：usage 取值位置**。`kwargs["usage"]` 通常不存在，
  真实 usage 挂在 `response_obj.usage`（`ModelResponse` 对象，需兼容 dict 与 pydantic 两种形态）。
  取不到时必须显式标记 `measurement_type=UNKNOWN`，**绝不伪造数值**。
- ⚠️ **实测修正：上游请求 ID 提取位置**。LiteLLM 把供应商响应头以 `llm_provider-` 前缀存入
  `response_obj._hidden_params["additional_headers"]`（即 `llm_provider-x-request-id`），
  **不是** `litellm_params.provider_response_headers`。
- ✅ **实测通过**：`async_post_call_response_headers_hook` 可成功回写自定义响应头
  `X-Oneapi-Request-Id`，这是打通 New API `upstream_request_id` 的关键钩子。
- 标准载荷（StandardLoggingPayload）确认含：id、trace_id、response_cost、prompt/completion/total_tokens、startTime/endTime/completionStartTime（流式首 token 时间）、requester_metadata。
- 自有标识 x-litellm-call-id；上游响应头以 llm_provider- 前缀透传。
- OTel：callbacks: ["otel"] + OTEL_EXPORTER=otlp_http / OTEL_ENDPOINT；v2 需 LITELLM_OTEL_V2=true；请求头 x-litellm-trace-id 贯穿会话。

## 4.5 流式统计与计费坑

- 流式 usage 依赖上游返回（OpenAI 系需 stream_options.include_usage）；估算 token 开关与 ACTUAL/ESTIMATED 标记官方未覆盖，需实测。
- 官方承认成本偏差场景（缓存 token、重试/回退计价）有专门排查文档。
- 与 New API 串联双记账：两家各自记账必然双份 spend，需在账务层归一，只允许一层对外计费。

## 4.6 最小可用 config.yaml（本机 pip 运行，先纯转发）

```yaml
model_list:
  - model_name: gpt-4o-main            # 客户端请求别名（负载均衡组）
    litellm_params:
      model: openai/gpt-4o             # 实际上游模型串
      api_key: os.environ/UPSTREAM_KEY
  - model_name: gpt-4o-backup          # 回退目标组
    litellm_params:
      model: openai/gpt-4o-mini
      api_key: os.environ/UPSTREAM_KEY

router_settings:
  routing_strategy: simple-shuffle
  fallbacks: [{"gpt-4o-main": ["gpt-4o-backup"]}]
  num_retries: 2
  allowed_fails: 3
  cooldown_time: 30

litellm_settings:
  drop_params: true
  # 接 PG 后启用逐条事件推送：
  # success_callback: ["mysink.UsageSink"]

general_settings:
  master_key: os.environ/LITELLM_MASTER_KEY   # 必须 sk- 开头
  # database_url: os.environ/DATABASE_URL     # PostgreSQL；key/budget/spend 必需
```

## 4.7 需实测验证清单（已实测结论）

| # | 项 | 实测结论 |
|---|---|---|
| 1 | pip install "litellm[proxy]" 在 Windows 的 uvloop/编译依赖问题 | ✅ 未遇问题，`litellm[proxy]==1.113.1` 直接装成 |
| 1b | 正确启动入口 | ⚠️ 是 `litellm.proxy.proxy_cli`（`python -m litellm` 会报 `No module named litellm.__main__`） |
| 1c | 启动耗时 | ⚠️ 约 25 秒。拉取远程价格表超时重试 3 次（约 20 秒）后回退本地备份表，**需等就绪再验证** |
| 2 | SQLite DATABASE_URL 是否可启动并写 spend_logs | 未测（本机用不配 DB 的纯转发形态） |
| 3 | /spend/logs 逐字段、/global/spend/* 端点、/config/reload | 未测（需 DB） |
| 4 | spend_logs 是否记录上游 x-request-id | ⚠️ 改用自定义回调方案，`additional_headers` 中可取到上游 ID |
| 5 | 流式估算 token 开关与 ESTIMATED 标记 | ✅ 自定义回调中实测 `measurement_type=ACTUAL`，token 精确（7/5/12） |
| 6 | /config/update 热更新粒度与 CVE 修复状态 | 未测 |
| 7 | Fallback 触发 | ✅ 实测通过：`eatc-broken`（恒 500）→ `eatc-backup`，返回 200 且实际模型为 `mock-gpt-4o` |

---

# 五、统一请求 ID 关联方案（Phase 0 核心验证项 · 已实测通过）

链路各环节的 ID 现状：

| 环节 | 自有 ID | 上游 ID 捕获 |
|---|---|---|
| 自研入口代理 | `x-request-id`（客户端可传，否则自生成），响应头回写 | — |
| New API | request_id（写响应头 X-Oneapi-Request-Id，落库有索引） | 仅捕获名为 X-Oneapi-Request-Id 的上游头 |
| LiteLLM | x-litellm-call-id / x-litellm-trace-id | 上游头加 llm_provider- 前缀透传 |
| 模型供应商 | x-request-id（如 OpenAI 返回） | - |

## 5.1 方案演进

**初版方案（HTTP 头透传）→ ❌ 实测不通**

原计划：客户端传 `x-request-id` → New API 透传 → LiteLLM 回写 `X-Oneapi-Request-Id`。

实测发现两个断点：

1. New API 的 `middleware/request-id.go` 中 `common.NewRequestId()` 无条件生成新 ID，
   **不读取客户端传入的 `X-Oneapi-Request-Id`** —— 客户端 ID 在这一层就被丢弃。
2. New API 不把自定义头转发给上游。渠道虽支持 `header_override` 透传
   （`{client_header:x-request-id}` 语法），但第 1 步已让客户端头不存在，
   透传规则拿不到值，链路自此断裂。

**最终方案（请求体 metadata 承载）→ ✅ 实测通过**

```
入口代理 → 请求体 metadata.request_id = "req_xxx"
              ↓ OpenAI 兼容标准字段，New API 的 OpenAI 适配器不拦截不改写
           LiteLLM 从 litellm_params.metadata 读出
              ↓ 回调 async_post_call_response_headers_hook 回写响应头
           New API 捕获 X-Oneapi-Request-Id → logs.upstream_request_id
```

选 metadata 而非自定义头的理由：它是 OpenAI 兼容协议的标准透传字段，
不依赖任何组件的私有扩展，因此不会被中间层的头过滤规则拦下。

## 5.2 实测关联结果

一次请求 `req_e2e_ns_101` 的四层记录：

| 层 | 位置 | 值 |
|---|---|---|
| 入口代理 | 响应头 `X-Request-Id` | `req_e2e_ns_101` |
| New API | `logs.request_id` | `202612210310246401066008268d9d6SMpL8ULV`（自生成） |
| New API | `logs.upstream_request_id` | **`req_e2e_ns_101`** ✅ |
| LiteLLM | 回调事件 `request_id` | **`req_e2e_ns_101`** ✅ |
| LiteLLM | 回调事件 `call_id` | `5c2d354f-266f-4bae-9a0c-f56371f52953` |
| LiteLLM | 回调事件 `upstream_request_id` | `mockup-1797822625117644900`（供应商侧） |

即 `req_xxx` 一个 ID 即可贯穿入口代理、New API 日志、LiteLLM 用量事件三层。

## 5.3 给自研用量中心的双键设计

- **主键**：`req_xxx`（统一请求 ID），跨组件唯一。
- **副键**：`call_id`（LiteLLM `litellm_call_id`），用于在 LiteLLM 内部
  区分同一次请求的多次上游尝试（Fallback / 重试）。
- **上游键**：`upstream_request_id`，用于与模型供应商侧工单/日志对账。
- 落库后按主键聚合（New API 渠道重试会产生多条日志，不能按条数统计）。

## 5.4 仍需注意的边界

- LiteLLM 的 `x-litellm-call-id` 与 New API 的 `request_id` 是**两套独立 ID**，
  不要混用；跨层关联一律以 `req_xxx` 为准。
- 流式路径下 New API 同样捕获 `upstream_request_id`（已实测），
  但流式的 Token 统计依赖上游返回 usage，两侧口径需统一（见 4.5）。

---

# 六、依据链接汇总

- Higress：github.com/higress-group/higress（Release v2.2.8）、higress-group/higress-standalone、higress-group/higress-console、higress.cn/docs（quickstart / faq / ai-proxy / log / configmap）、higress.ai/swagger/openapi.json、envoyproxy.io（Windows 支持终止）
- New API：github.com/QuantumNous/new-api（releases / go.mod / router/api-router.go / controller/token.go / controller/channel.go:781 / controller/option.go:29-36,138-141 / controller/setup.go:107,111 / controller/model.go:242 / middleware/request-id.go / model/log.go / model/log_other.go / service/http.go / service/billing.go / relay/channel/openai/relay-openai.go / relay/channel/api_request.go:154-215,286-320 / relay/common/override.go / relay/common/relay_info.go:290-330 / constant/channel.go）、docs.newapi.pro
- LiteLLM：docs.litellm.ai（docker_quick_start / configs / health / virtual_keys / cost_tracking / logging_spec / response_headers / routing / load_balancing / reliability / custom_callback / opentelemetry_integration / troubleshoot/cost_discrepancy）、github.com/BerriAI/litellm/releases、research.checkpoint.com（CVE-2026-35029）
- 本机源码位置：`C:\Users\chenzc\AppData\Local\Temp\new-api-src`（sparse-checkout：controller / relaykit / model / relay / common / setting / middleware）

---

# 七、配套文档

- `docs/Phase0-验证报告.md` —— Phase 0 实测证据、缺陷修复记录、踩坑清单、复现步骤
- `tests/verify-chain.ps1` —— 四层链路自动化验证（17 项断言）
- `tests/verify-guard.ps1` —— 限流与熔断自动化验证（8 项断言）
