<#
.SYNOPSIS
    对账报表端到端验证（PRD 缺口 #14）。

.DESCRIPTION
    验证控制面对账接口的完整链路与红线约束：
      1. 未认证访问被拒（401）
      2. 空账单内容被拒（422）——「禁止自对账」红线
      3. 周期时间非法被拒（422）
      4. 导入外部 CSV 账单成功，返回解析条数
      5. 周期列表可查到该周期
      6. 周期详情含快照与差异统计
      7. 差异明细分页可查
      8. 本地账本为空时，比对结果标记为「上游有账单本地缺失」（local_missing）
      9. 同一周期重复导入不产生重复周期（唯一约束生效）

.NOTES
    前置条件：控制面运行在 127.0.0.1:8081，PostgreSQL 可用。
#>

$ErrorActionPreference = 'Stop'

# ---------------------------------------------------------------------------
# 常量
# ---------------------------------------------------------------------------

# ControlPlane 控制面基地址。
$ControlPlane = 'http://127.0.0.1:8081'
# AdminUser 平台管理员用户名。
$AdminUser = 'verify_admin'
# AdminPass 平台管理员密码。
$AdminPass = 'Verify-Admin-Pass-123'

# $script:Passed 已通过的断言数。
$script:Passed = 0
# $script:Failed 失败的断言列表。
$script:Failed = @()

# ---------------------------------------------------------------------------
# 断言辅助
# ---------------------------------------------------------------------------

function Assert-True {
    <#
    .SYNOPSIS
        断言条件为真，否则记录失败。
    .PARAMETER Condition
        断言条件。
    .PARAMETER Message
        断言描述。
    #>
    param(
        [Parameter(Mandatory = $true)][bool]$Condition,
        [Parameter(Mandatory = $true)][string]$Message
    )

    if ($Condition) {
        $script:Passed++
        Write-Host "  [PASS] $Message" -ForegroundColor Green
    }
    else {
        $script:Failed += $Message
        Write-Host "  [FAIL] $Message" -ForegroundColor Red
    }
}

function Invoke-Api {
    <#
    .SYNOPSIS
        调用控制面接口，返回响应体或带状态码的哈希。
    .DESCRIPTION
        4xx/5xx 不抛异常，而是把 __status / __error 一并返回，
        便于断言「被拒绝」这类场景。
    #>
    param(
        [Parameter(Mandatory = $true)][string]$Method,
        [Parameter(Mandatory = $true)][string]$Uri,
        [string]$Token = '',
        $Body = $null
    )

    $headers = @{}
    if ($Token) {
        $headers['Authorization'] = "Bearer $Token"
    }
    if ($null -ne $Body) {
        $headers['Content-Type'] = 'application/json; charset=utf-8'
    }

    try {
        if ($null -ne $Body) {
            $json = $Body | ConvertTo-Json -Depth 8 -Compress
            $resp = Invoke-WebRequest -Method $Method -Uri $Uri `
                -Headers $headers -Body $json -UseBasicParsing -TimeoutSec 30
        }
        else {
            $resp = Invoke-WebRequest -Method $Method -Uri $Uri `
                -Headers $headers -UseBasicParsing -TimeoutSec 30
        }
        $parsed = $resp.Content | ConvertFrom-Json
        return $parsed
    }
    catch {
        $status = 0
        $text = ''
        if ($_.Exception.Response) {
            $status = [int]$_.Exception.Response.StatusCode
            try {
                $stream = $_.Exception.Response.GetResponseStream()
                $stream.Position = 0
                $reader = New-Object System.IO.StreamReader($stream)
                $text = $reader.ReadToEnd()
            }
            catch {
                $text = ''
            }
        }
        $parsedBody = $null
        if ($text) {
            try {
                $parsedBody = $text | ConvertFrom-Json
            }
            catch {
                $parsedBody = $null
            }
        }
        return @{
            __status = $status
            __error  = $_.Exception.Message
            __body   = $parsedBody
        }
    }
}

# ---------------------------------------------------------------------------
# 0. 登录
# ---------------------------------------------------------------------------

Write-Host '=== 0. 登录获取令牌 ===' -ForegroundColor Cyan

$login = Invoke-Api -Method POST -Uri "$ControlPlane/api/v1/auth/login" `
    -Body @{ username = $AdminUser; password = $AdminPass }
$token = $login.data.access_token
Assert-True ([bool]$token) "管理员登录成功并拿到访问令牌"

# ---------------------------------------------------------------------------
# 1. 鉴权：未带令牌必须被拒
# ---------------------------------------------------------------------------

Write-Host '=== 1. 未认证访问被拒 ===' -ForegroundColor Cyan

$noAuth = Invoke-Api -Method GET -Uri "$ControlPlane/api/v1/reconciliation/periods"
Assert-True ($noAuth.__status -eq 401) "未带令牌查询对账周期返回 401，got=$($noAuth.__status)"

# ---------------------------------------------------------------------------
# 2. 红线：空账单内容必须被拒（禁止自对账）
# ---------------------------------------------------------------------------

Write-Host '=== 2. 空账单内容被拒（禁止自对账）===' -ForegroundColor Cyan

$emptyBill = Invoke-Api -Method POST -Uri "$ControlPlane/api/v1/reconciliation/bills" `
    -Token $token -Body @{
        period_start = '2026-12-01'
        period_end   = '2026-12-02'
        source_name  = '红线测试'
        bill_content = '   '
    }
Assert-True ($emptyBill.__status -eq 422) "空 bill_content 被 422 拒绝，got=$($emptyBill.__status)"

# ---------------------------------------------------------------------------
# 3. 周期时间非法被拒
# ---------------------------------------------------------------------------

Write-Host '=== 3. 非法周期时间被拒 ===' -ForegroundColor Cyan

$badTime = Invoke-Api -Method POST -Uri "$ControlPlane/api/v1/reconciliation/bills" `
    -Token $token -Body @{
        period_start = 'not-a-date'
        period_end   = '2026-12-02'
        source_name  = '非法时间测试'
        bill_content = "model,timestamp,input_tokens,output_tokens,amount`neatc-main,2026-12-01T10:00:00Z,10,5,100"
    }
Assert-True ($badTime.__status -eq 422) "非法 period_start 被 422 拒绝，got=$($badTime.__status)"

# ---------------------------------------------------------------------------
# 4. 导入外部账单成功
# ---------------------------------------------------------------------------

Write-Host '=== 4. 导入外部 CSV 账单 ===' -ForegroundColor Cyan

# 用带时间戳的周期避免与既有周期冲突。
$periodStart = '2026-11-01'
$periodEnd = '2026-12-01'
# 外部账单原文：两条记录，其中一条本地不存在（验证 local_missing）。
$csv = @(
    'model,request_id,timestamp,input_tokens,output_tokens,total_tokens,amount,currency'
    'eatc-main,up-req-0001,2026-11-10T10:00:00Z,100,50,150,1200,CNY'
    'eatc-main,up-req-0002,2026-11-11T10:00:00Z,200,80,280,2400,CNY'
    'eatc-main,up-req-0003,2026-11-12T10:00:00Z,300,120,420,3600,CNY'
) -join "`n"

$import = Invoke-Api -Method POST -Uri "$ControlPlane/api/v1/reconciliation/bills" `
    -Token $token -Body @{
        period_start = $periodStart
        period_end   = $periodEnd
        source_name  = 'mock-upstream-2026-11'
        trigger_type = 'manual'
        currency     = 'CNY'
        bill_format  = 'csv'
        bill_content = $csv
    }
Assert-True ($import.code -eq 0) "账单导入并对账成功，code=$($import.code)"
Assert-True ($import.data.parsed_count -eq 3) "解析账单条目数为 3，实际=$($import.data.parsed_count)"
Assert-True ($import.data.diff_count -ge 3) "差异明细条数 ≥3（本地账本无这些请求），实际=$($import.data.diff_count)"

$periodId = $import.data.period_id
Assert-True ([bool]$periodId) "返回对账周期 ID=$periodId"

# ---------------------------------------------------------------------------
# 5. 周期列表可查到
# ---------------------------------------------------------------------------

Write-Host '=== 5. 周期列表查询 ===' -ForegroundColor Cyan

$periods = Invoke-Api -Method GET -Uri "$ControlPlane/api/v1/reconciliation/periods?limit=10" `
    -Token $token
Assert-True ($periods.code -eq 0) "周期列表查询成功"
$found = @($periods.data | Where-Object { $_.id -eq $periodId })
Assert-True ($found.Count -eq 1) "周期列表包含刚导入的周期 ID=$periodId"
if ($found.Count -eq 1) {
    Assert-True ($found[0].status -eq 'completed') "周期状态为 completed，实际=$($found[0].status)"
    Assert-True ($found[0].upstream_count -eq 3) "周期上游条目数为 3，实际=$($found[0].upstream_count)"
}

# ---------------------------------------------------------------------------
# 6. 周期详情含快照与差异统计
# ---------------------------------------------------------------------------

Write-Host '=== 6. 周期详情 ===' -ForegroundColor Cyan

$detail = Invoke-Api -Method GET -Uri "$ControlPlane/api/v1/reconciliation/periods/$periodId" `
    -Token $token
Assert-True ($detail.code -eq 0) "周期详情查询成功"
Assert-True (@($detail.data.snapshots).Count -gt 0) "周期详情含模型快照"
Assert-True (@($detail.data.diff_stats).Count -gt 0) "周期详情含差异类型统计"

# ---------------------------------------------------------------------------
# 7. 差异明细分页
# ---------------------------------------------------------------------------

Write-Host '=== 7. 差异明细分页 ===' -ForegroundColor Cyan

$diffs = Invoke-Api -Method GET `
    -Uri "$ControlPlane/api/v1/reconciliation/periods/$periodId/diffs?page=1&page_size=10" `
    -Token $token
Assert-True ($diffs.code -eq 0) "差异明细分页查询成功"
Assert-True (@($diffs.data.items).Count -ge 3) "差异明细至少 3 条，实际=$(@($diffs.data.items).Count)"
Assert-True ($diffs.data.total -ge 3) "差异总数 ≥3，实际=$($diffs.data.total)"
Assert-True (@($diffs.data.items | Where-Object { $_.diff_type -eq 'local_missing' }).Count -ge 3) `
    "存在 local_missing 类型差异（上游有账单、本地账本无此请求）"

# 差异类型筛选生效性检查。
$filtered = Invoke-Api -Method GET `
    -Uri "$ControlPlane/api/v1/reconciliation/periods/$periodId/diffs?diff_type=upstream_missing" `
    -Token $token
Assert-True (@($filtered.data.items).Count -eq 0) `
    "筛选 upstream_missing 无结果（本地无记录则不应出现该类型），实际=$(@($filtered.data.items).Count)"

# ---------------------------------------------------------------------------
# 8. 重复导入不产生重复周期
# ---------------------------------------------------------------------------

Write-Host '=== 8. 重复导入幂等 ===' -ForegroundColor Cyan

$reimport = Invoke-Api -Method POST -Uri "$ControlPlane/api/v1/reconciliation/bills" `
    -Token $token -Body @{
        period_start = $periodStart
        period_end   = $periodEnd
        source_name  = 'mock-upstream-2026-11'
        trigger_type = 'manual'
        currency     = 'CNY'
        bill_format  = 'csv'
        bill_content = $csv
    }
Assert-True ($reimport.code -eq 0) "重复导入同一账单成功（覆盖而非报错）"
Assert-True ($reimport.data.period_id -eq $periodId) `
    "重复导入复用同一周期 ID（唯一约束生效），expected=$periodId actual=$($reimport.data.period_id)"

$after = Invoke-Api -Method GET -Uri "$ControlPlane/api/v1/reconciliation/periods?limit=50" `
    -Token $token
$dupCount = @($after.data | Where-Object {
    $_.id -eq $periodId -and $_.source_name -eq 'mock-upstream-2026-11'
}).Count
Assert-True ($dupCount -eq 1) "该周期在列表中只出现 1 次，实际=$dupCount"

# ---------------------------------------------------------------------------
# 汇总
# ---------------------------------------------------------------------------

Write-Host ''
Write-Host '========================================' -ForegroundColor Cyan
Write-Host "通过: $($script:Passed)  失败: $($script:Failed.Count)" -ForegroundColor Cyan
if ($script:Failed.Count -gt 0) {
    Write-Host '失败明细：' -ForegroundColor Red
    $script:Failed | ForEach-Object { Write-Host "  - $_" -ForegroundColor Red }
    exit 1
}
Write-Host '全部断言通过' -ForegroundColor Green
exit 0
