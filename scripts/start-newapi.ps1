# 启动 New API（本机源码形态）
#
# 用途：Phase 0 链路验证中启动应用凭证 / 渠道层。
# 数据库：SQLite（零外部依赖），数据落在 runtime/newapi/one-api.db。
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File scripts/start-newapi.ps1

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$workDir = Join-Path $root 'runtime\newapi'
$logDir = Join-Path $root 'runtime\logs'

New-Item -ItemType Directory -Force -Path $workDir, $logDir | Out-Null

$exe = Join-Path $root 'deploy\newapi\new-api-v1.0.0-rc.53.exe'
if (-not (Test-Path $exe)) {
    Write-Error "未找到 New API 可执行文件: $exe"
    exit 1
}

# 监听 3000 端口，日志写入 runtime/logs/newapi.log
$args = @('--port', '3000', '--log-dir', $logDir)
Write-Host "启动 New API: $exe $($args -join ' ')"
Write-Host "工作目录: $workDir"

$p = Start-Process -FilePath $exe -ArgumentList $args -WorkingDirectory $workDir `
    -RedirectStandardOutput (Join-Path $logDir 'newapi.out.log') `
    -RedirectStandardError (Join-Path $logDir 'newapi.err.log') `
    -PassThru -WindowStyle Hidden

Write-Host "PID: $($p.Id)"
Write-Host "健康检查: http://127.0.0.1:3000/api/setup"
