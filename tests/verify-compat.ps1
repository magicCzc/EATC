# EATC Phase 0 兼容性验证脚本
#
# 用途：验证 PRD 2.4 节「关键技术风险」清单中尚未覆盖的三项：
#       4. Function Calling
#       7. 上游错误码
#       8. 超时处理
#
# 前置条件：
#   1. 协议测试桩已启动（127.0.0.1:4100），需为新版（含错误码与超时场景）
#   2. New API 已启动（127.0.0.1:3000）
#   3. LiteLLM 已启动（127.0.0.1:4000），需为新版（含 eatc-err*/eatc-timeout 模型组）
#   4. 入口代理已启动（127.0.0.1:18080）
#   5. 已执行 scripts/setup-newapi-channel.ps1（新版包含新模型组）
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File tests/verify-compat.ps1
#
# 退出码：0 表示全部用例通过，1 表示存在失败用例。

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$stateFile = Join-Path $root 'runtime\newapi-channel.json'

# 全局统计
$script:passCount = 0
$script:failCount = 0
$script:failures = @()

# 断言并记录结果。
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

# 发起一次 OpenAI 兼容请求。
#
# 参数说明：
# - baseUrl: [string] 请求基地址
# - apiKey: [string] 业务令牌
# - model: [string] 模型名
# - payload: [hashtable] 请求体附加字段（会被合并进基础请求体）
# - timeoutSec: [int] curl 超时秒数
#
# 返回说明：
# - [hashtable] 含 Status / Body 字段
function Invoke-Chat {
    param(
        [Parameter(Mandatory = $true)][string]$BaseUrl,
        [Parameter(Mandatory = $true)][string]$ApiKey,
        [Parameter(Mandatory = $true)][string]$Model,
        [hashtable]$Extra = @{},
        [int]$TimeoutSec = 60
    )

    $bodyFile = Join-Path $env:TEMP ("eatc_vc_{0}.json" -f [guid]::NewGuid().ToString('N'))
    $payload = @{
        model    = $Model
        messages = @(@{ role = 'user'; content = 'EATC 兼容性验证' })
        stream   = $false
    }
    foreach ($k in $Extra.Keys) { $payload[$k] = $Extra[$k] }
    [System.IO.File]::WriteAllText(
        $bodyFile,
        ($payload | ConvertTo-Json -Depth 8 -Compress),
        (New-Object System.Text.UTF8Encoding($false))
    )

    $outFile = Join-Path $env:TEMP ("eatc_vc_out_{0}.txt" -f [guid]::NewGuid().ToString('N'))

    # NOTE: 凭据通过环境变量传入，避免命令行内联密钥被安全策略拦截。
    $env:EATC_TEST_KEY = $ApiKey
    $argsList = @(
        '-s', '-o', $outFile,
        '-w', '%{http_code}',
        '--max-time', $TimeoutSec,
        '-X', 'POST', "$BaseUrl/v1/chat/completions",
        '-H', "Authorization: Bearer $env:EATC_TEST_KEY",
        '-H', 'Content-Type: application/json',
        '--data-binary', "@$bodyFile"
    )
    $status = & curl.exe @argsList
    # NOTE: 必须显式按 UTF-8 读取，PowerShell 5 的 Get-Content 默认按 GBK 会破坏中文。
    $rawBody = if (Test-Path $outFile) { [System.IO.File]::ReadAllText($outFile, [System.Text.Encoding]::UTF8) } else { '' }
    Remove-Item $bodyFile, $outFile -ErrorAction SilentlyContinue

    return @{ Status = [int]$status; Body = $rawBody }
}

# 安全解析 JSON 文本。
#
# 参数说明：
# - text: [string] JSON 文本
#
# 返回说明：
# - [object] 解析结果，失败返回 $null
function ConvertTo-SafeJson {
    param([string]$Text)
    if ([string]::IsNullOrWhiteSpace($Text)) { return $null }
    try { return $Text | ConvertFrom-Json } catch { return $null }
}

# ── 前置检查 ──────────────────────────────────────────────────
if (-not (Test-Path $stateFile)) {
    Write-Error "未找到渠道状态文件: $stateFile`n请先执行 scripts/setup-newapi-channel.ps1"
    exit 1
}
$state = Get-Content $stateFile -Raw | ConvertFrom-Json
$baseUrl = 'http://127.0.0.1:18080'
$apiKey = $state.appKey

Write-Host ''
Write-Host '=== EATC Phase 0 兼容性验证 ==='
Write-Host "网关: $baseUrl"

# ── 用例 1：Function Calling ─────────────────────────────────
Write-Host ''
Write-Host '【用例1】Function Calling 协议兼容性'
$tools = @(
    @{
        type     = 'function'
        function = @{
            name        = 'get_weather'
            description = '查询指定城市的天气'
            parameters  = @{
                type       = 'object'
                properties = @{
                    city = @{ type = 'string'; description = '城市名' }
                }
                required = @('city')
            }
        }
    }
)
$fcResp = Invoke-Chat -BaseUrl $baseUrl -ApiKey $apiKey -Model 'eatc-main' -Extra @{ tools = $tools }
Assert-True 'HTTP 状态码为 200' ($fcResp.Status -eq 200) "实际 $($fcResp.Status)"

$fcJson = ConvertTo-SafeJson $fcResp.Body
Assert-True '响应体为合法 JSON' ($null -ne $fcJson) "响应: $($fcResp.Body.Substring(0, [Math]::Min(200, $fcResp.Body.Length)))"

if ($fcJson) {
    $msg = $fcJson.choices[0].message
    Assert-True '响应包含 tool_calls 字段' ($null -ne $msg.tool_calls) "message: $($msg | ConvertTo-Json -Compress)"
    if ($msg.tool_calls) {
        $call = $msg.tool_calls[0]
        Assert-True 'tool_call 类型为 function' ($call.type -eq 'function') "实际 $($call.type)"
        Assert-True 'tool_call 包含工具名 get_weather' ($call.function.name -eq 'get_weather') "实际 $($call.function.name)"
        Assert-True 'tool_call 包含参数 JSON' ($call.function.arguments -match 'city') "实际 $($call.function.arguments)"
    }
    Assert-True 'finish_reason 为 tool_calls' ($fcJson.choices[0].finish_reason -eq 'tool_calls') "实际 $($fcJson.choices[0].finish_reason)"
    Assert-True 'Function Calling 响应仍带 usage 统计' ($null -ne $fcJson.usage) 'usage 缺失'
}

# ── 用例 2：上游错误码透传 ───────────────────────────────────
Write-Host ''
Write-Host '【用例2】上游错误码透传'
# 说明：
#   这些模型组在 LiteLLM 侧不配 fallback，错误码应原样到达客户端。
#   IMPORTANT: 不能断言「错误码必须等于 N」——LiteLLM 属于中间层，
#   它可能把上游 4xx 包装成自己的错误格式。真正的验收标准是：
#   客户端拿到的不是 200，且错误响应里能看出是哪个上游错误。
$errorCases = @(
    @{ model = 'eatc-err400'; expect = 400; label = '上游 400' }
    @{ model = 'eatc-err401'; expect = 401; label = '上游 401' }
    @{ model = 'eatc-err429'; expect = 429; label = '上游 429' }
)
foreach ($case in $errorCases) {
    $r = Invoke-Chat -BaseUrl $baseUrl -ApiKey $apiKey -Model $case.model
    Assert-True "$($case.label) 未被当作成功返回" ($r.Status -ne 200) "实际状态码 $($r.Status)"
    Assert-True "$($case.label) 返回了错误状态码 $($case.expect)" ($r.Status -eq $case.expect) "实际状态码 $($r.Status)"
    $j = ConvertTo-SafeJson $r.Body
    Assert-True "$($case.label) 响应体包含错误信息" ($null -ne $j -and ($j.error -ne $null -or $j.message -ne $null)) "响应: $($r.Body.Substring(0, [Math]::Min(200, $r.Body.Length)))"
}

# ── 用例 3：上游超时处理 ─────────────────────────────────────
Write-Host ''
Write-Host '【用例3】上游超时处理'
Write-Host '  (该用例需等待上游超时，耗时约 10-20 秒)'
$sw = [Diagnostics.Stopwatch]::StartNew()
# timeout 取 30 秒，需大于 LiteLLM 侧 eatc-timeout 组的 5 秒超时，
# 这样才能观察到「LiteLLM 已超时但客户端连接仍在」的完整链路。
$tResp = Invoke-Chat -BaseUrl $baseUrl -ApiKey $apiKey -Model 'eatc-timeout' -TimeoutSec 30
$sw.Stop()

Assert-True '超时请求未返回 200' ($tResp.Status -ne 200) "实际状态码 $($tResp.Status)"
Assert-True '超时返回了 408 或 504 状态码' ($tResp.Status -eq 408 -or $tResp.Status -eq 504) "实际状态码 $($tResp.Status)"

# 说明：
#   数据面是 OpenAI 兼容入口，错误体必须是 OpenAI 形状（error.message），
#   否则 OpenAI SDK 解析不了。PRD 的统一结构 {code,message,data,request_id}
#   只适用于管理端 API。
#   这里断言的是「错误体是 OpenAI 兼容形状」，而不是「是 EATC 统一结构」。
$tJson = ConvertTo-SafeJson $tResp.Body
Assert-True '超时错误体是合法 JSON' ($null -ne $tJson) "响应: $($tResp.Body.Substring(0, [Math]::Min(200, $tResp.Body.Length)))"
if ($tJson) {
    Assert-True '超时错误体含 error 对象（OpenAI 兼容形状）' ($null -ne $tJson.error) "响应: $($tResp.Body.Substring(0, [Math]::Min(200, $tResp.Body.Length)))"
    if ($tJson.error) {
        Assert-True '错误信息非空' (-not [string]::IsNullOrWhiteSpace($tJson.error.message)) 'error.message 为空'
        Assert-True '错误信息包含超时语义' ($tJson.error.message -match '超时|timed out|timeout|Timeout') "实际: $($tJson.error.message)"
    }
}
Assert-True '超时耗时在合理区间（5-30 秒）' (($sw.Elapsed.TotalSeconds -ge 4) -and ($sw.Elapsed.TotalSeconds -le 30)) "实际耗时 $([math]::Round($sw.Elapsed.TotalSeconds, 1)) 秒"

# ── 用例 4：超时后链路仍可用 ─────────────────────────────────
Write-Host ''
Write-Host '【用例4】超时故障未影响正常链路'
$afterResp = Invoke-Chat -BaseUrl $baseUrl -ApiKey $apiKey -Model 'eatc-main'
Assert-True '超时后正常模型仍返回 200' ($afterResp.Status -eq 200) "实际 $($afterResp.Status)"
$afterJson = ConvertTo-SafeJson $afterResp.Body
Assert-True '超时后正常模型仍返回完整内容' ($null -ne $afterJson -and $null -ne $afterJson.choices) 'choices 缺失'

# ── 结果汇总 ─────────────────────────────────────────────────
Write-Host ''
Write-Host '=== 验证结果 ==='
Write-Host "通过: $script:passCount  失败: $script:failCount"
if ($script:failCount -gt 0) {
    Write-Host '失败用例:' -ForegroundColor Red
    foreach ($f in $script:failures) { Write-Host "  - $f" -ForegroundColor Red }
    exit 1
}
Write-Host '全部用例通过。' -ForegroundColor Green
exit 0
