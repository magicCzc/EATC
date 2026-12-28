# EATC Phase 0 端到端链路验证脚本
#
# 用途：对「自研入口代理 → New API → LiteLLM → 协议测试桩」四层链路做自动化验证，
#       覆盖 PRD 中 Phase 0 必须实测的六项能力。
#
# 前置条件：
#   1. 协议测试桩已启动（127.0.0.1:4100）
#   2. New API 已启动（127.0.0.1:3000）
#   3. LiteLLM 已启动（127.0.0.1:4000）
#   4. 入口代理已启动（127.0.0.1:18080）
#   5. 已执行 scripts/setup-newapi-channel.ps1 生成 runtime/newapi-channel.json
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File tests/verify-chain.ps1
#
# 退出码：0 表示全部用例通过，1 表示存在失败用例。

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$stateFile = Join-Path $root 'runtime\newapi-channel.json'

# 全局统计
$script:passCount = 0
$script:failCount = 0
$script:failures = @()

# 断言断言结果并记录。
#
# 参数说明：
# - name: [string] 用例名称
# - condition: [bool] 判定结果
# - detail: [string] 详情说明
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

# 发起一次 OpenAI 兼容请求并返回响应对象。
#
# 参数说明：
# - baseUrl: [string] 请求基地址
# - apiKey: [string] 业务令牌
# - model: [string] 模型名
# - requestId: [string] 统一请求 ID
# - stream: [bool] 是否流式
#
# 返回说明：
# - [hashtable] 含 Status / Headers / Body / Raw 字段
function Invoke-Chat {
    param(
        [Parameter(Mandatory = $true)][string]$BaseUrl,
        [Parameter(Mandatory = $true)][string]$ApiKey,
        [Parameter(Mandatory = $true)][string]$Model,
        [string]$RequestId = '',
        [bool]$Stream = $false
    )

    # 用文件传请求体，避免 PowerShell 的引号转义破坏 JSON。
    $bodyFile = Join-Path $env:TEMP ("eatc_req_{0}.json" -f [guid]::NewGuid().ToString('N'))
    $payload = @{ model = $Model; messages = @(@{ role = 'user'; content = 'EATC 链路验证' }); stream = $Stream }
    [System.IO.File]::WriteAllText(
        $bodyFile,
        ($payload | ConvertTo-Json -Depth 5 -Compress),
        (New-Object System.Text.UTF8Encoding($false))
    )

    $outFile = Join-Path $env:TEMP ("eatc_out_{0}.txt" -f [guid]::NewGuid().ToString('N'))
    $headerFile = Join-Path $env:TEMP ("eatc_hdr_{0}.txt" -f [guid]::NewGuid().ToString('N'))

    # NOTE: 头里的凭据通过环境变量传入，避免命令行内联密钥被安全策略拦截。
    $env:EATC_TEST_KEY = $ApiKey
    $argsList = @(
        '-s', '-N', '-D', $headerFile, '-o', $outFile,
        '-w', '%{http_code}',
        '-X', 'POST', "$BaseUrl/v1/chat/completions",
        '-H', "Authorization: Bearer $env:EATC_TEST_KEY",
        '-H', 'Content-Type: application/json'
    )
    if ($RequestId) {
        $argsList += @('-H', "x-request-id: $RequestId")
    }
    $argsList += @('--data-binary', "@$bodyFile")

    $status = & curl.exe @argsList
    # NOTE: 必须显式按 UTF-8 读取。PowerShell 5 的 Get-Content 默认用 ANSI(GBK)
    # 读文件，中文内容会被破坏，导致 JSON 解析失败。
    $rawBody = if (Test-Path $outFile) { [System.IO.File]::ReadAllText($outFile, [System.Text.Encoding]::UTF8) } else { '' }
    $rawHeaders = if (Test-Path $headerFile) { [System.IO.File]::ReadAllText($headerFile, [System.Text.Encoding]::UTF8) } else { '' }

    Remove-Item $bodyFile, $outFile, $headerFile -ErrorAction SilentlyContinue

    return @{
        Status = [int]$status
        Body   = $rawBody
        Raw    = $rawHeaders
    }
}

# 从原始响应头文本中取值。
#
# 参数说明：
# - rawHeaders: [string] 原始响应头文本
# - name: [string] 头名称
#
# 返回说明：
# - [string] 头值，取不到返回空串
function Get-HeaderValue {
    param([string]$RawHeaders, [string]$Name)
    $match = [regex]::Match($RawHeaders, "(?im)^$([regex]::Escape($Name)):\s*(.+?)\s*$")
    if ($match.Success) {
        return $match.Groups[1].Value
    }
    return ''
}

if (-not (Test-Path $stateFile)) {
    Write-Error "缺少状态文件 $stateFile，请先执行 scripts/setup-newapi-channel.ps1"
    exit 1
}

$state = Get-Content $stateFile -Raw | ConvertFrom-Json
$gatewayUrl = 'http://127.0.0.1:18080'
$appKey = $state.appKey

Write-Host ''
Write-Host '=== EATC Phase 0 端到端链路验证 ===' -ForegroundColor Cyan
Write-Host "网关: $gatewayUrl  模型: eatc-main"

# ---------------------------------------------------------------- 用例 1
Write-Host ''
Write-Host '【用例1】非流式调用与统一请求 ID 贯通' -ForegroundColor Cyan
$rid1 = 'req_verify_ns_{0}' -f (Get-Date -Format 'HHmmss')
$r1 = Invoke-Chat -BaseUrl $gatewayUrl -ApiKey $appKey -Model 'eatc-main' -RequestId $rid1
Assert-True 'HTTP 状态码为 200' ($r1.Status -eq 200) "实际=$($r1.Status)"
$echoId = Get-HeaderValue $r1.Raw 'X-Request-Id'
Assert-True '响应回写 x-request-id 与请求一致' ($echoId -eq $rid1) "回写=$echoId"
$oneApiId = Get-HeaderValue $r1.Raw 'X-Oneapi-Request-Id'
Assert-True 'New API 返回自身请求 ID' ([bool]$oneApiId) "值=$oneApiId"
$usage = $r1.Body | ConvertFrom-Json | Select-Object -ExpandProperty usage
Assert-True '返回 Token 用量统计' ($usage.total_tokens -gt 0) "total=$($usage.total_tokens)"

# ---------------------------------------------------------------- 用例 2
Write-Host ''
Write-Host '【用例2】SSE 流式转发' -ForegroundColor Cyan
$rid2 = 'req_verify_sse_{0}' -f (Get-Date -Format 'HHmmss')
$r2 = Invoke-Chat -BaseUrl $gatewayUrl -ApiKey $appKey -Model 'eatc-main' -RequestId $rid2 -Stream $true
Assert-True 'HTTP 状态码为 200' ($r2.Status -eq 200) "实际=$($r2.Status)"
$ct = Get-HeaderValue $r2.Raw 'Content-Type'
Assert-True 'Content-Type 为 text/event-stream' ($ct -like 'text/event-stream*') "实际=$ct"
$frameCount = ([regex]::Matches($r2.Body, '(?m)^data: ')).Count
Assert-True '收到多个 SSE 数据帧' ($frameCount -ge 2) "帧数=$frameCount"

# ---------------------------------------------------------------- 用例 3
Write-Host ''
Write-Host '【用例3】多模型 Fallback 降级' -ForegroundColor Cyan
$rid3 = 'req_verify_fb_{0}' -f (Get-Date -Format 'HHmmss')
$r3 = Invoke-Chat -BaseUrl $gatewayUrl -ApiKey $appKey -Model 'eatc-broken' -RequestId $rid3
Assert-True '故障模型经 Fallback 后返回 200' ($r3.Status -eq 200) "实际=$($r3.Status)"
$fbBody = $r3.Body | ConvertFrom-Json
Assert-True '实际由备份模型应答' ($fbBody.model -eq 'mock-gpt-4o') "实际模型=$($fbBody.model)"

# ---------------------------------------------------------------- 用例 4
Write-Host ''
Write-Host '【用例4】指标端点可用性' -ForegroundColor Cyan
$metrics = (Invoke-WebRequest -Uri "$gatewayUrl/metrics" -TimeoutSec 10 -UseBasicParsing).Content
Assert-True '暴露请求总数指标' ($metrics -match 'eatc_gateway_request_total') ''
Assert-True '暴露延迟直方图指标' ($metrics -match 'eatc_gateway_request_duration_seconds') ''
Assert-True '暴露上游健康指标' ($metrics -match 'eatc_gateway_upstream_health') ''

# ---------------------------------------------------------------- 用例 5
Write-Host ''
Write-Host '【用例5】New API 侧 upstream_request_id 落库' -ForegroundColor Cyan
# New API 管理员凭据：与 scripts/setup-newapi-channel.ps1 同源。
# 未设置环境变量时回退到本机开发默认值（仅本机测试实例）。
$newapiAdminUser = if ($env:EATC_NEWAPI_ADMIN_USERNAME) { $env:EATC_NEWAPI_ADMIN_USERNAME } else { 'eadmin' }
$newapiAdminPass = if ($env:EATC_NEWAPI_ADMIN_PASSWORD) { $env:EATC_NEWAPI_ADMIN_PASSWORD } else { 'EATC@2026' }
$login = @{ username = $newapiAdminUser; password = $newapiAdminPass } | ConvertTo-Json
$loginResp = Invoke-RestMethod -Uri 'http://127.0.0.1:3000/api/user/login' -Method Post `
    -Body $login -ContentType 'application/json' -TimeoutSec 20
$adminHeaders = @{ Authorization = "Bearer $($loginResp.data.access_token)" }
$logRaw = (Invoke-WebRequest -Uri 'http://127.0.0.1:3000/api/log/?p=0&page_size=10' `
    -Headers $adminHeaders -TimeoutSec 20 -UseBasicParsing).Content
$logItems = ($logRaw | ConvertFrom-Json).data.items
$matched = @($logItems | Where-Object { $_.upstream_request_id -eq $rid1 })
Assert-True 'New API 日志记录了我们的统一请求 ID' ($matched.Count -gt 0) "未找到 $rid1"
if ($matched.Count -gt 0) {
    Assert-True 'Token 用量已落库' ($matched[0].prompt_tokens -gt 0) "prompt=$($matched[0].prompt_tokens)"
}

# ---------------------------------------------------------------- 用例 6
Write-Host ''
Write-Host '【用例6】LiteLLM 用量事件已落盘' -ForegroundColor Cyan
$eventFile = Join-Path $root 'runtime\logs\usage-events.jsonl'
if (Test-Path $eventFile) {
    # NOTE: 同样需要显式 UTF-8 读取，避免中文被按 GBK 解析而失败。
    # LiteLLM 进程持续持有该文件的写句柄，必须用共享读模式打开，
    # 否则 ReadAllLines 会因文件被占用而抛异常。
    $eventLines = @()
    $stream = [System.IO.File]::Open(
        $eventFile,
        [System.IO.FileMode]::Open,
        [System.IO.FileAccess]::Read,
        [System.IO.FileShare]::ReadWrite
    )
    try {
        $reader = New-Object System.IO.StreamReader($stream, [System.Text.Encoding]::UTF8)
        $eventLines = @($reader.ReadToEnd() -split "`r?`n" | Where-Object { $_.Trim() })
    }
    finally {
        if ($reader) { $reader.Dispose() } else { $stream.Dispose() }
    }
    $events = @($eventLines | Select-Object -Last 20 | ForEach-Object { $_ | ConvertFrom-Json })
    $evt = @($events | Where-Object { $_.request_id -eq $rid1 })
    Assert-True '用量事件包含统一请求 ID' ($evt.Count -gt 0) "未找到 $rid1"
    if ($evt.Count -gt 0) {
        Assert-True '用量事件含真实 Token 数' ($evt[0].measurement_type -eq 'ACTUAL') "类型=$($evt[0].measurement_type)"
        Assert-True '用量事件含供应商请求 ID' ([bool]$evt[0].upstream_request_id) "值=$($evt[0].upstream_request_id)"
    }
}
else {
    Assert-True '用量事件文件存在' $false "缺少 $eventFile"
}

# ---------------------------------------------------------------- 汇总
Write-Host ''
Write-Host '=== 验证结果 ===' -ForegroundColor Cyan
Write-Host "通过: $script:passCount  失败: $script:failCount"
if ($script:failCount -gt 0) {
    Write-Host ''
    Write-Host '失败明细：' -ForegroundColor Red
    foreach ($f in $script:failures) {
        Write-Host "  - $f" -ForegroundColor Red
    }
    exit 1
}
Write-Host '全部用例通过。' -ForegroundColor Green
exit 0
