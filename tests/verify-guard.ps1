# EATC 网关自身能力验证脚本（限流 + 熔断）
#
# 用途：实测自研入口代理的两项流量治理能力。
#       这两项是 PRD 对「AI 流量中心」的硬要求，必须有运行时证据。
#
# 实现方式：以 gateway-guard.yaml 启动独立网关实例（端口 18090），
#           上游指向一个无人监听的端口，制造确定性失败。
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File tests/verify-guard.ps1
#
# 退出码：0 表示全部通过，1 表示存在失败。

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$gatewayExe = Join-Path $root 'runtime\gateway.exe'
$guardConfig = Join-Path $root 'gateway\configs\gateway-guard.yaml'
$guardUrl = 'http://127.0.0.1:18090'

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

# 发起一次请求并返回状态码。
#
# 参数说明：
# - url: [string] 请求地址
# - apiKey: [string] 调用方标识。限流按此维度分桶，
#            熔断测试需用不同 Key 避免被限流先行拦截。
#
# 返回说明：
# - [int] HTTP 状态码
function Invoke-Status {
    param(
        [Parameter(Mandatory = $true)][string]$Url,
        [string]$ApiKey = ''
    )
    $argsList = @(
        '-s', '-o', 'NUL', '-w', '%{http_code}', '--max-time', '10', '-X', 'POST', $Url,
        '-H', 'Content-Type: application/json', '--data-raw', '{"model":"x"}'
    )
    if ($ApiKey) {
        $argsList += @('-H', "Authorization: Bearer $ApiKey")
    }
    $status = & curl.exe @argsList
    return [int]$status
}

if (-not (Test-Path $gatewayExe)) {
    Write-Error "缺少网关可执行文件 $gatewayExe，请先执行 scripts/build.ps1"
    exit 1
}

Write-Host ''
Write-Host '=== EATC 网关流量治理能力验证 ===' -ForegroundColor Cyan
Write-Host "验证实例: $guardUrl"

# 启动独立验证实例。
$proc = Start-Process -FilePath $gatewayExe -ArgumentList @('-config', $guardConfig) `
    -WorkingDirectory $root -PassThru -WindowStyle Hidden
Write-Host "网关 PID: $($proc.Id)"

try {
    # 等待实例就绪。
    $ready = $false
    for ($i = 0; $i -lt 20; $i++) {
        Start-Sleep -Milliseconds 500
        try {
            Invoke-WebRequest -Uri "$guardUrl/metrics" -TimeoutSec 3 -UseBasicParsing | Out-Null
            $ready = $true
            break
        }
        catch { }
    }
    if (-not $ready) {
        Write-Error '验证实例启动超时'
        exit 1
    }

    # ------------------------------------------------------------ 限流
    Write-Host ''
    Write-Host '【限流】per_key_rpm=2, burst=1' -ForegroundColor Cyan
    $codes = @()
    for ($i = 1; $i -le 5; $i++) {
        $codes += (Invoke-Status "$guardUrl/v1/chat/completions")
    }
    Write-Host "  状态码序列: $($codes -join ',')"
    $limited = @($codes | Where-Object { $_ -eq 429 }).Count
    Assert-True '超出配额后返回 429' ($limited -ge 1) "序列=$($codes -join ',')"
    Assert-True '配额内请求未被限流' ($codes[0] -ne 429) "首个=$($codes[0])"

    # 检查限流响应头与指标。
    $retryAfter = & curl.exe -s -D - -o NUL --max-time 10 -X POST "$guardUrl/v1/chat/completions" `
        -H 'Content-Type: application/json' --data-raw '{"model":"x"}'
    $hasRetryAfter = ($retryAfter -join "`n") -match '(?im)^Retry-After:\s*\d+'
    Assert-True '限流响应带 Retry-After 头' $hasRetryAfter ''

    $metrics = (Invoke-WebRequest -Uri "$guardUrl/metrics" -TimeoutSec 10 -UseBasicParsing).Content
    # NOTE: 指标带 label，形如 eatc_gateway_rate_limited_total{upstream="..."} 3，
    # 因此匹配时不能直接跟数字。
    Assert-True '限流计数已暴露到指标' ($metrics -match 'eatc_gateway_rate_limited_total\{[^}]*\}\s+\d+') ''

    # ------------------------------------------------------------ 熔断
    Write-Host ''
    Write-Host '【熔断】上游不可达, failure_threshold=3' -ForegroundColor Cyan
    # NOTE: 限流检查在熔断检查之前（限流优先，避免无效请求打到上游），
    # 因此熔断验证必须用不同的调用方 Key，绕开限流配额才能触达上游。
    $breakerCodes = @()
    for ($i = 1; $i -le 8; $i++) {
        $breakerCodes += (Invoke-Status "$guardUrl/v1/chat/completions" -ApiKey "guard-breaker-$i")
        # 每次请求间隔 2 秒，观察熔断打开与冷却。
        Start-Sleep -Seconds 2
    }
    Write-Host "  状态码序列: $($breakerCodes -join ',')"
    $circuitOpen = @($breakerCodes | Where-Object { $_ -eq 503 }).Count
    Assert-True '熔断后返回 503' ($circuitOpen -ge 1) "序列=$($breakerCodes -join ',')"
    Assert-True '熔断前为上游错误 502' (@($breakerCodes | Where-Object { $_ -eq 502 }).Count -ge 1) "序列=$($breakerCodes -join ',')"

    $metrics = (Invoke-WebRequest -Uri "$guardUrl/metrics" -TimeoutSec 10 -UseBasicParsing).Content
    Assert-True '熔断计数已暴露到指标' ($metrics -match 'eatc_gateway_circuit_open_total\{[^}]*\}\s+\d+') ''
    Assert-True '上游健康指标已置为不可用' ($metrics -match 'eatc_gateway_upstream_health\{[^}]*\}\s+0') ''
}
finally {
    if ($proc -and -not $proc.HasExited) {
        Stop-Process -Id $proc.Id -Force -ErrorAction SilentlyContinue
        Write-Host ''
        Write-Host "已停止验证实例 PID=$($proc.Id)"
    }
}

# ------------------------------------------------------------ 汇总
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
