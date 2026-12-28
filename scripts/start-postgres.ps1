# 启动本机 PostgreSQL（控制面主数据库）
#
# 用途：把 EDB 官方 Windows 二进制包初始化成一个本机实例，
#       供控制面控制台使用。
#
# 【重要约束】PostgreSQL 必须在纯 ASCII 路径下运行
#   Windows 版 PostgreSQL 在处理命令行参数时使用系统 ANSI 代码页（本机为 GBK），
#   而项目根路径含中文（"ai网关"），其 GBK 字节 0xCD 0xF8 被当作 UTF-8 解析时
#   会报 FATAL: invalid byte sequence for encoding "UTF8"，initdb 与 postgres 均无法启动。
#   实测结论：二进制目录与数据目录都必须避开非 ASCII 字符。
#   因此本脚本把 PG 运行时放在 %USERPROFILE%\.cache\EATC\postgres 下，
#   项目目录只保留启动脚本与下载包。
#
# 前置条件：
#   - 已下载 runtime/downloads/postgresql-16.4-win-x64.zip（或已解压过）
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File scripts/start-postgres.ps1
#   powershell -ExecutionPolicy Bypass -File scripts/start-postgres.ps1 -Stop
#   powershell -ExecutionPolicy Bypass -File scripts/start-postgres.ps1 -Reset

param(
    # Stop 为 true 时停止本实例并退出。
    [switch]$Stop,
    # Reset 为 true 时删除数据目录并重新初始化（会丢数据）。
    [switch]$Reset
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot

# IMPORTANT: 全局清掉 LANG / LC_* 环境变量。
# 本机 LANG=zh_CN.UTF-8 会被 PostgreSQL 映射到 GBK 编码，
# 与 -E UTF8 冲突。清掉后 PostgreSQL 使用系统默认编码，行为可预期。
foreach ($varName in @('LANG', 'LC_ALL', 'LC_CTYPE', 'LC_COLLATE')) {
    if (Test-Path "env:$varName") {
        Remove-Item "env:$varName" -ErrorAction SilentlyContinue
    }
}

# PostgreSQL 运行时根目录：必须是纯 ASCII 路径。
# 放在 ~/.cache 下：本机 LOCALAPPDATA 目录不可写，~/.cache 是已验证可写的 ASCII 路径。
$pgBase = Join-Path $env:USERPROFILE '.cache\EATC\postgres'
$pgRoot = Join-Path $pgBase 'pgsql'
$pgData = Join-Path $pgBase 'data'
$pgLog = Join-Path $pgBase 'server.log'

# 项目内的下载包与解压暂存区。
$zipFile = Join-Path $root 'runtime\downloads\postgresql-16.4-win-x64.zip'
$stageDir = Join-Path $root 'runtime\postgresql'

# 实例端口与账号。
#
# IMPORTANT: 口令属敏感凭据，公开仓库中不保留明文。
#   生产环境：设置环境变量 EATC_PG_PASSWORD
#   本机开发：未设置时回退到开发默认值（仅本机实例，生产严禁）
#
# NOTE: 本机实例以 -A trust 方式初始化（trust 认证不校验口令），
# 口令只在连接串里做形式占位；一旦改了口令，
# 必须同步设置控制面的 EATC_DATABASE_DSN，否则控制面连不上。
$pgPort = 5432
$pgUser = 'eatc'
$pgPassword = if ($env:EATC_PG_PASSWORD) { $env:EATC_PG_PASSWORD } else { 'eatc' }
$pgDb = 'eatc'

function Write-Step {
    param([string]$Message)
    Write-Host "[postgres] $Message"
}

# 检查端口是否已被占用。
function Test-PortInUse {
    param([int]$Port)
    $conn = Get-NetTCPConnection -State Listen -LocalPort $Port -ErrorAction SilentlyContinue
    return ($null -ne $conn)
}

# 定位 pg_ctl 可执行文件。
function Get-PgCtl {
    if (Test-Path (Join-Path $pgRoot 'bin\pg_ctl.exe')) {
        return (Join-Path $pgRoot 'bin\pg_ctl.exe')
    }
    return $null
}

# 定位 psql 可执行文件。
function Get-Psql {
    if (Test-Path (Join-Path $pgRoot 'bin\psql.exe')) {
        return (Join-Path $pgRoot 'bin\psql.exe')
    }
    return $null
}

# 停止实例。
if ($Stop) {
    $pgCtl = Get-PgCtl
    if (-not $pgCtl) {
        Write-Step '未找到 pg_ctl，实例不存在，跳过停止'
        exit 0
    }
    if (-not (Test-Path $pgData)) {
        Write-Step "数据目录不存在: $pgData，跳过停止"
        exit 0
    }
    Write-Step '正在停止 PostgreSQL...'
    & $pgCtl -D $pgData -m fast stop 2>&1 | Out-String | Write-Host
    Write-Step '已停止'
    exit 0
}

# 把 EDB 压缩包解到纯 ASCII 路径。
# 只复制 PG 运行必需的 bin/lib/share 三个目录，避开 pgAdmin4 与 StackBuilder（体积大且用不到）。
if (-not (Get-PgCtl)) {
    if (-not (Test-Path $zipFile)) {
        Write-Error "未找到 PostgreSQL 二进制包: $zipFile"
        Write-Host '下载地址: https://get.enterprisedb.com/postgresql/postgresql-16.4-1-windows-x64-binaries.zip'
        exit 1
    }

    Write-Step '正在解压 PostgreSQL 二进制包（首次较慢，约 5-10 分钟）...'
    if (Test-Path $stageDir) {
        Remove-Item -Path $stageDir -Recurse -Force
    }
    Expand-Archive -Path $zipFile -DestinationPath $root -Force
    $extracted = Join-Path $root 'pgsql'
    if (Test-Path $extracted) {
        Write-Step '正在迁移到纯 ASCII 路径（PostgreSQL 无法在含中文路径下运行）...'
        New-Item -ItemType Directory -Force -Path $pgBase | Out-Null
        New-Item -ItemType Directory -Force -Path $pgRoot | Out-Null
        foreach ($d in @('bin', 'lib', 'share')) {
            Write-Step "  复制 $d ..."
            Copy-Item -Path (Join-Path $extracted $d) -Destination $pgRoot -Recurse -Force
        }
        Remove-Item -Path $extracted -Recurse -Force
    }
    Write-Step "解压完成，PG 运行时目录: $pgRoot"
}

$pgCtl = Get-PgCtl
$psql = Get-Psql
if (-not $pgCtl -or -not $psql) {
    Write-Error "PostgreSQL 可执行文件缺失, 期望路径: $pgRoot\bin"
    exit 1
}

# 端口被占用：可能是本实例已在运行，也可能是别的 PostgreSQL。
if (Test-PortInUse -Port $pgPort) {
    Write-Step "端口 $pgPort 已被占用，检查本实例状态"
    $status = & $pgCtl -D $pgData status 2>&1 | Out-String
    if ($status -match 'server is running') {
        Write-Step 'PostgreSQL 已在运行，无需重复启动'
        exit 0
    }
    Write-Error "端口 $pgPort 被其他进程占用，请先释放该端口"
    exit 1
}

# 重置数据目录。
if ($Reset) {
    Write-Step "正在删除数据目录: $pgData"
    if (Test-Path $pgData) {
        Remove-Item -Path $pgData -Recurse -Force
    }
}

# 首次初始化。
if (-not (Test-Path $pgData)) {
    Write-Step '正在初始化数据目录（initdb）...'
    $initdb = Join-Path $pgRoot 'bin\initdb.exe'
    # IMPORTANT: initdb 的 -U/-A/-E 必须用位置参数形式，
    # Windows 下用 --flag=value 会被 PG 自己的参数解析截断。
    # --no-locale 用于禁用 locale 推导，避免系统代码页与 -E UTF8 冲突。
    & $initdb -D $pgData -U $pgUser -A trust -E UTF8 --no-locale 2>&1 | Out-String | Write-Host
    if ($LASTEXITCODE -ne 0) {
        Write-Error "initdb 失败，退出码 $LASTEXITCODE"
        exit 1
    }
    Write-Step '数据目录初始化完成'
}

# 调整监听配置：只监听本机回环，不对外暴露。
$confFile = Join-Path $pgData 'postgresql.conf'
$conf = [System.IO.File]::ReadAllText($confFile, [System.Text.Encoding]::UTF8)
$conf = [regex]::Replace($conf, '(?m)^#?\s*listen_addresses\s*=.*$', "listen_addresses = '127.0.0.1'")
$conf = [regex]::Replace($conf, '(?m)^#?\s*port\s*=.*$', "port = $pgPort")
$conf = [regex]::Replace($conf, '(?m)^#?\s*max_connections\s*=.*$', 'max_connections = 100')
[System.IO.File]::WriteAllText($confFile, $conf, (New-Object System.Text.UTF8Encoding($false)))
Write-Step "配置已写入: 监听 127.0.0.1:$pgPort"

Write-Step '正在启动 PostgreSQL...'
# NOTE: pg_ctl 启动后进程会脱离当前 shell，
# 因此用 -l 指定日志文件便于排查，而不是用 -w 阻塞等待。
& $pgCtl -D $pgData -l $pgLog -o "-p $pgPort" start 2>&1 | Out-String | Write-Host
if ($LASTEXITCODE -ne 0) {
    Write-Error "启动失败，退出码 $LASTEXITCODE，日志: $pgLog"
    exit 1
}

# 等待端口就绪。
$ready = $false
for ($i = 0; $i -lt 30; $i++) {
    Start-Sleep -Milliseconds 500
    if (Test-PortInUse -Port $pgPort) {
        $ready = $true
        break
    }
}
if (-not $ready) {
    Write-Error "启动超时，端口 $pgPort 未就绪，日志: $pgLog"
    exit 1
}
Write-Step "PostgreSQL 已就绪 127.0.0.1:$pgPort"

# 创建业务库（已存在则跳过）。
$env:PGPASSWORD = $pgPassword
$existDb = & $psql -h 127.0.0.1 -p $pgPort -U $pgUser -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname='$pgDb'" 2>&1 | Out-String
if ($existDb.Trim() -eq '1') {
    Write-Step "数据库 $pgDb 已存在，跳过创建"
}
else {
    Write-Step "正在创建数据库 $pgDb"
    & $psql -h 127.0.0.1 -p $pgPort -U $pgUser -d postgres -c "CREATE DATABASE $pgDb" 2>&1 | Out-String | Write-Host
    if ($LASTEXITCODE -ne 0) {
        Write-Error "创建数据库失败"
        exit 1
    }
    Write-Step "数据库 $pgDb 创建完成"
}

Write-Host ''
Write-Host 'PostgreSQL 就绪。连接串:'
Write-Host "  postgres://${pgUser}:${pgPassword}@127.0.0.1:${pgPort}/${pgDb}?sslmode=disable"
Write-Host "运行时目录: $pgBase"
Write-Host "日志: $pgLog"
