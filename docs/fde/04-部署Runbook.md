# 04 - 部署 Runbook

> 文档定位：**照着做就能装起来**的逐步操作手册，同时是日后重装/迁移的唯一权威依据。
> 前提：02 已判可上线、03 已评审通过。每步都有「完成判据」，判据不过不进下一步。
> 执行过程中新增的坑，当场记入第 5 节，不许只在口头传。

---

## 0. 执行前检查（Checklist）

- [ ] 02 红灯项全部消除，成功标准已签认
- [ ] 03 风险登记表已评审，预防措施逐条落实
- [ ] 端口 18080/3000/4000/8081/6379/5432 占用已确认空闲（01 §2.2）
- [ ] PG 拟用目录纯 ASCII（`%USERPROFILE%\.cache\EATC\postgres`）
- [ ] 出网连通：服务器 → 模型供应商 endpoint 可达（01 §2.2）
- [ ] PowerShell 执行策略：`powershell -ExecutionPolicy Bypass -File ...` 可用
- [ ] 交付包物料核对完成（03 第二节清单）
- [ ] 生产密钥已生成：LiteLLM master key（强随机）、`telemetry.service_token`、bootstrap 管理员密码

---

## 1. 构建阶段

### 1.1 构建 Go 二进制

```powershell
powershell -ExecutionPolicy Bypass -File scripts\build.ps1
```

**完成判据**：产出 `runtime\gateway.exe` 与 `runtime\mockupstream.exe` 无报错。
mockupstream 仅测试用，生产环境不部署、不开端口。

### 1.2 准备 LiteLLM 虚拟环境（首次）

```powershell
uv venv --python 3.12 runtime\litellm-venv
& runtime\litellm-venv\Scripts\pip.exe install "litellm[proxy]==1.113.1"
```

**完成判据**：`& runtime\litellm-venv\Scripts\python.exe -m pip show litellm` 显示 1.113.1。
离线环境：提前在可上网机器 `pip download` 后本地安装。

### 1.3 构建前端 + 控制面二进制

```powershell
cd controlplane\web
npm install
npm run build
cd ..\..
cd controlplane
go build -o ..\runtime\bin\controlplane.exe ./cmd/controlplane
cd ..
```

**完成判据**：`web\dist\` 产物存在；`runtime\bin\controlplane.exe` 生成。
> 坑：`go:embed` 编译期固化前端产物。改了前端必须先 `npm run build` 再 `go build`，
> 否则二进制里还是旧 bundle。二进制分发模式下交付已内嵌，跳过本步。

---

## 2. 依赖组件启动（按依赖顺序）

### 2.1 PostgreSQL

```powershell
powershell -ExecutionPolicy Bypass -File scripts\start-postgres.ps1
```

**完成判据**：端口 5432 监听；`pg_isready` 通过。
> 首次会解压二进制（约 5-10 分钟，属正常）。
> 路径预检已在第 0 步完成：**含中文路径必失败**（`invalid byte sequence for encoding "UTF8"`），subst 映射盘也无效。

### 2.2 Redis

```powershell
powershell -ExecutionPolicy Bypass -File scripts\start-redis.ps1
```

**完成判据**：端口 6379 监听；`redis-cli ping` 返回 PONG。

启动后**立即核验两个致命配置**（红灯项 R1）：

```
redis-cli config get maxmemory-policy   # 必须 noeviction
redis-cli config get appendonly          # 必须 yes
```

> 坑：msys2 版 redis-server 对含中文绝对路径做 POSIX 转换，报 `can't open config file`。
> 脚本已用 `Push-Location` 到配置目录 + 相对文件名规避。手工启动也遵守此法。

### 2.3 一键启动其余组件（推荐）

```powershell
powershell -ExecutionPolicy Bypass -File scripts\start-all.ps1
```

脚本按依赖顺序启动并等待就绪：PostgreSQL → Redis → 测试桩 → New API → LiteLLM →
控制面 → 网关。已运行组件自动跳过（幂等）；加 `-SkipBuild` 跳过构建。

**完成判据**：脚本输出全部组件就绪。逐项探活：

| 组件 | 探活方式 | 期望 |
|---|---|---|
| 网关 | `Invoke-WebRequest http://127.0.0.1:18080/healthz` | 200 |
| 网关就绪 | `.../readyz` | 200（Redis 可用才 200） |
| New API | 端口 3000 监听 | — |
| LiteLLM | 端口 4000 监听 | — |
| 控制面 | `http://127.0.0.1:8081/healthz` | 200 |

### 2.4 手动分步启动（排障时用）

各自独立终端，顺序与判据同上：

```powershell
# New API（IMPORTANT：必须在 runtime\newapi 目录下启动，SQLite 跟工作目录走）
powershell -ExecutionPolicy Bypass -File scripts\start-newapi.ps1

# LiteLLM（脚本已内置必需环境变量：弱 key 放行 + MOCK_UPSTREAM_KEY + 事件落盘路径）
powershell -ExecutionPolicy Bypass -File scripts\start-litellm.ps1

# 网关（quota.enabled=true 时启动即连 Redis，连不上拒绝启动）
runtime\gateway.exe -config gateway\configs\gateway.yaml
```

> 坑 1：新版 LiteLLM 拒绝弱 master key——**启动期直接退出且只有一行提示**，
> 表象却是「上游 500 / do request failed」。生产用强 key；
> 手工启动必须带 `LITELLM_DANGEROUSLY_PERMIT_WEAK_OR_UNSET_MASTER_KEY=true`（仅本地开发）。
> 坑 2：LiteLLM 首启拉远程价格表，网络不通会重试 3 次（约 20 秒）后回退本地表。
> **必须等就绪再验证**，否则得到 500（这不是故障）。
> 坑 3：原生进程参数一律 `--flag=value`，PS 5 会把 `-config.file` 截断成 `-config`。

---

## 3. 初始化阶段

### 3.1 控制面数据库

```powershell
# 只执行迁移
runtime\bin\controlplane.exe -config controlplane\configs\controlplane.yaml migrate
# 核对迁移状态
runtime\bin\controlplane.exe -config controlplane\configs\controlplane.yaml migrate-status
```

**完成判据**：迁移全部 applied（28 表 / 8 迁移）。

### 3.2 创建平台管理员（全新库必经步骤）

```powershell
# 密码走环境变量，不进 shell 历史
$env:EATC_BOOTSTRAP_PASSWORD = '<强密码>'
runtime\bin\controlplane.exe -config controlplane\configs\controlplane.yaml `
    bootstrap-admin -username admin
```

**完成判据**：用 admin 登录 `http://127.0.0.1:8081/` 成功，能看到完整管理菜单。
完成后立即改强密码。

### 3.3 渠道与令牌初始化（New API 侧）

```powershell
powershell -ExecutionPolicy Bypass -File scripts\setup-newapi-channel.ps1
```

脚本动作：登录 New API → 配置 ModelRatio 定价 → 创建 LiteLLM 渠道 → 测试连通性 →
清理同名旧令牌 → 创建业务令牌 → 落盘 `runtime\newapi-channel.json`。

**完成判据**：脚本输出渠道测试通过；`runtime\newapi-channel.json` 生成。
> 注意：ModelRatio 必须配置（不要绕过计费），否则与预算硬约束冲突。

### 3.4 业务配置初始化（控制台操作，按客户实际）

按 03 §3.2 基线，在控制台完成：

1. 建企业（租户）→ 部门 → 项目 → 应用（组织链，预算聚合的载体）
2. 签发业务凭证（`sk-eatc-`，明文只出现一次，当场交业务方并登记）
3. 设预算（企业/部门/项目/应用四级，`min(parent, child)` 继承）
4. 建策略（RPM/TPM/白名单）→ **发布**（draft 不下发，发布才生效）
5. 配 SSO（如启用：controlplane.yaml `sso` 段 + 重启控制面）

**完成判据**：`GET /api/v1/dataplane/quota-rules`（带服务令牌）返回新租户规则；
网关日志显示快照更新（≤5 秒轮询周期）。

### 3.5 监控接入

按 [deploy/obsv-integration/README.md](../../deploy/obsv-integration/README.md)：
Prometheus 加抓取任务（`/metrics`，15s）→ 加载记录规则 → Grafana 导入看板。

**完成判据**：Grafana 总览看板出现真实数据；六维度记录规则有值。

---

## 4. 部署验证（对照 06 验收方案的首轮执行）

按顺序执行（每步过了再下一步；全栈场景 3.4/3.5 依赖控制面）：

```powershell
powershell -ExecutionPolicy Bypass -File tests\verify-chain.ps1            # 17 项
powershell -ExecutionPolicy Bypass -File tests\verify-compat.ps1           # 26 项
powershell -ExecutionPolicy Bypass -File tests\verify-guard.ps1            # 8 项
powershell -ExecutionPolicy Bypass -File tests\verify-quota.ps1            # 23 项（需 Redis）
powershell -ExecutionPolicy Bypass -File tests\verify-tenants.ps1          # 10 项（需 Redis）
powershell -ExecutionPolicy Bypass -File tests\verify-controlplane.ps1     # 159 项（需 PG）
powershell -ExecutionPolicy Bypass -File tests\e2e-ingest.ps1            # 17 项
powershell -ExecutionPolicy Bypass -File runtime\verify-dataplane-rules.ps1 # 25 项（需控制面+服务令牌）
powershell -ExecutionPolicy Bypass -File runtime\verify-policy-rules.ps1   # 17 项（需全栈）
```

**完成判据**：全部脚本 0 fail。任何 fail 先查第 5 节对照表，再查组件日志。

---

## 5. 故障速查表（部署期高频坑，按表象索引）

### 5.1 表象：额度凭空「重置」/ 出现超卖
- 查：`redis-cli config get maxmemory-policy`。
- 根因：配额计数器被 LRU 驱逐。
- 处置：改 noeviction + AOF，重启 Redis；评估驱逐期间的差额（诚实计费靠补账）。

### 5.2 表象：PG 启动报 `invalid byte sequence for encoding "UTF8"`
- 根因：路径含中文（ANSI/UTF-8 字节错位）；subst 映射盘同样无效。
- 处置：PG 二进制与数据目录全部移到纯 ASCII 路径。

### 5.3 表象：上游 500「do request failed」，LiteLLM 端口没起来
- 根因：新版 LiteLLM 拒绝弱 master key，启动期静默退出。
- 处置：`netstat` 确认 4000 未监听 → 换强 key（或本地开发加弱 key 放行环境变量）。

### 5.4 表象：验证请求得到 500，但 LiteLLM 日志无错
- 根因：首启拉价格表重试中（约 20 秒），未就绪。
- 处置：等就绪后重试；长期离线环境预置价格表。

### 5.5 表象：所有请求鉴权失败（401/渠道不存在）
- 根因：New API 在错误工作目录启动，新建了空 SQLite。
- 处置：停进程，删错库（或留着无害），固定 cwd 到 `runtime\newapi` 重启。

### 5.6 表象：控制台改了预算，网关限额没变
- 顺序排查：① 改的是 **draft 还是已发布**（预算 upsert 即生效，策略必须发布）；
  ② `GET /api/v1/dataplane/quota-rules` 带服务令牌能否看到新规则；
  ③ 网关 `rules_poll_interval`（5 秒）内未轮询到 → 看网关日志快照更新；
  ④ 控制面停机时网关沿用旧快照属**预期降级**，恢复后自动追上。

### 5.7 表象：某模型持续 429/5xx
- 处置：确认熔断已隔离（`eatc_gateway_request_total` 按模型查）；
  检查 LiteLLM model_list 与 Fallback 优先级；必要时在控制台调 Fallback 排序。

### 5.8 表象：业务方新签凭证调用 403/429 但控制台看着正常
- 顺序排查：① 凭证是否吊销/过期；② 该凭证对应租户预算桶是否耗尽（四级链任一桶耗尽即拒）；
  ③ TPM/RPM 策略 deny 规则（终态 403，优先于窗口检查）；
  ④ 用 `redis-cli --scan --pattern 'eatc:q:*'` 看桶余量
  （**坑：msys2 redis-cli 必须转义花括号 `\{tenant\}`**）。

### 5.9 表象：建租户/策略后界面字段乱码（????）
- 根因：PS 5 `-Body` 按 ANSI 发送中文。
- 处置：用浏览器控制台操作或 .NET HttpWebRequest；已落库的乱码数据删除重建。

### 5.10 表象：控制台新页面 404
- 根因：改了前端没重新构建内嵌。
- 处置：`npm run build` → 重新 `go build` → 重启控制面。

---

## 6. 回滚预案

| 变更类型 | 回滚方式 | 数据影响 |
|---|---|---|
| 网关配置改坏 | 还原 gateway.yaml 上一版本 + 重启网关 | 无（额度桶在 Redis 不动） |
| 控制面升级失败 | 还原 controlplane.exe 上一版本 | 迁移幂等，旧版本可读新表（向前兼容以实际迁移为准） |
| 前端发版异常 | 还原内嵌产物重编 / 用上一版 controlplane.exe | 无 |
| Redis 数据损坏 | 停网关（停止新请求）→ 恢复 AOF → 核对预算桶余额 → 起网关 | 预占中的请求按悬挂回收（deadline 归还） |
| PG 数据异常 | 按客户 DBA 备份策略 PITR；迁移只增不破坏（幂等） | 按 RPO 定 |
| New API 空库/坏库 | 停进程 → 换回正确 cwd → 用备份的 one-api.db | 渠道配置重建成本 |
| 整体回退 | 停全栈 → 恢复交付包初始快照 → 按 §2-§4 重走 | 业务方凭证需重发（提前告知） |

**回滚纪律**：任何回滚先在群里声明（避免双头操作），回滚后跑 `verify-chain.ps1`
确认链路恢复，再放流量。
