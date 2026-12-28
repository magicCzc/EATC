# 启动协议测试桩上游（本机形态）
#
# 用途：为 Phase 0 链路验证提供 OpenAI 兼容的模型端点。
# 边界：仅供集成测试使用，严禁在生产链路启用。
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File scripts/start-mockupstream.ps1

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$exe = Join-Path $root 'runtime\mockupstream.exe'
$logDir = Join-Path $root 'runtime\logs'

New-Item -ItemType Directory -Force -Path $logDir | Out-Null

if (-not (Test-Path $exe)) {
    Write-Error "未找到测试桩可执行文件: $exe`n请先执行 scripts/build.ps1"
    exit 1
}

Write-Host "启动协议测试桩上游: 127.0.0.1:4100"
$p = Start-Process -FilePath $exe -ArgumentList @('-listen', '127.0.0.1:4100') `
    -WorkingDirectory $root `
    -RedirectStandardOutput (Join-Path $logDir 'mockupstream.out.log') `
    -RedirectStandardError (Join-Path $logDir 'mockupstream.err.log') `
    -PassThru -WindowStyle Hidden

Write-Host "PID: $($p.Id)"
Write-Host "健康检查: http://127.0.0.1:4100/health"
