# 一键启动 EATC 全栈（本机源码形态，不用 Docker）
#
# 用途：
#   把散落在五个脚本里的组件启动收敛成一条命令，
#   避免「哪个组件没起、该怎么起」反复踩坑。
#
# 启动顺序（有依赖，不能乱）：
#   1. PostgreSQL   控制面存储（网关额度层依赖 Redis，不依赖 PG）
#   2. Redis        额度层存储，fail-close 的硬依赖
#   3. 测试桩       协议层上游替身
#   4. New API      渠道凭证层
#   5. LiteLLM      供应商适配 / 路由 / Fallback
#   6. 控制面       管理端 + 前端控制台
#   7. 网关         数据面入口
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File scripts/start-all.ps1
#   powershell -ExecutionPolicy Bypass -File scripts/start-all.ps1 -SkipBuild
#
# 参数：
#   -SkipBuild  跳过构建步骤（前端与 Go 二进制已是最新的）

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$logDir = Join-Path $root 'runtime\logs'
$binDir = Join-Path $root 'runtime\bin'

$skipBuild = $args -contains '-SkipBuild'

New-Item -ItemType Directory -Force -Path $logDir, $binDir | Out-Null

# ---------------------------------------------------------------------------
# 端口占用检查
# ---------------------------------------------------------------------------

# Test-PortBusy 判断端口是否已被监听。
#
# 参数说明：
#   - Port: [int] 端口号
#
# 返回说明：
#   - [bool] 已被监听返回 true
function Test-PortBusy {
    param([int]$Port)
    return [bool](Get-NetTCPConnection -LocalPort $Port -State Listen `
            -ErrorAction SilentlyContinue)
}

# Start-Component 启动一个组件（若端口已被占用则跳过）。
#
# 参数说明：
#   - Name: [string] 组件名（仅用于日志）
#   - Port: [int] 监听端口
#   - FilePath: [string] 可执行文件路径
#   - Arguments: [string[]] 命令行参数
#   - WorkingDirectory: [string] 工作目录
#
# 返回说明：
#   - [void]
function Start-Component {
    param(
        [string]$Name,
        [int]$Port,
        [string]$FilePath,
        [string[]]$Arguments,
        [string]$WorkingDirectory
    )

    if (Test-PortBusy -Port $Port) {
        Write-Host "[跳过] $Name 已运行（端口 $Port）" -ForegroundColor DarkGray
        return
    }
    if (-not (Test-Path $FilePath)) {
        Write-Error "[失败] $Name 可执行文件不存在: $FilePath"
        exit 1
    }

    $outLog = Join-Path $logDir "$Name.out.log"
    $errLog = Join-Path $logDir "$Name.err.log"
    Start-Process -FilePath $FilePath -ArgumentList $Arguments `
        -WorkingDirectory $WorkingDirectory `
        -RedirectStandardOutput $outLog -RedirectStandardError $errLog `
        -PassThru -WindowStyle Hidden | Out-Null
    Write-Host "[启动] $Name（端口 $Port，日志 $outLog）" -ForegroundColor Green
}

# Wait-Port 等待端口就绪。
#
# 参数说明：
#   - Port: [int] 端口号
#   - TimeoutSeconds: [int] 超时秒数
#
# 返回说明：
#   - [bool] 就绪返回 true，超时返回 false
function Wait-Port {
    param([int]$Port, [int]$TimeoutSeconds = 60)
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        if (Test-PortBusy -Port $Port) {
            return $true
        }
        Start-Sleep -Seconds 2
    }
    return $false
}

# ---------------------------------------------------------------------------
# 构建
# ---------------------------------------------------------------------------

if (-not $skipBuild) {
    Write-Host "=== 构建 ===" -ForegroundColor Cyan

    # 前端产物经 go:embed 内嵌进控制面二进制，必须先构建前端。
    Push-Location (Join-Path $root 'controlplane\web')
    try {
        npm run build
        if ($LASTEXITCODE -ne 0) {
            Write-Error "前端构建失败"
            exit 1
        }
    } finally {
        Pop-Location
    }

    Push-Location (Join-Path $root 'controlplane')
    try {
        go build -o (Join-Path $binDir 'controlplane.exe') ./cmd/controlplane
        if ($LASTEXITCODE -ne 0) {
            Write-Error "控制面构建失败"
            exit 1
        }
    } finally {
        Pop-Location
    }

    Push-Location (Join-Path $root 'gateway')
    try {
        go build -o (Join-Path $root 'runtime\gateway.exe') ./cmd/gateway
        if ($LASTEXITCODE -ne 0) {
            Write-Error "网关构建失败"
            exit 1
        }
    } finally {
        Pop-Location
    }
    Write-Host "构建完成" -ForegroundColor Green
}

# ---------------------------------------------------------------------------
# 启动组件
# ---------------------------------------------------------------------------

Write-Host "=== 启动组件 ===" -ForegroundColor Cyan

# 1) PostgreSQL：控制面存储。
& powershell -ExecutionPolicy Bypass -File (Join-Path $PSScriptRoot 'start-postgres.ps1')
if (-not (Wait-Port -Port 5432 -TimeoutSeconds 60)) {
    Write-Error "PostgreSQL 未就绪（端口 5432）"
    exit 1
}

# 2) Redis：额度层存储，fail-close 的硬依赖。
#    NOTE: msys2 版 redis-server 会在自身目录内启动（脚本内已处理路径转换）。
Push-Location (Join-Path $root 'runtime\redis')
try {
    & powershell -ExecutionPolicy Bypass -File (Join-Path $PSScriptRoot 'start-redis.ps1')
} finally {
    Pop-Location
}
if (-not (Wait-Port -Port 6379 -TimeoutSeconds 30)) {
    Write-Error "Redis 未就绪（端口 6379）"
    exit 1
}

# 3) 测试桩：协议层上游替身。
Start-Component -Name 'mockupstream' -Port 4100 `
    -FilePath (Join-Path $root 'runtime\mockupstream.exe') `
    -Arguments @('-listen', '127.0.0.1:4100') `
    -WorkingDirectory $root
Wait-Port -Port 4100 -TimeoutSeconds 15 | Out-Null

# 4) New API：渠道凭证层。
#    IMPORTANT: 工作目录必须是 runtime\newapi，SQLite 跟着工作目录走。
Start-Component -Name 'newapi' -Port 3000 `
    -FilePath (Join-Path $root 'deploy\newapi\new-api-v1.0.0-rc.53.exe') `
    -Arguments @('--port', '3000', '--log-dir', $logDir) `
    -WorkingDirectory (Join-Path $root 'runtime\newapi')
Wait-Port -Port 3000 -TimeoutSeconds 30 | Out-Null

# 5) LiteLLM：供应商适配 / 路由 / Fallback。
#    IMPORTANT: MOCK_UPSTREAM_KEY 是 config.yaml 里 os.environ 的来源，
#    缺失会报 "Missing credentials"；PYTHONPATH 让回调模块可被导入。
#
#    master key 属敏感凭据：优先取环境变量，未设置则回退到本机开发默认值。
if (-not $env:LITELLM_MASTER_KEY) {
    $env:LITELLM_MASTER_KEY = 'sk-eatc-phase0-local-master-key'
    Write-Host '提示: 未设置 LITELLM_MASTER_KEY，使用本机默认开发密钥'
}
$env:MOCK_UPSTREAM_KEY = 'sk-mock-upstream-placeholder'
$env:PYTHONPATH = Join-Path $root 'deploy\litellm'
$env:LITELLM_LOG = 'INFO'
$env:EATC_USAGE_EVENT_LOG = Join-Path $logDir 'usage-events.jsonl'
Start-Component -Name 'litellm' -Port 4000 `
    -FilePath (Join-Path $root 'runtime\litellm-venv\Scripts\python.exe') `
    -Arguments @('-m', 'litellm.proxy.proxy_cli', '--config', 'config.yaml', '--port', '4000') `
    -WorkingDirectory (Join-Path $root 'deploy\litellm')
Write-Host "[等待] LiteLLM 启动（约 25-50 秒）" -ForegroundColor Yellow
if (-not (Wait-Port -Port 4000 -TimeoutSeconds 90)) {
    Write-Error "LiteLLM 未就绪（端口 4000）"
    exit 1
}

# 6) 控制面：管理端 + 前端控制台。
Start-Component -Name 'controlplane' -Port 8081 `
    -FilePath (Join-Path $binDir 'controlplane.exe') `
    -Arguments @('-config', (Join-Path $root 'controlplane\configs\controlplane.yaml'), 'serve') `
    -WorkingDirectory $root
Wait-Port -Port 8081 -TimeoutSeconds 30 | Out-Null

# 7) 网关：数据面入口。
Start-Component -Name 'gateway' -Port 18080 `
    -FilePath (Join-Path $root 'runtime\gateway.exe') `
    -Arguments @('-config', (Join-Path $root 'gateway\configs\gateway.yaml')) `
    -WorkingDirectory $root
Wait-Port -Port 18080 -TimeoutSeconds 30 | Out-Null

# ---------------------------------------------------------------------------
# 汇总
# ---------------------------------------------------------------------------

Write-Host ""
Write-Host "=== 全栈就绪 ===" -ForegroundColor Cyan
Write-Host "  控制台      http://127.0.0.1:8081/"
Write-Host "  网关入口    http://127.0.0.1:18080"
Write-Host "  New API     http://127.0.0.1:3000"
Write-Host "  LiteLLM     http://127.0.0.1:4000"
Write-Host "  测试桩      http://127.0.0.1:4100"
Write-Host "  PostgreSQL  127.0.0.1:5432"
Write-Host "  Redis       127.0.0.1:6379"
Write-Host ""
Write-Host "端到端验证：" -ForegroundColor Cyan
Write-Host "  powershell -ExecutionPolicy Bypass -File runtime\e2e-ingest.ps1"
Write-Host ""
Write-Host "渠道初始化（首次）：" -ForegroundColor Cyan
Write-Host "  powershell -ExecutionPolicy Bypass -File scripts\setup-newapi-channel.ps1"
