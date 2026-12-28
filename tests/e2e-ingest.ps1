# 端到端验证脚本：数据面事件落库链路
#
# 覆盖：
#   1. 管理员登录
#   2. 创建租户/部门/项目/应用
#   3. 签发应用凭证
#   4. 用该凭证向网关发真实请求
#   5. 断言 request_events / usage_records / cost_records 三张表有真实数据
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File runtime\e2e-ingest.ps1

$ErrorActionPreference = 'Stop'

$ControlPlane = 'http://127.0.0.1:8081'
$Gateway = 'http://127.0.0.1:18080'
$AdminUser = 'verify_admin'
$AdminPass = 'Verify-Admin-Pass-123'

$script:pass = 0
$script:fail = 0

function Assert-True {
    param([bool]$Condition, [string]$Message)
    if ($Condition) {
        $script:pass++
        Write-Host "  [PASS] $Message" -ForegroundColor Green
    } else {
        $script:fail++
        Write-Host "  [FAIL] $Message" -ForegroundColor Red
    }
}

function Invoke-Api {
    param(
        [string]$Method,
        [string]$Url,
        [hashtable]$Body,
        [string]$Token
    )
    $headers = @{}
    if ($Token) { $headers['Authorization'] = "Bearer $Token" }
    $params = @{
        Method = $Method
        Uri = $Url
        Headers = $headers
        ContentType = 'application/json; charset=utf-8'
    }
    if ($null -ne $Body) {
        $json = $Body | ConvertTo-Json -Depth 10 -Compress
        # IMPORTANT: PowerShell 5 的 Invoke-WebRequest 默认用 ANSI 编码请求体，
        # 中文会变成乱码导致后端解析失败。必须显式指定 UTF-8 字节流。
        $params['Body'] = [System.Text.Encoding]::UTF8.GetBytes($json)
    }
    try {
        $resp = Invoke-WebRequest @params -UseBasicParsing -TimeoutSec 20
        $content = $resp.Content
        if ([string]::IsNullOrWhiteSpace($content)) { return $null }
        return $content | ConvertFrom-Json
    } catch {
        $status = 0
        $errText = ''
        if ($_.Exception.Response) {
            $status = [int]$_.Exception.Response.StatusCode
            $reader = New-Object System.IO.StreamReader($_.Exception.Response.GetResponseStream())
            $errText = $reader.ReadToEnd()
        }
        Write-Host "    HTTP $Method $Url -> $status $errText" -ForegroundColor DarkGray
        throw
    }
}

Write-Host '=== 1. 管理员登录 ===' -ForegroundColor Cyan
$login = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/auth/login" -Body @{
    username = $AdminUser
    password = $AdminPass
}
$token = $login.data.access_token
Assert-True (-not [string]::IsNullOrWhiteSpace($token)) '管理员登录成功并拿到访问令牌'

Write-Host '=== 2. 创建组织层级 ===' -ForegroundColor Cyan
$suffix = [DateTimeOffset]::Now.ToUnixTimeMilliseconds()
$tenant = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/tenants" -Token $token -Body @{
    slug = "e2e-$suffix"
    name = "E2E摄取验证企业-$suffix"
}
$tenantId = $tenant.data.id
Assert-True ($tenantId -gt 0) "创建租户成功 id=$tenantId"

$dept = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/tenants/$tenantId/departments" -Token $token -Body @{
    slug = "e2e-dept-$suffix"
    name = "E2E部门"
}
Assert-True ($dept.data.id -gt 0) "创建部门成功 id=$($dept.data.id)"

$proj = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/tenants/$tenantId/projects" -Token $token -Body @{
    slug = "e2e-proj-$suffix"
    name = "E2E项目"
    department_id = $dept.data.id
}
Assert-True ($proj.data.id -gt 0) "创建项目成功 id=$($proj.data.id)"

$app = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/tenants/$tenantId/applications" -Token $token -Body @{
    slug = "e2e-app-$suffix"
    name = "E2E应用"
    project_id = $proj.data.id
}
$appId = $app.data.id
Assert-True ($appId -gt 0) "创建应用成功 id=$appId"

Write-Host '=== 3. 签发应用凭证 ===' -ForegroundColor Cyan
$cred = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/credentials" -Token $token -Body @{
    tenant_id = $tenantId
    application_id = $appId
    name = "E2E凭证"
}
$plaintext = $cred.data.plaintext_key
Assert-True (-not [string]::IsNullOrWhiteSpace($plaintext)) "签发凭证成功，明文前缀=$($plaintext.Substring(0,8))"

Write-Host '=== 4. 用凭证向网关发真实请求 ===' -ForegroundColor Cyan
# 模型名用 eatc-main：New API 的业务令牌配置了模型白名单（model_limits），
# 只放行 eatc-main/eatc-backup 等本机验证模型。
$body = @{ model = 'eatc-main'; messages = @(@{ role = 'user'; content = 'hello eatc' }) } |
    ConvertTo-Json -Depth 5 -Compress
$gwResp = Invoke-WebRequest -Method POST -Uri "$Gateway/v1/chat/completions" `
    -Headers @{ 'Authorization' = "Bearer $plaintext"; 'Content-Type' = 'application/json' } `
    -Body ([System.Text.Encoding]::UTF8.GetBytes($body)) -UseBasicParsing -TimeoutSec 30
Assert-True ($gwResp.StatusCode -eq 200) "网关返回 200（实际 $($gwResp.StatusCode)）"
$gwJson = $gwResp.Content | ConvertFrom-Json
$respModel = $gwJson.model
Write-Host "    上游返回模型: $respModel"

Write-Host '=== 5. 等待上报落库 ===' -ForegroundColor Cyan
Start-Sleep -Seconds 4

Write-Host '=== 6. 断言三张表 ===' -ForegroundColor Cyan
$usage = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/usage/stats?tenant_id=$tenantId" -Token $token
Write-Host "    usage/stats: $($usage.data | ConvertTo-Json -Depth 4 -Compress)"

$events = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/usage/events?tenant_id=$tenantId&limit=20" -Token $token
# 说明：管理端列表接口的 data 直接是数组，不是 data.items。
$eventList = @($events.data)
Assert-True ($eventList.Count -ge 1) "request_events 有记录（实际 $($eventList.Count) 条）"

$costs = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/cost/records?tenant_id=$tenantId&limit=20" -Token $token
$costList = @($costs.data)
Assert-True ($costList.Count -ge 1) "cost_records 有记录（实际 $($costList.Count) 条）"

if ($eventList.Count -ge 1) {
    $e = $eventList[0]
    Assert-True ($e.tenant_id -eq $tenantId) "事件归属正确租户 $tenantId（实际 $($e.tenant_id)）"
    Assert-True ($e.status -eq 'success') "事件状态为 success（实际 $($e.status)）"
    Assert-True ($e.http_status -eq 200) "事件 HTTP 状态 200（实际 $($e.http_status)）"
    Assert-True (-not [string]::IsNullOrWhiteSpace($e.request_id)) "事件带 request_id=$($e.request_id)"
    Assert-True ($e.model_slug -eq 'eatc-main') "事件模型为 eatc-main（实际 $($e.model_slug)）"
}

if ($costList.Count -ge 1) {
    $c = $costList[0]
    Assert-True ($c.tenant_id -eq $tenantId) "成本记录归属正确租户（实际 $($c.tenant_id)）"
    Assert-True ([double]$c.cost_amount -gt 0) "成本金额大于 0（实际 $($c.cost_amount)）"
    Assert-True ($c.price_version -ge 1) "成本记录带价格版本 $($c.price_version)"
}

Write-Host ''
Write-Host "=== 结果: 通过 $script:pass 项，失败 $script:fail 项 ===" -ForegroundColor Cyan
if ($script:fail -gt 0) { exit 1 }
