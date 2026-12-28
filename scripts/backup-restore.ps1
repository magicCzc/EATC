# EATC 控制面数据库备份与恢复脚本
#
# 用途：
#   对控制面主数据库（PostgreSQL）做逻辑备份、校验、恢复与保留期清理。
#   覆盖 PRD 第 12 节最终验收中「数据可恢复」这一条。
#
# 【路径约束】
#   本机 PostgreSQL 二进制位于 %USERPROFILE%\.cache\EATC\postgres\pgsql（纯 ASCII），
#   原因见 scripts/start-postgres.ps1 的注释（Windows 版 PG 处理路径时用系统 ANSI 代码页，
#   含中文的路径会导致 FATAL: invalid byte sequence for encoding "UTF8"）。
#   因此**备份文件也落在纯 ASCII 路径**下：
#       %USERPROFILE%\.cache\EATC\backups
#   备份完成后会再拷一份到项目 runtime\backups 便于查看（普通文件拷贝，不受该约束影响）。
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File scripts/backup-restore.ps1 -Action Backup
#   powershell -ExecutionPolicy Bypass -File scripts/backup-restore.ps1 -Action List
#   powershell -ExecutionPolicy Bypass -File scripts/backup-restore.ps1 -Action Verify -BackupId eatc_20261223_120000
#   powershell -ExecutionPolicy Bypass -File scripts/backup-restore.ps1 -Action Restore -BackupId eatc_20261223_120000
#   powershell -ExecutionPolicy Bypass -File scripts/backup-restore.ps1 -Action Restore -BackupId eatc_... -TargetDb eatc_restore_test
#   powershell -ExecutionPolicy Bypass -File scripts/backup-restore.ps1 -Action Prune -Keep 7

param(
    # 要执行的动作。
    [ValidateSet('Backup', 'Restore', 'Verify', 'List', 'Prune')]
    [string]$Action = 'Backup',

    # 备份 ID（Restore / Verify 必填），形如 eatc_20261223_120000。
    [string]$BackupId = '',

    # 恢复目标库名（默认恢复到生产库 eatc）。
    [string]$TargetDb = 'eatc',

    # 保留份数（Prune 用），超出的旧备份按时间从早到晚删除。
    [int]$Keep = 7,

    # 自定义备份输出目录（默认 %USERPROFILE%\.cache\EATC\backups）。
    [string]$OutputDir = '',

    # 恢复时是否先删表（默认删，保证恢复是幂等的干净状态）。
    [switch]$SkipClean
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot

# ---------------------------------------------------------------------------
# 常量
# ---------------------------------------------------------------------------

# PostgreSQL 运行时根目录（纯 ASCII）。
$pgBase = Join-Path $env:USERPROFILE '.cache\EATC\postgres'
$pgRoot = Join-Path $pgBase 'pgsql'
$pgBin = Join-Path $pgRoot 'bin'

# 实例连接参数，与 controlplane/configs/controlplane.yaml 的 database.dsn 对应。
$pgHost = '127.0.0.1'
$pgPort = 5432
$pgUser = 'eatc'
$pgPassword = 'eatc'
$pgDb = 'eatc'

# 备份存放目录（纯 ASCII）。
if ([string]::IsNullOrWhiteSpace($OutputDir)) {
    $OutputDir = Join-Path $env:USERPROFILE '.cache\EATC\backups'
}

# 项目内镜像目录（仅用于人工查看）。
$mirrorDir = Join-Path $root 'runtime\backups'

# ---------------------------------------------------------------------------
# 工具函数
# ---------------------------------------------------------------------------

function Write-Step {
    param([string]$Message)
    Write-Host "[backup] $Message"
}

function Write-Err {
    param([string]$Message)
    Write-Host "[backup][ERROR] $Message" -ForegroundColor Red
}

function Get-PgTool {
    <#
    .SYNOPSIS
        定位 PostgreSQL 客户端可执行文件。
    .DESCRIPTION
        优先用本地运行时目录下的工具；找不到时回退到 PATH。
    .OUTPUTS
        [string] 可执行文件完整路径；若不存在则返回 $null。
    #>
    param(
        # 工具名，如 pg_dump。
        [Parameter(Mandatory = $true)][string]$Name
    )

    $local = Join-Path $pgBin "$Name.exe"
    if (Test-Path $local) {
        return $local
    }
    $onPath = Get-Command "$Name.exe" -ErrorAction SilentlyContinue
    if ($onPath) {
        return $onPath.Source
    }
    return $null
}

function Assert-PgTool {
    <#
    .SYNOPSIS
        断言指定客户端工具可用，不可用则直接终止脚本。
    .PARAMETER Name
        工具名。
    #>
    param(
        [Parameter(Mandatory = $true)][string]$Name
    )

    $tool = Get-PgTool -Name $Name
    if (-not $tool) {
        Write-Err "未找到 $Name.exe，请先运行 scripts/start-postgres.ps1 完成 PostgreSQL 初始化"
        exit 2
    }
    return $tool
}

function Invoke-Psql {
    <#
    .SYNOPSIS
        执行一条 SQL 并返回结果行（字符串数组）。
    .DESCRIPTION
        统一处理 PGPASSWORD 与连接参数，避免每次调用重复拼装。
    .PARAMETER Sql
        要执行的 SQL 文本。
    .PARAMETER Database
        目标数据库名，默认 eatc。
    .OUTPUTS
        [string[]] 去除空行后的输出行。
    #>
    param(
        [Parameter(Mandatory = $true)][string]$Sql,
        [string]$Database = $pgDb
    )

    $psql = Assert-PgTool -Name 'psql'
    $env:PGPASSWORD = $pgPassword
    $out = & $psql -h $pgHost -p $pgPort -U $pgUser -d $Database -tA -c $Sql 2>&1 | Out-String
    if ($LASTEXITCODE -ne 0) {
        throw "psql 执行失败: $Sql`n$out"
    }
    # IMPORTANT: 用逗号前缀强制返回数组——否则只有一行结果时 PowerShell 会把数组解包成
    #   单个字符串，调用方 $rows[0] 拿到的是字符（Char）而不是行。
    return , @($out -split "`r?`n" | Where-Object { $_.Trim() -ne '' })
}

function Get-TableRowCounts {
    <#
    .SYNOPSIS
        统计指定数据库中所有业务表的行数。
    .DESCRIPTION
        用于备份时记录基线、恢复后做差异比对（恢复是否真的把数据搬回去了）。
    .PARAMETER Database
        目标数据库名。
    .OUTPUTS
        [hashtable] 表名 -> 行数。
    #>
    param(
        [string]$Database = $pgDb
    )

    $result = @{}
    $tables = Invoke-Psql -Sql @"
SELECT table_name FROM information_schema.tables
WHERE table_schema = 'public' AND table_type = 'BASE TABLE'
ORDER BY table_name;
"@ -Database $Database

    foreach ($t in $tables) {
        $name = $t.Trim()
        if ($name -eq '') { continue }
        $rows = Invoke-Psql -Sql "SELECT count(*) FROM ""$name"";" -Database $Database
        $cnt = 0
        if ($rows.Count -gt 0 -and $rows[0] -match '^\d+$') {
            $cnt = [int]$rows[0]
        }
        $result[$name] = $cnt
    }
    return $result
}

function Get-BackupMetaPath {
    <#
    .SYNOPSIS
        计算某个备份 ID 的元数据文件路径。
    #>
    param(
        [Parameter(Mandatory = $true)][string]$Id
    )
    return (Join-Path $OutputDir "$Id.json")
}

function Get-BackupDumpPath {
    <#
    .SYNOPSIS
        计算某个备份 ID 的转储文件路径。
    #>
    param(
        [Parameter(Mandatory = $true)][string]$Id
    )
    return (Join-Path $OutputDir "$Id.dump")
}

function Get-Sha256 {
    <#
    .SYNOPSIS
        计算文件的 SHA-256 摘要。
    .PARAMETER Path
        文件路径。
    .OUTPUTS
        [string] 小写十六进制摘要。
    #>
    param(
        [Parameter(Mandatory = $true)][string]$Path
    )
    return (Get-FileHash -Path $Path -Algorithm SHA256).Hash.ToLowerInvariant()
}

# ---------------------------------------------------------------------------
# 动作实现
# ---------------------------------------------------------------------------

function Invoke-Backup {
    <#
    .SYNOPSIS
        执行一次逻辑备份。
    .DESCRIPTION
        步骤：pg_dump 自定义格式 → 记录表行数基线 → 计算 SHA-256 →
              写元数据 JSON → 拷贝一份到项目 runtime\backups。
        转储用 custom 格式（-Fc），支持 pg_restore 选择性恢复与并行恢复。
    #>
    Write-Step "开始备份数据库 $pgDb ..."

    if (-not (Test-Path $OutputDir)) {
        New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null
    }

    $stamp = Get-Date -Format 'yyyyMMdd_HHmmss'
    $id = "eatc_$stamp"
    $dumpPath = Get-BackupDumpPath -Id $id

    $pgDump = Assert-PgTool -Name 'pg_dump'
    $env:PGPASSWORD = $pgPassword

    Write-Step "转储到 $dumpPath"
    # IMPORTANT: -Fc 用自定义格式，-v 让 pg_dump 打印进度，便于排障。
    & $pgDump -h $pgHost -p $pgPort -U $pgUser -d $pgDb -Fc -f $dumpPath 2>&1 | Out-String | Write-Host
    if ($LASTEXITCODE -ne 0) {
        Write-Err "pg_dump 失败，退出码 $LASTEXITCODE"
        exit 3
    }

    if (-not (Test-Path $dumpPath)) {
        Write-Err "pg_dump 未产出文件"
        exit 3
    }

    Write-Step '统计各表行数基线...'
    $counts = Get-TableRowCounts -Database $pgDb
    $totalRows = 0
    foreach ($k in $counts.Keys) { $totalRows += $counts[$k] }

    $pgVersion = 'unknown'
    $vRows = Invoke-Psql -Sql 'SHOW server_version;' -Database $pgDb
    if ($vRows.Count -gt 0) { $pgVersion = $vRows[0].Trim() }

    $fileInfo = Get-Item $dumpPath
    $meta = [ordered]@{
        backup_id   = $id
        created_at  = (Get-Date).ToString('o')
        database    = $pgDb
        host        = $pgHost
        port        = $pgPort
        server_version = $pgVersion
        format      = 'custom'
        file        = "$id.dump"
        size_bytes  = $fileInfo.Length
        sha256      = (Get-Sha256 -Path $dumpPath)
        table_count = $counts.Count
        total_rows  = $totalRows
        table_counts = $counts
    }

    $metaPath = Get-BackupMetaPath -Id $id
    # IMPORTANT: 用 UTF8 无 BOM 写 JSON，PowerShell 5 的 ConvertTo-Json 中文会按 UTF-8 落盘。
    $json = $meta | ConvertTo-Json -Depth 5
    [System.IO.File]::WriteAllText($metaPath, $json, (New-Object System.Text.UTF8Encoding($false)))

    Write-Step "转储完成: $($fileInfo.Length) 字节，表 $((($counts.Keys)).Count) 张，总行数 $totalRows"

    # 镜像到项目目录，便于人工查看（普通文件拷贝，不受 PG 路径约束影响）。
    if (-not (Test-Path $mirrorDir)) {
        New-Item -ItemType Directory -Force -Path $mirrorDir | Out-Null
    }
    Copy-Item -Path $dumpPath -Destination (Join-Path $mirrorDir "$id.dump") -Force
    Copy-Item -Path $metaPath -Destination (Join-Path $mirrorDir "$id.json") -Force
    Write-Step "已镜像到 $mirrorDir"

    Write-Host ''
    Write-Host '备份完成。备份 ID:'
    Write-Host "  $id"
    Write-Host "校验和(SHA-256): $($meta.sha256)"
    Write-Host "转储文件: $dumpPath"
    Write-Host "元数据:   $metaPath"
}

function Invoke-Verify {
    <#
    .SYNOPSIS
        校验备份完整性（文件存在 + SHA-256 一致 + 转储目录可解析）。
    .PARAMETER Id
        备份 ID。
    #>
    param(
        [Parameter(Mandatory = $true)][string]$Id
    )

    $metaPath = Get-BackupMetaPath -Id $Id
    $dumpPath = Get-BackupDumpPath -Id $Id

    if (-not (Test-Path $metaPath)) {
        Write-Err "找不到元数据文件: $metaPath"
        exit 2
    }
    if (-not (Test-Path $dumpPath)) {
        Write-Err "找不到转储文件: $dumpPath"
        exit 2
    }

    $meta = [System.IO.File]::ReadAllText($metaPath, [System.Text.Encoding]::UTF8) | ConvertFrom-Json

    Write-Step "校验备份 $Id ..."
    $actual = Get-Sha256 -Path $dumpPath
    if ($actual -ne $meta.sha256) {
        Write-Err "SHA-256 不一致！期望 $($meta.sha256)，实际 $actual"
        exit 4
    }
    Write-Step "SHA-256 一致: $actual"

    # pg_restore --list 能解析出转储目录，说明文件没损坏（不实际执行恢复）。
    $pgRestore = Assert-PgTool -Name 'pg_restore'
    $listOut = & $pgRestore --list $dumpPath 2>&1 | Out-String
    if ($LASTEXITCODE -ne 0) {
        Write-Err "pg_restore --list 解析失败，文件可能已损坏"
        Write-Host $listOut
        exit 4
    }
    $entries = ($listOut -split "`r?`n" | Where-Object { $_.Trim() -ne '' }).Count
    Write-Step "转储目录可解析，条目数 $entries"

    $fileInfo = Get-Item $dumpPath
    Write-Host ''
    Write-Host '校验通过'
    Write-Host "  备份 ID:    $Id"
    Write-Host "  大小:       $($fileInfo.Length) 字节"
    Write-Host "  服务器版本: $($meta.server_version)"
    Write-Host "  表数/行数:  $($meta.table_count) / $($meta.total_rows)"
}

function Invoke-Restore {
    <#
    .SYNOPSIS
        把备份恢复到目标库，并做行数差异比对。
    .DESCRIPTION
        流程：校验备份 → 目标库不存在则创建 → pg_restore（可选先清表）→
              恢复后逐表比对行数，输出差异清单。
        恢复到生产库前建议先用 -TargetDb 指定一个临时库做演练。
    .PARAMETER Id
        备份 ID。
    .PARAMETER Target
        目标数据库名。
    .PARAMETER Clean
        是否先 DROP 掉目标库里的现有对象。
    #>
    param(
        [Parameter(Mandatory = $true)][string]$Id,
        [string]$Target = $pgDb,
        [bool]$Clean = $true
    )

    # 恢复前先做完整性校验，避免把损坏文件灌进库。
    Invoke-Verify -Id $Id

    $metaPath = Get-BackupMetaPath -Id $Id
    $dumpPath = Get-BackupDumpPath -Id $Id
    $meta = [System.IO.File]::ReadAllText($metaPath, [System.Text.Encoding]::UTF8) | ConvertFrom-Json

    Write-Step "准备目标库 $Target ..."

    $existRows = Invoke-Psql -Sql "SELECT 1 FROM pg_database WHERE datname='$Target';" -Database 'postgres'
    $exists = ($existRows.Count -gt 0 -and $existRows[0].Trim() -eq '1')
    if (-not $exists) {
        Write-Step "创建数据库 $Target"
        $psql = Assert-PgTool -Name 'psql'
        $env:PGPASSWORD = $pgPassword
        & $psql -h $pgHost -p $pgPort -U $pgUser -d postgres -c "CREATE DATABASE $Target" 2>&1 | Out-String | Write-Host
        if ($LASTEXITCODE -ne 0) {
            Write-Err "创建目标库失败"
            exit 5
        }
    }

    $pgRestore = Assert-PgTool -Name 'pg_restore'
    $env:PGPASSWORD = $pgPassword

    Write-Step "恢复到 $Target ..."
    # IMPORTANT: --clean --if-exists 需要能连上目标库并删掉已有对象；
    #   --no-owner 避免把对象属主设成源库角色（本机角色同名，但仍显式规避权限报错）。
    $args = @('-h', $pgHost, '-p', $pgPort, '-U', $pgUser, '-d', $Target, '--no-owner', '--no-privileges')
    if ($Clean) {
        $args += @('--clean', '--if-exists')
    }
    $args += $dumpPath

    & $pgRestore @args 2>&1 | Out-String | Write-Host
    if ($LASTEXITCODE -ne 0) {
        Write-Err "pg_restore 失败，退出码 $LASTEXITCODE"
        exit 5
    }
    Write-Step '恢复命令执行完毕'

    # 行数比对：这是「恢复是否真的有效」的关键证据。
    Write-Step '比对恢复后的行数...'
    $after = Get-TableRowCounts -Database $Target

    $diffs = @()
    foreach ($prop in $meta.table_counts.PSObject.Properties) {
        $t = $prop.Name
        $expect = [int]$prop.Value
        $got = 0
        if ($after.ContainsKey($t)) { $got = [int]$after[$t] }
        if ($got -ne $expect) {
            $diffs += [pscustomobject]@{ table = $t; expected = $expect; actual = $got }
        }
    }

    Write-Host ''
    Write-Host "恢复完成 -> 数据库 $Target"
    Write-Host "  备份来源:   $Id（创建于 $($meta.created_at)）"
    Write-Host "  表数:       $($after.Count)"
    if ($diffs.Count -eq 0) {
        Write-Host '  行数比对:   全部一致 ✅' -ForegroundColor Green
    }
    else {
        Write-Host "  行数比对:   发现 $($diffs.Count) 处差异 ⚠" -ForegroundColor Yellow
        $diffs | Format-Table -AutoSize | Out-String | Write-Host
    }

    if ($Target -ne $pgDb) {
        Write-Host ''
        Write-Host "提示: 目标库 $Target 是演练库，确认数据无误后可自行决定是否切换。"
    }
}

function Get-BackupList {
    <#
    .SYNOPSIS
        列出本地所有备份（含元数据摘要）。
    #>
    if (-not (Test-Path $OutputDir)) {
        Write-Step '暂无任何备份'
        return
    }
    $metas = Get-ChildItem -Path $OutputDir -Filter '*.json' -ErrorAction SilentlyContinue | Sort-Object Name -Descending
    if (-not $metas -or $metas.Count -eq 0) {
        Write-Step '暂无任何备份'
        return
    }

    $rows = @()
    foreach ($m in $metas) {
        $meta = [System.IO.File]::ReadAllText($m.FullName, [System.Text.Encoding]::UTF8) | ConvertFrom-Json
        $rows += [pscustomobject]@{
            backup_id = $meta.backup_id
            created_at = $meta.created_at
            size_kb = [math]::Round($meta.size_bytes / 1KB, 1)
            tables = $meta.table_count
            rows = $meta.total_rows
        }
    }
    $rows | Format-Table -AutoSize | Out-String | Write-Host
    Write-Host "备份目录: $OutputDir（共 $($rows.Count) 份）"
}

function Invoke-Prune {
    <#
    .SYNOPSIS
        按保留份数清理旧备份（超出的按时间从早到晚删除）。
    .PARAMETER KeepCount
        保留份数，最新 KeepCount 份不动。
    #>
    param(
        [int]$KeepCount = 7
    )

    if ($KeepCount -lt 1) {
        Write-Err '保留份数必须 >= 1'
        exit 2
    }
    if (-not (Test-Path $OutputDir)) {
        Write-Step '备份目录不存在，无需清理'
        return
    }

    $metas = Get-ChildItem -Path $OutputDir -Filter '*.json' | Sort-Object Name -Descending
    if ($metas.Count -le $KeepCount) {
        Write-Step "当前 $($metas.Count) 份备份，不超过保留份数 $KeepCount，无需清理"
        return
    }

    $stale = $metas | Select-Object -Skip $KeepCount
    foreach ($m in $stale) {
        $id = [System.IO.Path]::GetFileNameWithoutExtension($m.Name)
        $dump = Get-BackupDumpPath -Id $id
        if (Test-Path $dump) { Remove-Item $dump -Force }
        Remove-Item $m.FullName -Force
        Write-Step "已删除旧备份 $id"
    }
    Write-Step "清理完成，保留最新 $KeepCount 份"
}

# ---------------------------------------------------------------------------
# 入口分发
# ---------------------------------------------------------------------------

switch ($Action) {
    'Backup' { Invoke-Backup }
    'Verify' {
        if ([string]::IsNullOrWhiteSpace($BackupId)) {
            Write-Err 'Verify 需要 -BackupId'
            exit 2
        }
        Invoke-Verify -Id $BackupId
    }
    'Restore' {
        if ([string]::IsNullOrWhiteSpace($BackupId)) {
            Write-Err 'Restore 需要 -BackupId'
            exit 2
        }
        Invoke-Restore -Id $BackupId -Target $TargetDb -Clean (-not $SkipClean)
    }
    'List' { Get-BackupList }
    'Prune' { Invoke-Prune -KeepCount $Keep }
}
