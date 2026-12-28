# 启动 LiteLLM Proxy（本机源码形态）
#
# 用途：Phase 0 链路验证中启动供应商适配 / 路由 / Fallback 层。
# 依赖：runtime/litellm-venv 虚拟环境（由 scripts/setup-litellm-venv.ps1 创建）。
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File scripts/start-litellm.ps1

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$deployDir = Join-Path $root 'deploy\litellm'
$venvPython = Join-Path $root 'runtime\litellm-venv\Scripts\python.exe'
$logDir = Join-Path $root 'runtime\logs'

New-Item -ItemType Directory -Force -Path $logDir | Out-Null

if (-not (Test-Path $venvPython)) {
    Write-Error "未找到 LiteLLM 虚拟环境: $venvPython"
    Write-Error "请先执行 scripts/setup-litellm-venv.ps1"
    exit 1
}

# master key 必须以 sk- 开头，缺失时给出明确提示而不是静默失败。
#
# IMPORTANT: master key 属敏感凭据，公开仓库中不保留明文。
#   生产环境：设置环境变量 LITELLM_MASTER_KEY 注入真实密钥
#   本机开发：未设置时回退到开发默认值（仅本机，生产严禁）
if (-not $env:LITELLM_MASTER_KEY) {
    $env:LITELLM_MASTER_KEY = 'sk-eatc-phase0-local-master-key'
    Write-Host "提示: 未设置 LITELLM_MASTER_KEY，使用本机默认开发密钥"
}

# NOTE: LiteLLM 新版本拒绝弱 master key（启动期直接退出）。
# 本机链路验证属受控环境，显式声明允许弱密钥，否则进程静默死亡，
# 上游 500 的表象会误导排查方向（2026-12-25 实测踩坑）。
$env:LITELLM_DANGEROUSLY_PERMIT_WEAK_OR_UNSET_MASTER_KEY = 'true'

# 测试桩上游密钥，仅为占位，不对应任何真实供应商。
if (-not $env:MOCK_UPSTREAM_KEY) {
    $env:MOCK_UPSTREAM_KEY = 'sk-mock-upstream-placeholder'
}

# 让 LiteLLM 能加载同目录下的自定义回调模块。
$env:PYTHONPATH = $deployDir
$env:LITELLM_LOG = 'INFO'

# 用量事件落盘路径。
# IMPORTANT: 缺失时回调不会报错，只是静默跳过落盘，
# 会让「用量事件包含统一请求 ID」这类断言莫名失败。必须显式设置。
if (-not $env:EATC_USAGE_EVENT_LOG) {
    $env:EATC_USAGE_EVENT_LOG = Join-Path $logDir 'usage-events.jsonl'
    Write-Host "提示: 未设置 EATC_USAGE_EVENT_LOG，使用默认路径 $env:EATC_USAGE_EVENT_LOG"
}

Write-Host "启动 LiteLLM Proxy: 127.0.0.1:4000"
$p = Start-Process -FilePath $venvPython `
    -ArgumentList @('-m', 'litellm.proxy.proxy_cli', '--config', (Join-Path $deployDir 'config.yaml'), '--port', '4000') `
    -WorkingDirectory $deployDir `
    -RedirectStandardOutput (Join-Path $logDir 'litellm.out.log') `
    -RedirectStandardError (Join-Path $logDir 'litellm.err.log') `
    -PassThru -WindowStyle Hidden

Write-Host "PID: $($p.Id)"
Write-Host "健康检查: http://127.0.0.1:4000/health/liveliness"
