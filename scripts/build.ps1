# 构建 Phase 0 可执行文件
#
# 产出：
#   runtime/gateway.exe         自研入口代理
#   runtime/mockupstream.exe    协议测试桩上游
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File scripts/build.ps1

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot

# 国内网络环境下使用 goproxy.cn，避免直连 proxy.golang.org 超时。
$env:GOPROXY = 'https://goproxy.cn,direct'
$env:GOSUMDB = 'off'

Write-Host '=== 构建网关 ==='
Push-Location (Join-Path $root 'gateway')
go build -o (Join-Path $root 'runtime\gateway.exe') ./cmd/gateway
if ($LASTEXITCODE -ne 0) { Pop-Location; exit 1 }
Pop-Location

Write-Host '=== 构建协议测试桩上游 ==='
Push-Location (Join-Path $root 'tests\mockupstream')
go build -o (Join-Path $root 'runtime\mockupstream.exe') .
if ($LASTEXITCODE -ne 0) { Pop-Location; exit 1 }
Pop-Location

Write-Host '构建完成'
Get-ChildItem (Join-Path $root 'runtime') -Filter '*.exe' | Format-Table Name, Length -AutoSize
