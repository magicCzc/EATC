# EATC 多租户动态配额验证脚本
#
# 用途：验证租户注册表的多租户语义：
#   1. 已注册租户的请求落到租户独立命名空间（独立桶，独立限额）
#   2. 未注册消费方落到 default 兜底命名空间
#   3. 限额热更新：改规则文件后约 2 秒生效，无需重启网关
#   4. 热更新安全底线：规则文件写坏时沿用旧规则，不清空线上规则
#
# 前置条件：
#   1. Redis / 测试桩 / New API / LiteLLM / 入口代理（多租户版）已启动
#   2. deploy/quota/tenants.yaml 已注册业务令牌（setup 脚本第 7 步）
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File tests/verify-tenants.ps1

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot

$GatewayUrl = 'http://127.0.0.1:18080'
$RedisCli = Join-Path $root 'runtime\redis\Redis-7.4.0-Windows-x64-msys2\redis-cli.exe'
$KeyPrefix = 'eatc:q'
$TenantsFile = Join-Path $root 'deploy\quota\tenants.yaml'

$stateFile = Join-Path $root 'runtime\newapi-channel.json'
if (-not (Test-Path $stateFile)) {
    Write-Error "未找到渠道状态文件: $stateFile"
    exit 1
}
$state = Get-Content $stateFile -Raw | ConvertFrom-Json
$AppKey = $state.appKey

$script:passCount = 0
$script:failCount = 0
$script:failures = @()

# 断言并记录结果。
function Assert-True {
    param(
        [Parameter(Mandatory = $true)][string]$Name,
        [Parameter(Mandatory = $true)][bool]$Condition,
        [string]$Detail = ''
    )
    if ($Condition) {
        Write-Host "  [通过] $Name" -ForegroundColor Green
        $script:passCount++
    }
    else {
        Write-Host "  [失败] $Name  $Detail" -ForegroundColor Red
        $script:failCount++
        $script:failures += "$Name  $Detail"
    }
}

# 发起一次 OpenAI 兼容请求。
function Invoke-Chat {
    param(
        [Parameter(Mandatory = $true)][string]$Model,
        [hashtable]$Extra = @{},
        [int]$TimeoutSec = 60,
        [string]$ApiKey = $script:AppKey
    )
    $bodyFile = Join-Path $env:TEMP ("eatc_vt_{0}.json" -f [guid]::NewGuid().ToString('N'))
    $payload = @{
        model    = $Model
        messages = @(@{ role = 'user'; content = 'EATC 多租户验证' })
        stream   = $false
    }
    foreach ($k in $Extra.Keys) { $payload[$k] = $Extra[$k] }
    [System.IO.File]::WriteAllText($bodyFile, ($payload | ConvertTo-Json -Depth 8 -Compress), (New-Object System.Text.UTF8Encoding($false)))
    $outFile = Join-Path $env:TEMP ("eatc_vt_out_{0}.txt" -f [guid]::NewGuid().ToString('N'))
    $env:EATC_TEST_KEY = $ApiKey
    $status = & curl.exe -s -o $outFile -w '%{http_code}' --max-time $TimeoutSec `
        -X POST "$GatewayUrl/v1/chat/completions" `
        -H "Authorization: Bearer $env:EATC_TEST_KEY" `
        -H 'Content-Type: application/json' --data-binary "@$bodyFile"
    $rawBody = if (Test-Path $outFile) { [System.IO.File]::ReadAllText($outFile, [System.Text.Encoding]::UTF8) } else { '' }
    Remove-Item $outFile, $bodyFile -ErrorAction SilentlyContinue
    return @{ Status = $status; Body = $rawBody }
}

# 把 key 转换为可安全传给 msys2 版 redis-cli 的形式。
#
# IMPORTANT: msys2 会对参数做花括号展开剥掉 hash tag 花括号（实测踩坑），
# 必须反斜杠转义；del 的每个 key 也要转义。
function ConvertTo-CliKey {
    param([Parameter(Mandatory = $true)][string]$Key)
    return ($Key -replace '\{', '\{' -replace '\}', '\}')
}

# 清理指定命名空间的全部额度 key（花括号与无花括号残留都清）。
function Clear-QuotaNs {
    param([Parameter(Mandatory = $true)][string]$Namespace)
    foreach ($pattern in @(
        (ConvertTo-CliKey "$KeyPrefix`:{$Namespace}:*"),
        "$KeyPrefix`:$Namespace`:*"
    )) {
        $keys = & $RedisCli -h 127.0.0.1 -p 6379 --scan --pattern $pattern 2>$null
        if ($keys -and @($keys).Count -gt 0) {
            $escaped = @($keys | ForEach-Object { ConvertTo-CliKey $_ })
            & $RedisCli -h 127.0.0.1 -p 6379 del @escaped 2>$null | Out-Null
        }
    }
}

# 查询指定命名空间下是否存在额度桶（any bucket）。
function Test-NsBucketExists {
    param([Parameter(Mandatory = $true)][string]$Namespace)
    $pattern = ConvertTo-CliKey "$KeyPrefix`:{$Namespace}:bucket:*"
    $keys = @(& $RedisCli -h 127.0.0.1 -p 6379 --scan --pattern $pattern 2>$null)
    return ($keys.Count -gt 0)
}

# 备份并恢复规则文件的辅助。
$originalTenants = [System.IO.File]::ReadAllText($TenantsFile, [System.Text.Encoding]::UTF8)
# 用 try/finally 保证无论测试成败都恢复原文件。
try {
    Write-Host ''
    Write-Host '=== EATC 多租户动态配额验证 ===' -ForegroundColor Cyan

    # -----------------------------------------------------------------
    # 用例 1：已注册租户 → 租户独立命名空间
    # -----------------------------------------------------------------
    Write-Host "`n[用例 1] 已注册租户：桶落在租户命名空间" -ForegroundColor Cyan
    Clear-QuotaNs 'tenant-default'
    Clear-QuotaNs 'default'

    $r1 = Invoke-Chat -Model 'eatc-main'
    Assert-True '请求成功返回 200' ($r1.Status -eq '200') "状态码: $($r1.Status)"
    Assert-True '桶落在租户命名空间 tenant-default' (Test-NsBucketExists 'tenant-default') '未找到 tenant-default 命名空间的桶'
    Assert-True 'default 兜底命名空间未被使用' (-not (Test-NsBucketExists 'default')) 'default 命名空间出现桶，说明注册表未命中租户规则'

    # -----------------------------------------------------------------
    # 用例 2：未注册消费方 → default 兜底命名空间
    # -----------------------------------------------------------------
    Write-Host "`n[用例 2] 未注册消费方：落到 default 兜底" -ForegroundColor Cyan

    # 用一个未注册的假令牌请求：网关会算出新的 consumer 哈希，
    # 注册表查不到 → default 规则（limit=10000000，应放行）。
    # NOTE: New API 会拒绝无效令牌吗？——令牌鉴权发生在 New API 层；
    # 网关额度检查在其之前，因此即使上游 401，桶也会落在 default。
    Clear-QuotaNs 'default'
    $r2 = Invoke-Chat -Model 'eatc-main' -ApiKey 'sk-unregistered-fake-token'
    Assert-True '未注册消费方的请求已发出（上游 401 或正常响应）' ($r2.Status -ne '') "状态码: $($r2.Status)"
    Assert-True '桶落在 default 兜底命名空间' (Test-NsBucketExists 'default') '未找到 default 命名空间的桶'

    # -----------------------------------------------------------------
    # 用例 3：限额热更新（改文件约 2 秒生效）
    # -----------------------------------------------------------------
    Write-Host "`n[用例 3] 热更新：租户限额下调后自动拒绝" -ForegroundColor Cyan
    Clear-QuotaNs 'tenant-default'

    # 把租户限额调到极小，模拟「管理员给某租户降配」。
    $hotContent = $originalTenants -replace 'limit: 10000000', 'limit: 1'
    [System.IO.File]::WriteAllText($TenantsFile, $hotContent, (New-Object System.Text.UTF8Encoding($false)))

    # 等待 mtime 轮询感知（轮询 2 秒，给足余量）。
    Start-Sleep -Seconds 4

    $r3 = Invoke-Chat -Model 'eatc-main'
    Assert-True '限额下调后请求被 429 拒绝' ($r3.Status -eq '429') "状态码: $($r3.Status)，响应: $($r3.Body.Substring(0, [Math]::Min(150, $r3.Body.Length)))"

    # 恢复限额。
    [System.IO.File]::WriteAllText($TenantsFile, $originalTenants, (New-Object System.Text.UTF8Encoding($false)))
    Start-Sleep -Seconds 4
    Clear-QuotaNs 'tenant-default'
    $r3b = Invoke-Chat -Model 'eatc-main'
    Assert-True '限额恢复后请求重新放行' ($r3b.Status -eq '200') "状态码: $($r3b.Status)"

    # -----------------------------------------------------------------
    # 用例 4：坏文件保护（解析失败沿用旧规则）
    # -----------------------------------------------------------------
    Write-Host "`n[用例 4] 热更新安全底线：规则文件写坏不清空线上规则" -ForegroundColor Cyan
    Clear-QuotaNs 'tenant-default'

    # 先写一个合法的「限 1」版本并等生效。
    $hotContent = $originalTenants -replace 'limit: 10000000', 'limit: 1'
    [System.IO.File]::WriteAllText($TenantsFile, $hotContent, (New-Object System.Text.UTF8Encoding($false)))
    Start-Sleep -Seconds 4
    $r4 = Invoke-Chat -Model 'eatc-main'
    Assert-True '前置：限额 1 生效（429）' ($r4.Status -eq '429') "状态码: $($r4.Status)"

    # 写入坏文件：解析失败应沿用「限 1」的旧规则，而不是放行（等效于清空）。
    [System.IO.File]::WriteAllText($TenantsFile, 'tenants: [ 坏掉的: yaml: {', (New-Object System.Text.UTF8Encoding($false)))
    Start-Sleep -Seconds 4
    $r4b = Invoke-Chat -Model 'eatc-main'
    Assert-True '坏文件时沿用旧规则继续拒绝' ($r4b.Status -eq '429') "状态码: $($r4b.Status)（若 200 说明坏文件把规则清空了）"

    # 恢复原始文件。
    [System.IO.File]::WriteAllText($TenantsFile, $originalTenants, (New-Object System.Text.UTF8Encoding($false)))
    Start-Sleep -Seconds 4
    Clear-QuotaNs 'tenant-default'
    Clear-QuotaNs 'default'
    $r4c = Invoke-Chat -Model 'eatc-main'
    Assert-True '恢复原文件后链路正常' ($r4c.Status -eq '200') "状态码: $($r4c.Status)"

    # -----------------------------------------------------------------
    Write-Host ''
    Write-Host '=== 验证结果 ===' -ForegroundColor Cyan
    Write-Host "通过: $script:passCount  失败: $script:failCount" -ForegroundColor $(if ($script:failCount -eq 0) { 'Green' } else { 'Red' })
    if ($script:failCount -gt 0) {
        Write-Host "`n失败用例：" -ForegroundColor Red
        foreach ($f in $script:failures) { Write-Host "  - $f" -ForegroundColor Red }
        exit 1
    }
    Write-Host "`n全部通过。" -ForegroundColor Green
    exit 0
}
finally {
    # 无论成败恢复规则文件原内容，避免污染后续使用。
    [System.IO.File]::WriteAllText($TenantsFile, $originalTenants, (New-Object System.Text.UTF8Encoding($false)))
}
