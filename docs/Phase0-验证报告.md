# EATC Phase 0 本机验证报告

> 验证目标：在**不使用 Docker**、全部组件**源码/二进制本机运行**的前提下，
> 打通「入口代理 → New API → LiteLLM → 模型供应商」四层数据面链路，
> 并验证 PRD 要求的六项核心能力具备真实运行时证据。
>
> 报告日期：2026-12-21
> 验证形态：本机单进程链式部署（Windows 11 / PowerShell 5）

---

## 一、验证结论摘要

| # | PRD 核心要求 | 验证结果 | 证据来源 |
|---|---|---|---|
| 1 | OpenAI 兼容接口 | ✅ 通过 | 用例1，`/v1/chat/completions` 返回标准 `chat.completion` 结构 |
| 2 | SSE 流式转发 | ✅ 通过 | 用例2，`Content-Type: text/event-stream`，多帧逐字返回 |
| 3 | 模型名映射 | ✅ 通过 | 用例3，`eatc-broken` → `eatc-backup` → 实际应答模型 `mock-gpt-4o` |
| 4 | 多模型 Fallback | ✅ 通过 | 用例3，故障模型经降级后返回 200，由备份模型应答 |
| 5 | Token 级限流 | ✅ 通过 | 限流用例，超配额返回 429 + `Retry-After` 头 |
| 6 | 统一 request_id 全链路关联 | ✅ 通过 | 用例5/6，New API `upstream_request_id` 与 LiteLLM 用量事件均记录同一 ID |

**自动化验证结果**：`tests/verify-chain.ps1` 17 项断言全部通过；
`tests/verify-guard.ps1` 8 项断言全部通过。

---

## 二、验证拓扑

```
业务应用 / curl
      │  x-request-id: req_xxx
      ▼
┌────────────────────────────────────────┐
│ 自研 Go 入口代理  127.0.0.1:18080     │  ← 平替 Higress 数据面入口
│  · 路由与统一入口                       │
│  · x-request-id 注入 + 响应回写         │
│  · 请求体 metadata.request_id 注入       │
│  · 令牌桶限流 / 三态熔断                │
│  · Prometheus 指标暴露 (/metrics)        │
└────────────────────────────────────────┘
      │  metadata.request_id（请求体承载）
      ▼
┌────────────────────────────────────────┐
│ New API v1.0.0-rc.53  127.0.0.1:3000  │  ← 凭证/渠道/计费层
│  · SQLite 零外部依赖                    │
│  · 渠道管理 / 令牌签发                  │
│  · 模型定价与额度扣减                    │
│  · 日志落库 logs.request_id              │
│         logs.upstream_request_id        │
└────────────────────────────────────────┘
      │  X-Oneapi-Request-Id（响应头回写）
      ▼
┌────────────────────────────────────────┐
│ LiteLLM Proxy v1.113.1  127.0.0.1:4000│  ← 供应商适配/路由/Fallback
│  · model_list + router_settings         │
│  · 三层 Fallback                         │
│  · 自定义回调 eATC_callbacks            │
└────────────────────────────────────────┘
      │
      ▼
┌────────────────────────────────────────┐
│ 协议测试桩  127.0.0.1:4100              │  ← 模型供应商替身
│  · mock-gpt-4o 正常 / mock-fail 恒 500  │
│  · mock-slow 延迟 30s                    │
└────────────────────────────────────────┘
```

---

## 三、统一 request_id 关联机制（本次验证的核心难点）

### 3.1 问题本质

需求是「一个 ID 贯穿四层」。但各组件的 ID 机制互不相同：

| 组件 | ID 机制 | 落点 |
|---|---|---|
| 入口代理 | `x-request-id`（客户端可传，否则自生成） | 响应头回写 |
| New API | **强制自生成** `X-Oneapi-Request-Id`，不采纳客户端传入 | `logs.request_id` |
| LiteLLM | 自生成 `litellm_call_id`（UUID） | 回调事件 |
| 供应商 | 自回传 `x-request-id` | 供应商侧日志 |

### 3.2 实测结论：头部透传路径不可用

首轮尝试走「HTTP 头透传」路线，实测**失败**：

1. New API 的 `middleware/request-id.go` 中 `common.NewRequestId()` 无条件生成新 ID，
   **不读取客户端传入的 `X-Oneapi-Request-Id`**，客户端的 ID 在这一层即被丢弃。
2. New API 也不会把自定义头转发给上游（`header_override` 虽可配置透传，
   但要求客户端头存在，而客户端头在第 1 步已被丢弃，链路自此断裂）。

### 3.3 最终方案：请求体 metadata 承载

改为在**请求体**中承载统一 ID：

```
入口代理 → 请求体 metadata.request_id = "req_xxx"
              ↓ 原样透传（New API 的 OpenAI 适配器不特殊处理 metadata）
           LiteLLM 从 litellm_params.metadata 读出
              ↓ 回调回写响应头 X-Oneapi-Request-Id: req_xxx
           New API 捕获该头 → logs.upstream_request_id = "req_xxx"
```

**关键实现点**（`gateway/internal/proxy/proxy.go` 的 `injectRequestIDMetadata`）：

- 仅改写 `Content-Type: application/json` 的请求体，非 JSON 请求原样透传
- 请求体超过 10 MB 不改写，避免为注入一个 ID 把大请求读进内存
- 解析失败时还原原始请求体，绝不阻断主链路
- 保留客户端原有 `metadata` 字段，仅合并 `request_id` 键

**为什么 metadata 可靠**：OpenAI 兼容协议中 `metadata` 是标准透传字段，
New API 的 OpenAI 渠道适配器（`relay/channel/openai/`）不拦截、不改写该字段，
LiteLLM 也会把它放进 `litellm_params.metadata` 供回调读取。

### 3.4 实测关联结果

一次请求 `req_e2e_ns_101` 的四层记录：

| 层 | 记录位置 | 记录值 |
|---|---|---|
| 入口代理 | 响应头 `X-Request-Id` | `req_e2e_ns_101` |
| 入口代理 | 请求体 `metadata.request_id` | `req_e2e_ns_101` |
| New API | `logs.request_id` | `202612210310246401066008268d9d6SMpL8ULV`（New API 自生成） |
| New API | `logs.upstream_request_id` | **`req_e2e_ns_101`** ← 关联命中 |
| LiteLLM | 用量事件 `request_id` | **`req_e2e_ns_101`** ← 关联命中 |
| LiteLLM | 用量事件 `call_id` | `5c2d354f-266f-4bae-9a0c-f56371f52953` |
| LiteLLM | 用量事件 `upstream_request_id` | `mockup-1797822625117644900` ← 供应商侧 ID |
| 供应商 | 响应头 `x-request-id` | `mockup-1797822625117644900` |

即：自研代理的 ID ⟷ New API 的 `upstream_request_id` ⟷ LiteLLM 事件的 `request_id`
三处完全一致，可直接用 `req_xxx` 一次查询贯穿所有层。

---

## 四、自动化验证脚本

### 4.1 `tests/verify-chain.ps1` — 四层链路验证（17 项断言）

```powershell
powershell -ExecutionPolicy Bypass -File tests/verify-chain.ps1
```

覆盖用例：

| 用例 | 验证内容 |
|---|---|
| 1 | 非流式调用 200；响应回写 `x-request-id` 与请求一致；New API 返回自身 ID；Token 用量非零 |
| 2 | SSE：200 + `text/event-stream` + ≥2 个数据帧 |
| 3 | Fallback：`eatc-broken`（恒 500）经降级返回 200，实际应答模型为 `mock-gpt-4o` |
| 4 | 指标端点暴露 `request_total` / `request_duration_seconds` / `upstream_health` |
| 5 | New API 日志 `upstream_request_id` 命中我们的统一 ID；Token 用量落库 |
| 6 | LiteLLM 用量事件含统一 ID、`measurement_type=ACTUAL`、含供应商请求 ID |

实际输出：

```
【用例1】非流式调用与统一请求 ID 贯通
  [通过] HTTP 状态码为 200
  [通过] 响应回写 x-request-id 与请求一致
  [通过] New API 返回自身请求 ID
  [通过] 返回 Token 用量统计
...
=== 验证结果 ===
通过: 17  失败: 0
全部用例通过。
```

### 4.2 `tests/verify-guard.ps1` — 限流与熔断验证（8 项断言）

```powershell
powershell -ExecutionPolicy Bypass -File tests/verify-guard.ps1
```

以 `gateway/configs/gateway-guard.yaml` 启动独立实例（18090 端口），
上游指向无人监听的 19999 端口制造确定性失败：

```
【限流】per_key_rpm=2, burst=1
  状态码序列: 502,502,429,429,429
  [通过] 超出配额后返回 429
  [通过] 配额内请求未被限流
  [通过] 限流响应带 Retry-After 头
  [通过] 限流计数已暴露到指标

【熔断】上游不可达, failure_threshold=3
  状态码序列: 502,503,503,503,503,503,503,503
  [通过] 熔断后返回 503
  [通过] 熔断前为上游错误 502
  [通过] 熔断计数已暴露到指标
  [通过] 上游健康指标已置为不可用
```

`502,503,503,...` 的序列精确体现了「连续 3 次失败 → 熔断打开 → 后续直接 503 拒绝」。

---

## 五、实测中修正的缺陷

本次验证共发现并修复 3 个真实缺陷（非测试脚本问题）：

### 5.1 指标被 1xx 中间响应污染

**现象**：`eatc_gateway_request_total{status="100"}` 出现计数。

**根因**：Go 的 `httputil.ReverseProxy` 通过 `ClientTrace.Got1xxResponse`
把 1xx 中间响应（如 `100 Continue`）也转发给客户端，原 `statusRecorder`
把首次 `WriteHeader` 的 100 当作最终状态码记录，导致成功率统计失真。

**修复**：`statusRecorder.WriteHeader` 忽略 1xx（`gateway/internal/proxy/proxy.go`）。

```go
// 1xx 是中间响应（如 100 Continue），不是最终状态码。
// Go 的 ReverseProxy 会通过 ClientTrace.Got1xxResponse 把 1xx
// 转发给客户端，若在此处记录会把指标污染成 status="100"，
// 导致成功率统计失真。因此 1xx 只透传不记录。
if code >= 100 && code < 200 {
    r.ResponseWriter.WriteHeader(code)
    return
}
```

### 5.2 LiteLLM 回调的 Token 统计全为 null

**现象**：用量事件 `input_tokens` / `output_tokens` 均为 null，
`measurement_type` 恒为 `UNKNOWN`。

**根因**：`kwargs["usage"]` 在 LiteLLM 中通常不存在，
真实 usage 挂在 `response_obj.usage`（`ModelResponse` 对象）上。

**修复**：回调优先取 `response_obj.usage`，兼容 dict 与 pydantic 两种形态，
取不到时**明确标记 UNKNOWN，绝不伪造数值**。

### 5.3 供应商请求 ID 提取位置错误

**现象**：用量事件 `upstream_request_id` 恒为 null。

**根因**：LiteLLM 把供应商响应头以 `llm_provider-{header}` 前缀存入
`response_obj._hidden_params["additional_headers"]`，
即 `x-request-id` → `llm_provider-x-request-id`，
而非原先假定的 `litellm_params.provider_response_headers`。

**修复**：新增 `_extract_upstream_request_id()`，按
`additional_headers` → `provider_response_headers` 顺序查找。

---

## 六、踩坑记录（配置与接口细节）

这些是实测确认的行为差异，后续开发直接照做即可。

### 6.1 New API 渠道测试报「模型未配置价格」

**现象**：`Model eatc-main price not configured`

**原因**：New API 调用前必须按 `ModelRatio` 折算额度，未配置定价的模型直接拒绝。

**解决**：调用 `PUT /api/option/` 设置
`{"key":"ModelRatio","value":"{\"eatc-main\":1.25,\"eatc-backup\":1.25,\"eatc-broken\":1.25}"}`。

> 注意：不要用「自用模式」（`SelfUseModeEnabled`）绕过。
> 自用模式会跳过计费，与 PRD 要求的预算硬上限直接冲突。

### 6.2 New API 创建渠道的请求体是嵌套结构

v1.0.0-rc.53 需要 `{"channel": {...}, "mode": "single"}`，
平铺字段会被判为 `channel cannot be empty`。源码依据：`controller/channel.go:781`。

### 6.3 令牌列表字段名不是 `records`

`GET /api/token/` 返回的分页数据在 `data.items`（不是 `data.records`）。
令牌明文 key 需再调 `POST /api/token/:id/key`，从 `data.key` 读取。

### 6.4 LiteLLM 回调必须挂在 `litellm_settings.callbacks` 且指向实例

```yaml
litellm_settings:
  callbacks: ["eATC_callbacks.proxy_handler_instance"]
```

- 用 `success_callback` 不生效：能力检测扫描 `litellm.callbacks`（空），
  `has_post_call_response_headers=False`，hook 被整体静默跳过。
- 指向类会报错：`resolved to the class ..., which is neither a CustomLogger instance nor a callable`。
  必须在模块末尾导出实例：`proxy_handler_instance = EATCUsageSink()`。

### 6.5 PowerShell 5 编码陷阱

- **.ps1 必须存为 UTF-8 with BOM**：无 BOM 时按 ANSI(GBK) 读取，中文乱码会破坏引号解析，
  报「字符串缺少终止符」。
- **读取 JSON/日志必须显式 UTF-8**：`Get-Content` 默认 GBK，中文被破坏导致 `ConvertFrom-Json` 失败。
  用 `[System.IO.File]::ReadAllText($path, [System.Text.Encoding]::UTF8)`。
- **被进程占用的文件**：`File.ReadAllLines` 会抛「文件正被另一进程使用」，
  需用 `FileShare.ReadWrite` 打开。

### 6.6 LiteLLM 启动需要时间且会超时重试

启动时尝试拉取远程价格表
`https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json`，
本机网络不通时会重试 3 次（约 20 秒）后才回退到本地备份表。
**必须在就绪后再发起验证**，否则会得到 500。

启动命令（注意入口模块是 `litellm.proxy.proxy_cli`，不是 `litellm`）：

```powershell
& runtime\litellm-venv\Scripts\python.exe -m litellm.proxy.proxy_cli --config config.yaml --port 4000
```

---

## 七、复现步骤

```powershell
# 1. 构建
powershell -ExecutionPolicy Bypass -File scripts\build.ps1

# 2. 启动四个组件（各自独立窗口或后台任务）
#    - 协议测试桩：runtime\mockupstream.exe -listen 127.0.0.1:4100
#    - New API：deploy\newapi\new-api-v1.0.0-rc.53.exe --port 3000 --log-dir runtime\logs
#    - LiteLLM：见 6.6
#    - 入口代理：runtime\gateway.exe -config gateway\configs\gateway.yaml

# 3. 初始化渠道与令牌（幂等，会清理同名旧令牌）
powershell -ExecutionPolicy Bypass -File scripts\setup-newapi-channel.ps1

# 4. 验证
powershell -ExecutionPolicy Bypass -File tests\verify-chain.ps1
powershell -ExecutionPolicy Bypass -File tests\verify-guard.ps1
```

---

## 八、遗留事项与下一步

### 8.1 架构决策（已落盘）

详见 `docs/架构决策-ADR-001-组件定位.md`。

| 项 | 决策 |
|---|---|
| 入口层 | 自研 Go 入口代理平替 Higress 数据面 |
| New API 定位 | **降级为渠道凭证层**（渠道/令牌/协议适配/日志），不参与额度判定 |
| 额度硬上限 | 自研 quota sidecar + Redis Lua 原子预占—结算 |
| Phase 1 重点 | 可观测性栈接入 |

### 8.2 补齐的请求标识体系

Phase 0 之后的增量（已实现 + 11 项单元测试）：

| ID | 层级 | 稳定性 | 用途 | 参与额度 |
|---|---|---|---|---|
| `request_id` | 逻辑请求 | 跨尝试稳定 | 观测、对账 | ❌ |
| `attempt_id` | 单次尝试 | 每次打上游唯一 | **额度预占幂等键** | ✅ |
| `consumer` | 消费方 | 稳定（凭证哈希前缀） | 租户/令牌维度 | ✅ |

**为什么必须有 attempt_id**：网关遇 429/5xx 会重试，同一 `request_id` 打上游多次。
若按 `request_id` 预占，第二次命中幂等不扣额度，但上游照样真实消耗 ——
账上记 1 倍、上游花 N 倍，静默超卖（SDK 重试 × 网关重试最多放大 9 倍）。

**为什么幂等键要绑定 consumer**：客户端可任意设置 `x-request-id`，
直接当幂等键则重复提交同一 id 就能反复获得免费额度。

实测响应头：

```
HTTP/1.1 200 OK
X-Attempt-Id: req_20261221T035749_ba36347d_1
X-Eatc-Consumer: auth:d5626138028b2835      ← 凭证脱敏为哈希前缀
X-Request-Id: req_idtest_002                ← 客户端原值
```

实现位置：`gateway/internal/proxy/requestid.go`，
单测：`gateway/internal/proxy/requestid_test.go`（11 项，全部通过）。

### 8.3 响应头过滤

LiteLLM 会把供应商响应头以 `llm_provider-` 前缀原样透传（如 `Llm_provider-X-Request-Id`）。
这类头属于组件内部实现细节，对业务方无意义且泄漏上游拓扑，
已在入口代理用 `ModifyResponse` 统一剔除。

### 8.4 Phase 1 待办

- 可观测性栈接入：Prometheus 抓取 `/metrics`、Grafana 看板、Loki 收日志、OTel Collector 串联 Trace
- quota sidecar 骨架：复用既有项目的 `reserve/settle/release/reclaim.lua` + `pkg/redisx`
- 熔断器替换：既有项目的真三态实现（含半开态、429 不计入熔断）强于当前的 bool 版
- 指标补齐：quota used/limit/utilization 三 Gauge、reserved/settled/refunded 三 Counter 分离、in_flight Gauge
- 多租户与配额维度设计
- 切回 Higress 的能力映射表（自研代理已实现的能力在 Higress 侧的对应配置）
