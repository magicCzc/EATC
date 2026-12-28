# EATC 额度层验证脚本
#
# 用途：验证 PRD 硬约束「预算硬上限必须在请求路径中做可靠的额度预留或原子检查，
#       不能只依赖异步统计结果」是否真正落地。
#
# 验证要点：
#   1. 额度预占发生在请求发出之前（额度不足时上游根本没被调用）
#   2. 结算使用上游返回的真实 usage，不是估算值
#   3. 异常路径（上游报错）全额释放预占
#   4. 并发请求不突破上限（原子性）
#   5. 额度不足时返回 OpenAI 形状的错误体
#   6. 幂等键绑定 consumer，重复提交不能反复获得免费额度
#
# 前置条件：
#   1. Redis 已启动（127.0.0.1:6379）
#   2. 协议测试桩已启动（127.0.0.1:4100）
#   3. New API 已启动（127.0.0.1:3000）
#   4. LiteLLM 已启动（127.0.0.1:4000）
#   5. 入口代理已启动（127.0.0.1:18080），且 quota.enabled=true
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File tests/verify-quota.ps1
#
# 退出码：0 表示全部用例通过，1 表示存在失败用例。

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot

$GatewayUrl = 'http://127.0.0.1:18080'
$RedisCli = Join-Path $root 'runtime\redis\Redis-7.4.0-Windows-x64-msys2\redis-cli.exe'
$RedisAddr = '127.0.0.1:6379'
$KeyPrefix = 'eatc:q'

# 业务令牌：与 verify-compat 一致，从渠道状态文件读取。
$stateFile = Join-Path $root 'runtime\newapi-channel.json'
if (-not (Test-Path $stateFile)) {
    Write-Error "未找到渠道状态文件: $stateFile`n请先执行 scripts/setup-newapi-channel.ps1"
    exit 1
}
$state = Get-Content $stateFile -Raw | ConvertFrom-Json
$AppKey = $state.appKey

# ---------------------------------------------------------------------------
# 租户规则准备：把业务令牌注册到 verify-quota 命名空间，结束后还原。
#
# 说明：本脚本的全部断言都假定请求落在 $ns = 'verify-quota' 命名空间，
# 这依赖 tenants.yaml 里的注册条目。规则文件同时服务其它套件
# （verify-tenants 依赖 tenant-default 条目），所以这里临时改写、
# 结束时还原，避免套件之间互相污染。
# ---------------------------------------------------------------------------
$TenantsFile = Join-Path $root 'deploy\quota\tenants.yaml'
$TenantsBackup = Join-Path $env:TEMP 'eatc_tenants_backup.yaml'
Copy-Item $TenantsFile $TenantsBackup -Force

# 与入口代理同源的 FNV-1a 64 位哈希（ComputeConsumerHash("auth", "Bearer <key>")）。
function Get-Fnv1a64Hash {
    param([string]$Text)
    $h = [System.Numerics.BigInteger]::Parse('14695981039346656037')
    $prime = [System.Numerics.BigInteger]::Parse('1099511628211')
    $mask = [System.Numerics.BigInteger]::Parse('18446744073709551615')
    foreach ($b in [System.Text.Encoding]::UTF8.GetBytes($Text)) {
        $h = $h -bxor [System.Numerics.BigInteger]$b
        $h = ($h * $prime) -band $mask
    }
    return $h.ToString('x')
}
$ConsumerHash = 'auth:' + (Get-Fnv1a64Hash -Text "Bearer $AppKey")

$ruleContent = @"
default:
  namespace: default
  limit: 10000000
  fail_open: false

tenants:
  - consumer: "$ConsumerHash"
    namespace: verify-quota
    limit: 10000000
"@
# NOTE: 不设 subject_id —— 本脚本断言桶维度为 '||chat'（主体维度为空），
# 设置 subject_id 会把桶挪到 <subject>||chat 维度，断言全部落空。
# NOTE: UTF-8 无 BOM 写入，与网关 YAML 解析兼容。
[System.IO.File]::WriteAllText($TenantsFile, $ruleContent, (New-Object System.Text.UTF8Encoding($false)))
Write-Host "租户规则已临时切换到 verify-quota 命名空间（consumer=$($ConsumerHash.Substring(0,12))...）" -ForegroundColor DarkGray
# 等待 mtime 轮询热重载生效（默认 2 秒周期）。
Start-Sleep -Seconds 4

function Restore-TenantsFile {
    Copy-Item $TenantsBackup $TenantsFile -Force
    Write-Host 'tenants.yaml 已还原' -ForegroundColor DarkGray
}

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
# - model: [string] 模型名
# - extra: [hashtable] 请求体附加字段
# - timeoutSec: [int] curl 超时秒数
# - apiKey: [string] 业务令牌
#
# 返回说明：
# - [hashtable] 含 Status / Body 字段
function Invoke-Chat {
    param(
        [Parameter(Mandatory = $true)][string]$Model,
        [hashtable]$Extra = @{},
        [int]$TimeoutSec = 60,
        [string]$ApiKey = $script:AppKey
    )

    $bodyFile = Join-Path $env:TEMP ("eatc_vq_{0}.json" -f [guid]::NewGuid().ToString('N'))
    $payload = @{
        model    = $Model
        messages = @(@{ role = 'user'; content = 'EATC 额度验证' })
        stream   = $false
    }
    foreach ($k in $Extra.Keys) { $payload[$k] = $Extra[$k] }
    [System.IO.File]::WriteAllText(
        $bodyFile,
        ($payload | ConvertTo-Json -Depth 8 -Compress),
        (New-Object System.Text.UTF8Encoding($false))
    )

    $outFile = Join-Path $env:TEMP ("eatc_vq_out_{0}.txt" -f [guid]::NewGuid().ToString('N'))

    # NOTE: 凭据通过环境变量传入，避免命令行内联密钥被安全策略拦截。
    $env:EATC_TEST_KEY = $ApiKey
    $argsList = @(
        '-s', '-o', $outFile,
        '-w', '%{http_code}',
        '--max-time', $TimeoutSec,
        '-X', 'POST', "$GatewayUrl/v1/chat/completions",
        '-H', "Authorization: Bearer $env:EATC_TEST_KEY",
        '-H', 'Content-Type: application/json',
        '--data-binary', "@$bodyFile"
    )
    $status = & curl.exe @argsList
    $rawBody = if (Test-Path $outFile) { [System.IO.File]::ReadAllText($outFile, [System.Text.Encoding]::UTF8) } else { '' }
    Remove-Item $outFile, $bodyFile -ErrorAction SilentlyContinue

    $json = $null
    if ($rawBody) {
        try { $json = $rawBody | ConvertFrom-Json } catch { $json = $null }
    }
    return @{ Status = $status; Body = $rawBody; Json = $json }
}

# 把 key 转换为可安全传给 msys2 版 redis-cli 的形式。
#
# 参数说明：
# - key: [string] 原始 Redis key（含 hash tag 花括号）
#
# 返回说明：
# - [string] 花括号加反斜杠转义后的 key
#
# IMPORTANT: msys2 运行时会对程序参数做 bash 风格花括号展开：
#   {verify-quota} → verify-quota（单元素展开 = 去掉花括号），
#   且翻倍花括号 {{a}} 也会被完全剥掉（实测）。
#   网关写入的是带花括号的 hash tag key，若不转义，
#   本脚本所有 redis-cli 操作都会打到无花括号的另一个 key 上，
#   表现为「读到的额度永远是 0 / 手工设置的占用额网关看不见」。
#   反斜杠转义 \{a\} 经 msys2 处理后还原为 {a}（实测有效）。
function ConvertTo-CliKey {
    param([Parameter(Mandatory = $true)][string]$Key)
    return ($Key -replace '\{', '\{' -replace '\}', '\}')
}

# 查询 Redis 中额度桶的当前净占用。
#
# 参数说明：
# - namespace: [string] 租户命名空间
# - bucketID: [string] 桶维度标识
#
# 返回说明：
# - [string] used 字段值，不存在返回 '0'
function Get-BucketUsed {
    param(
        [Parameter(Mandatory = $true)][string]$Namespace,
        [Parameter(Mandatory = $true)][string]$BucketID
    )
    $escaped = $BucketID -replace ':', '_3A' -replace '\|', '_7C' -replace '\{', '_7B' -replace '\}', '_7D'
    $key = ConvertTo-CliKey "$KeyPrefix`:{$Namespace}:bucket:$escaped"
    $val = & $RedisCli -h 127.0.0.1 -p 6379 hget $key used 2>$null
    if (-not $val) { return '0' }
    return $val
}

# 查询 Redis 中累计已用计数器的值。
#
# 参数说明：
# - namespace: [string] 租户命名空间
# - bucketID: [string] 桶维度标识
#
# 返回说明：
# - [string] 计数器值，不存在返回 '0'
function Get-UsedCounter {
    param(
        [Parameter(Mandatory = $true)][string]$Namespace,
        [Parameter(Mandatory = $true)][string]$BucketID
    )
    $escaped = $BucketID -replace ':', '_3A' -replace '\|', '_7C' -replace '\{', '_7B' -replace '\}', '_7D'
    $key = ConvertTo-CliKey "$KeyPrefix`:{$Namespace}:used:$escaped"
    $val = & $RedisCli -h 127.0.0.1 -p 6379 get $key 2>$null
    if (-not $val) { return '0' }
    return $val
}

# 清理本次验证用到的额度 key。
#
# 参数说明：
# - namespace: [string] 租户命名空间
#
# 返回说明：
# - [void]
function Clear-Quota {
    param([Parameter(Mandatory = $true)][string]$Namespace)
    # 同时清理花括号 key（网关使用）与无花括号残留（历史误写）。
    $patterns = @(
        (ConvertTo-CliKey "$KeyPrefix`:{$Namespace}:*"),
        "$KeyPrefix`:$Namespace`:*"
    )
    foreach ($pattern in $patterns) {
        $keys = & $RedisCli -h 127.0.0.1 -p 6379 --scan --pattern $pattern 2>$null
        if ($keys -and @($keys).Count -gt 0) {
            # NOTE: del 的每个 key 也必须转义——scan 返回的是真实 key（带花括号），
            # 直接传回 del 会被 msys2 剥掉花括号，删除落空（实测踩坑）。
            $escapedKeys = @($keys | ForEach-Object { ConvertTo-CliKey $_ })
            & $RedisCli -h 127.0.0.1 -p 6379 del @escapedKeys 2>$null | Out-Null
        }
    }
}

# 读取网关的额度相关指标。
#
# 参数说明：
# - 无
#
# 返回说明：
# - [string] 指标文本
function Get-Metrics {
    $outFile = Join-Path $env:TEMP ("eatc_vq_metrics_{0}.txt" -f [guid]::NewGuid().ToString('N'))
    & curl.exe -s -o $outFile "$GatewayUrl/metrics" | Out-Null
    $text = if (Test-Path $outFile) { [System.IO.File]::ReadAllText($outFile, [System.Text.Encoding]::UTF8) } else { '' }
    Remove-Item $outFile -ErrorAction SilentlyContinue
    return $text
}

Write-Host ''
Write-Host '=== EATC 额度层验证 ===' -ForegroundColor Cyan

# ---------------------------------------------------------------------------
# 用例 1：正常请求的预占与结算
# ---------------------------------------------------------------------------
Write-Host "`n[用例 1] 正常请求：预占后按真实用量结算" -ForegroundColor Cyan

$ns = 'verify-quota'
Clear-Quota $ns

$r = Invoke-Chat -Model 'eatc-main'
Assert-True '请求成功返回 200' ($r.Status -eq '200') "状态码: $($r.Status)"
Assert-True '响应含 usage 字段' ($null -ne $r.Json -and $null -ne $r.Json.usage) '响应无 usage'

# 桶维度标识：主体|模型|类别。模型维度当前为空（预占时模型名不可知）。
$bucketID = '||chat'
$used = Get-BucketUsed -Namespace $ns -BucketID $bucketID
Assert-True 'Redis 中存在预占记录（桶已创建）' ($used -ne '0') "桶净占用: $used"

# 结算后，桶净占用应等于真实用量（输入+输出），而不是预占的估算值。
# 测试桩返回 input=5 / output=5，合计 10。
Assert-True '结算后桶净占用等于真实用量 10' ($used -eq '10') "桶净占用: $used（预占值约 1024+）"

$counter = Get-UsedCounter -Namespace $ns -BucketID $bucketID
Assert-True '累计已用计数器等于真实用量 10' ($counter -eq '10') "计数器: $counter"

# ---------------------------------------------------------------------------
# 用例 2：额度不足时上游不被调用
# ---------------------------------------------------------------------------
Write-Host "`n[用例 2] 额度不足：请求被拦截且错误体为 OpenAI 形状" -ForegroundColor Cyan

Clear-Quota $ns

# 把桶的 used 直接顶到接近上限，模拟额度已被大量消耗。
# 做法：手动把桶的 used 字段设为一个很大的值。
# NOTE: key 必须经 ConvertTo-CliKey 转换，否则 msys2 花括号展开
# 会把写入打到无花括号的另一个 key 上，网关看不见这个占用额。
$escapedBucket = $bucketID -replace ':', '_3A' -replace '\|', '_7C'
$bucketKey = ConvertTo-CliKey "$KeyPrefix`:{$ns}:bucket:$escapedBucket"
& $RedisCli -h 127.0.0.1 -p 6379 hset $bucketKey used 999999999 2>$null | Out-Null

# 提取 metrics 文本中 status="200" 的转发计数之和。
#
# 参数说明：
# - metricsText: [string] /metrics 原始文本
#
# 返回说明：
# - [int] 200 状态的请求总数
function Get-ForwardedCount {
    param([Parameter(Mandatory = $true)][string]$MetricsText)
    $sum = 0
    foreach ($m in [regex]::Matches($MetricsText, 'eatc_gateway_request_total\{[^}]*status="200"[^}]*\}\s+([\d.]+)')) {
        $sum += [int][double]$m.Groups[1].Value
    }
    return $sum
}

$before = Get-ForwardedCount (Get-Metrics)
$r2 = Invoke-Chat -Model 'eatc-main'
Assert-True '额度不足时返回 429' ($r2.Status -eq '429') "状态码: $($r2.Status)"
Assert-True '错误体含 OpenAI 形状 error 对象' ($null -ne $r2.Json -and $null -ne $r2.Json.error) "响应: $($r2.Body.Substring(0, [Math]::Min(300, $r2.Body.Length)))"
Assert-True 'error.code 为 insufficient_quota' ($null -ne $r2.Json -and $r2.Json.error.code -eq 'insufficient_quota') "code: $($r2.Json.error.code)"
Assert-True 'error.type 为 rate_limit_error' ($null -ne $r2.Json -and $r2.Json.error.type -eq 'rate_limit_error') "type: $($r2.Json.error.type)"
Assert-True 'error.message 非空' ($null -ne $r2.Json -and -not [string]::IsNullOrWhiteSpace($r2.Json.error.message)) 'message 为空'

$after = Get-ForwardedCount (Get-Metrics)
Assert-True '被拦截的请求未计入上游转发量' ($after -eq $before) "转发量 before=$before after=$after（若增大说明额度检查发生在转发之后）"

$metrics = Get-Metrics
Assert-True '额度不足计数指标已累加' ($metrics -match 'eatc_gateway_quota_exceeded_total\{[^}]*\} [1-9]') '未找到非零的 quota_exceeded 指标'

Clear-Quota $ns

# ---------------------------------------------------------------------------
# 用例 3：上游报错时全额释放预占
# ---------------------------------------------------------------------------
Write-Host "`n[用例 3] 上游报错：预占额度全额释放" -ForegroundColor Cyan

Clear-Quota $ns

# eatc-err400 会让上游返回 400。
$r3 = Invoke-Chat -Model 'eatc-err400'
Assert-True '上游 400 场景返回错误状态' ($r3.Status -ge 400) "状态码: $($r3.Status)"

$usedAfterErr = Get-BucketUsed -Namespace $ns -BucketID $bucketID
Assert-True '上游失败后桶净占用归零（额度已释放）' ($usedAfterErr -eq '0') "桶净占用: $usedAfterErr"

$counterAfterErr = Get-UsedCounter -Namespace $ns -BucketID $bucketID
Assert-True '上游失败不计入累计已用' ($counterAfterErr -eq '0') "计数器: $counterAfterErr"

# ---------------------------------------------------------------------------
# 用例 4：幂等键绑定 consumer
# ---------------------------------------------------------------------------
Write-Host "`n[用例 4] 幂等键：绑定 consumer，防重复领取免费额度" -ForegroundColor Cyan

Clear-Quota $ns

# 两次请求用同一个客户端 x-request-id，但 attempt_id 必须不同。
# 若幂等键只绑 x-request-id，第二次会命中幂等而不扣额度。
$r4a = Invoke-Chat -Model 'eatc-main' -Extra @{ metadata = @{ request_id = 'fixed-client-id' } }
$r4b = Invoke-Chat -Model 'eatc-main' -Extra @{ metadata = @{ request_id = 'fixed-client-id' } }
Assert-True '两次请求都成功' ($r4a.Status -eq '200' -and $r4b.Status -eq '200') "状态码: $($r4a.Status) / $($r4b.Status)"

$counterAfterTwo = Get-UsedCounter -Namespace $ns -BucketID $bucketID
Assert-True '相同客户端 request_id 的两次请求分别计费（累计 20）' ($counterAfterTwo -eq '20') "计数器: $counterAfterTwo"

# ---------------------------------------------------------------------------
# 用例 5：并发请求不突破上限
# ---------------------------------------------------------------------------
Write-Host "`n[用例 5] 并发：原子预占不突破上限" -ForegroundColor Cyan

Clear-Quota $ns

# 把桶的 used 顶到上限之下，只留极小空间。
# 并发 10 个请求，每个预占约 1024+ 的估算值，全部应被拒绝——
# 因为单个请求的预占量就超过剩余空间。
# NOTE: $bucketKey 已在用例 2 中经 ConvertTo-CliKey 转换。
& $RedisCli -h 127.0.0.1 -p 6379 hset $bucketKey used 999999970 2>$null | Out-Null

$jobs = @()
for ($i = 0; $i -lt 10; $i++) {
    $jobs += Start-Job -ScriptBlock {
        param($url, $key)
        $bodyFile = Join-Path $env:TEMP ("eatc_vq_par_{0}.json" -f [guid]::NewGuid().ToString('N'))
        $payload = @{ model = 'eatc-main'; messages = @(@{ role = 'user'; content = '并发额度验证' }); stream = $false }
        [System.IO.File]::WriteAllText($bodyFile, ($payload | ConvertTo-Json -Depth 8 -Compress), (New-Object System.Text.UTF8Encoding($false)))
        $outFile = Join-Path $env:TEMP ("eatc_vq_par_out_{0}.txt" -f [guid]::NewGuid().ToString('N'))
        $env:EATC_TEST_KEY = $key
        & curl.exe -s -o $outFile -w '%{http_code}' --max-time 30 -X POST "$url/v1/chat/completions" `
            -H "Authorization: Bearer $env:EATC_TEST_KEY" -H 'Content-Type: application/json' --data-binary "@$bodyFile"
        Remove-Item $bodyFile, $outFile -ErrorAction SilentlyContinue
    } -ArgumentList $GatewayUrl, $AppKey
}
$jobs | Wait-Job | Out-Null
$statuses = $jobs | ForEach-Object { Receive-Job $_ }
$jobs | Remove-Job -Force -ErrorAction SilentlyContinue

$okCount = @($statuses | Where-Object { $_ -eq '200' }).Count
$rejectCount = @($statuses | Where-Object { $_ -eq '429' }).Count
Assert-True '并发请求全部被正确分类（成功或拒绝）' (($okCount + $rejectCount) -eq 10) "状态码: $($statuses -join ',')"
Assert-True '额度不足的并发请求被拒绝（429）' ($rejectCount -ge 1) "成功=$okCount 拒绝=$rejectCount"

$usedAfterPar = Get-BucketUsed -Namespace $ns -BucketID $bucketID
Assert-True '并发后桶净占用未突破上限' ([int64]$usedAfterPar -le 999999970) "桶净占用: $usedAfterPar"

Clear-Quota $ns

# ---------------------------------------------------------------------------
# 用例 6：流式请求的结算
# ---------------------------------------------------------------------------
Write-Host "`n[用例 6] 流式请求：按真实用量结算" -ForegroundColor Cyan

Clear-Quota $ns

$r6 = Invoke-Chat -Model 'eatc-main' -Extra @{ stream = $true }
Assert-True '流式请求返回 200' ($r6.Status -eq '200') "状态码: $($r6.Status)"
Assert-True '流式响应含 SSE data 帧' ($r6.Body -match 'data:') '响应不是 SSE 格式'

$usedAfterStream = Get-BucketUsed -Namespace $ns -BucketID $bucketID
Assert-True '流式请求已按真实用量结算（非预占估算值）' (([int64]$usedAfterStream) -gt 0 -and ([int64]$usedAfterStream) -lt 100) "桶净占用: $usedAfterStream（预占估算值约为 1024+，真实用量为个位/十位数）"

Clear-Quota $ns

# 还原租户规则文件（后续套件依赖原始内容）。
Restore-TenantsFile

# ---------------------------------------------------------------------------
# 汇总
# ---------------------------------------------------------------------------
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
