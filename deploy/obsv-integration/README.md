# 监控栈对接说明

本目录**不包含任何监控组件本体**（Prometheus / Grafana / Loki / OTel Collector），
只提供两份可直接接入**你现有监控栈**的配置文件。

## 为什么这样

EATC 网关自身只做一件事：把 PRD 要求的监控维度，
以标准 Prometheus 格式从 `/metrics` 端点暴露出去。

指标采集在网关进程内完成，数据来自实测——
Token 数取自上游返回的真实 `usage` 字段，**没有任何估算或模拟**。
这样接入方用哪个监控栈都无所谓，Prometheus 是通用标准。

## 文件

| 文件 | 用途 | 接入位置 |
|---|---|---|
| `prometheus-rules-eatc.yml` | 记录规则，把原始指标加工成 PRD 六个维度 | Prometheus 的 `rule_files` |
| `grafana-dashboard-eatc-overview.json` | 总览看板 | Grafana 的 dashboards 目录 |

## 接入步骤

### 1. Prometheus 抓取网关

在你的 Prometheus 配置里加一个抓取任务：

```yaml
scrape_configs:
  - job_name: "eatc-gateway"
    metrics_path: "/metrics"
    scrape_interval: 15s
    static_configs:
      - targets: ["127.0.0.1:18080"]
        labels:
          component: "gateway"
```

网关默认监听 `127.0.0.1:18080`，`/metrics` 端点始终可用。

### 2. 加载记录规则

```yaml
rule_files:
  - "<规则目录>/prometheus-rules-eatc.yml"
```

### 3. Grafana 加载看板

把 JSON 放进 Grafana 的 dashboards 目录即可手动导入；
若用 provisioning，在 `dashboards.yml` 中声明目录：

```yaml
apiVersion: 1
providers:
  - name: "EATC"
    orgId: 1
    folder: "EATC"
    type: file
    disableDeletion: false
    updateIntervalSeconds: 30
    allowUiUpdates: true
    options:
      path: "<你的看板目录>"
```

看板需要名为 `Prometheus` 的数据源（类型 prometheus），
以及名为 `Loki` 的数据源（类型 loki，仅第 13 个日志面板使用）。
若不接 Loki，可单独删除该面板。

## PRD 六个维度 → 指标对照

| PRD 监控维度 | 原始指标 | 记录规则 |
|---|---|---|
| 上游可用性 | `eatc_gateway_request_total` | `eatc:upstream_availability_ratio:5m` |
| 错误率 | `eatc_gateway_request_total{status=~"5.."}` | `eatc:upstream_error_ratio:5m` |
| 延迟分位 | `eatc_gateway_request_duration_seconds_bucket` | `eatc:request_duration:p95:5m` / `p99` |
| Token 消耗速率 | `eatc_gateway_token_usage_total` | `eatc:token_input_per_second:5m` / `token_output_per_second` |
| 缓存命中率 | `eatc_gateway_token_usage_total{direction="cached"}` | `eatc:cache_hit_ratio:5m` |
| 并发连接数 | `eatc_gateway_in_flight_requests` | `eatc:in_flight_requests` |

## 全部暴露的指标

```
eatc_gateway_request_total{upstream,path,status}       请求总数（含状态码）
eatc_gateway_request_duration_seconds{upstream,path}    端到端延迟直方图
eatc_gateway_first_token_seconds{upstream,path}         流式首 token 延迟
eatc_gateway_token_usage_total{upstream,model,direction} Token 消耗（input/output/cached）
eatc_gateway_in_flight_requests{upstream}               当前在途请求数
eatc_gateway_rate_limited_total{upstream}               限流拒绝数
eatc_gateway_circuit_open_total{upstream}               熔断触发数
eatc_gateway_upstream_health{upstream}                 上游健康（1 健康 / 0 熔断中）
eatc_gateway_up                                            网关存活
```

## 口径说明

**错误率**：`status=~"5.."` 的占比。熔断期的 503 计入分母——
从调用方视角看，那确实是失败。

**首 token 延迟**：仅在真正写出过响应字节时观测，
非流式响应不计入（它的首字节即全部内容，记进去会污染分位数）。

**Token 指标**：只有上游返回了真实 `usage` 才累加。
上游未返回 usage 时该指标保持不变，而不是用估算值补齐。

**缓存命中率**：`cached / input`。上游未报告缓存命中数时，
分母有值而分子为 0，此时比率为 0（表示未命中），不是"数据缺失"。
