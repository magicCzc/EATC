# EATC Redis 启动脚本
#
# 用途：启动本机 Redis（额度层的存储依赖）。
#       额度层是 PRD 硬约束「预算硬上限必须在请求路径做原子预占」的存储基础，
#       Redis 未启动时网关会拒绝启动（fail-close，不静默降级为不限额）。
#
# 关键配置见 deploy\redis\redis.conf：
#   - maxmemory-policy noeviction（配额计数器被 LRU 驱逐 = 配额凭空重置 = 超卖）
#   - appendonly yes（预占状态持久化，重启不丢已冻结额度）
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File scripts/start-redis.ps1
#   # 前台运行，Ctrl+C 停止；或用 Stop-Process 停止 redis-server 进程
#
# 验证：
#   runtime\redis\Redis-7.4.0-Windows-x64-msys2\redis-cli.exe ping

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot

$redisDir = Join-Path $root 'runtime\redis'
$serverExe = Join-Path $redisDir 'Redis-7.4.0-Windows-x64-msys2\redis-server.exe'
$confFile = Join-Path $root 'deploy\redis\redis.conf'

if (-not (Test-Path $serverExe)) {
    Write-Error "未找到 redis-server.exe: $serverExe`n请先执行 scripts/download-components.ps1 下载 Redis。"
    exit 1
}

if (-not (Test-Path $confFile)) {
    Write-Error "未找到 Redis 配置文件: $confFile"
    exit 1
}

# 把配置复制到运行目录。
#
# IMPORTANT: msys2 版 redis-server 会做 POSIX 路径转换，
# 绝对路径（含中文）会被拼成 `/cygdrive/e/xxx/E:\xxx\...` 这种废串，
# 直接报 "can't open config file"。解决办法是切到配置所在目录，
# 再用纯相对文件名启动，避开转换。
New-Item -ItemType Directory -Force -Path $redisDir | Out-Null
$localConf = Join-Path $redisDir 'redis.conf'
Copy-Item -Path $confFile -Destination $localConf -Force

# 端口已被占用时视为已在运行，直接退出（幂等）。
$existing = Get-NetTCPConnection -LocalPort 6379 -State Listen -ErrorAction SilentlyContinue
if ($existing) {
    Write-Host "Redis 已在运行（PID $($existing[0].OwningProcess)），跳过启动。" -ForegroundColor Yellow
    exit 0
}

Write-Host "启动 Redis: $serverExe（配置 $confFile）" -ForegroundColor Cyan
# NOTE: redis-server 以位置参数接收配置文件路径（非 --flag 形式）。
#
# IMPORTANT: msys2 版 redis-server 会做 POSIX 路径转换，
# 绝对路径（含中文）会被拼成 `/cygdrive/e/xxx/E:\xxx\...` 这种废串，
# 直接报 "can't open config file"。解决办法是切到配置所在目录，
# 再用纯相对文件名启动，避开转换。
Push-Location $redisDir
try {
    & $serverExe 'redis.conf'
} finally {
    Pop-Location
}
