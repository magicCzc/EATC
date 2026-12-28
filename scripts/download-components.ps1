# 下载 EATC 运行所需的外部组件二进制
#
# 用途：把体积巨大的第三方二进制从版本库里剔除，改为按需下载。
#       版本库只保留脚本与配置，clone 后执行本脚本即可拉齐运行环境。
#
# 覆盖组件：
#   1. New API    渠道凭证层（官方 Release，约 140MB）
#   2. Redis      额度层存储（微软归档的 msys2 构建，约 38MB）
#   3. PostgreSQL 控制面主数据库（EDB 官方二进制包，约 300MB）
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File scripts/download-components.ps1
#   powershell -ExecutionPolicy Bypass -File scripts/download-components.ps1 -Component newapi
#   powershell -ExecutionPolicy Bypass -File scripts/download-components.ps1 -Component redis
#   powershell -ExecutionPolicy Bypass -File scripts/download-components.ps1 -Component postgres
#
# 参数：
#   -Component [string] 只下载指定组件。可选值：newapi / redis / postgres / all（默认 all）
#   -Force     已存在时强制重新下载

param(
    # Component 指定要下载的组件名，默认全部下载。
    [ValidateSet('newapi', 'redis', 'postgres', 'all')]
    [string]$Component = 'all',
    # Force 为 true 时，即使本地已存在也重新下载。
    [switch]$Force
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot

# 组件版本与下载地址集中在此，便于统一升级。
# IMPORTANT: 版本号必须与 README、docs 中的描述保持一致。
$components = @{
    newapi = @{
        version   = 'v1.0.0-rc.53'
        fileName  = 'new-api-v1.0.0-rc.53.exe'
        targetDir = Join-Path $root 'deploy\newapi'
        url       = 'https://github.com/QuantumNous/new-api/releases/download/v1.0.0-rc.53/new-api-v1.0.0-rc.53.exe'
    }
    redis = @{
        version   = '7.4.0'
        fileName  = 'Redis-7.4.0-Windows-x64-msys2.zip'
        targetDir = Join-Path $root 'runtime\redis\downloads'
        url       = 'https://github.com/redis-windows/redis-windows/releases/download/7.4.0/Redis-7.4.0-Windows-x64-msys2.zip'
    }
    postgres = @{
        version   = '16.4'
        fileName  = 'postgresql-16.4-win-x64.zip'
        targetDir = Join-Path $root 'runtime\downloads'
        url       = 'https://get.enterprisedb.com/postgresql/postgresql-16.4-1-windows-x64-binaries.zip'
    }
}

# 目标清单：Component 为 all 时下载全部。
$targets = if ($Component -eq 'all') { @('newapi', 'redis', 'postgres') } else { @($Component) }

foreach ($name in $targets) {
    $spec = $components[$name]
    $targetPath = Join-Path $spec.targetDir $spec.fileName

    Write-Host ''
    Write-Host "=== 下载 $name ($($spec.version)) ===" -ForegroundColor Cyan

    if ((Test-Path $targetPath) -and (-not $Force)) {
        Write-Host "已存在，跳过: $targetPath" -ForegroundColor DarkGray
        Write-Host "如需强制重新下载，加 -Force 参数。" -ForegroundColor DarkGray
        continue
    }

    New-Item -ItemType Directory -Force -Path $spec.targetDir | Out-Null

    # NOTE: GitHub Release 资产在部分网络环境下需要跟随重定向，
    # Invoke-WebRequest 默认会跟随，这里用 -OutFile 直接落盘。
    try {
        Invoke-WebRequest -Uri $spec.url -OutFile $targetPath -UseBasicParsing -TimeoutSec 1800
    } catch {
        Write-Error "下载失败: $($_.Exception.Message)"
        Write-Host "请手动下载并放到: $targetPath"
        Write-Host "下载地址: $($spec.url)"
        exit 1
    }

    $size = (Get-Item $targetPath).Length
    Write-Host "已下载: $targetPath（$([math]::Round($size / 1MB, 1)) MB）" -ForegroundColor Green
}

# Redis 是 zip 包，需要解压成目录结构。
if ($targets -contains 'redis') {
    $redisDir = Join-Path $root 'runtime\redis'
    $redisExe = Join-Path $redisDir 'Redis-7.4.0-Windows-x64-msys2\redis-server.exe'
    if (-not (Test-Path $redisExe)) {
        Write-Host ''
        Write-Host '=== 解压 Redis ===' -ForegroundColor Cyan
        $zip = Join-Path $root 'runtime\redis\downloads\' + $components.redis.fileName
        Expand-Archive -Path $zip -DestinationPath $redisDir -Force
        Write-Host "已解压到: $redisDir" -ForegroundColor Green
    }
}

Write-Host ''
Write-Host '=== 组件准备完成 ===' -ForegroundColor Cyan
Write-Host '下一步：'
Write-Host '  1. LiteLLM 依赖 Python 环境，按 README「安装 LiteLLM」一节创建虚拟环境'
Write-Host '  2. 执行 scripts/start-all.ps1 启动全栈'
