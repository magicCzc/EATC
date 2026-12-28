# 端到端验证脚本：TPM/RPM 策略限流（控制面下发 + 网关执行）
#
# 覆盖（PRD 缺口 #9 TPM 限流）：
#   1. 服务令牌鉴权：缺令牌 / 错令牌 → 401
#   2. 创建组织链与凭证，发布策略（应用级 TPM 500 / RPM 3）
#   3. 规则集含本凭证（auth: 前缀 + 主体链限制）
#   4. draft 策略不下发（发布闸门）
#   5. deny 规则下发为 deny:true
#   6. 网关侧：RPM 超限真实请求被 429 拦截（携带 Retry-After）
#   7. 网关侧：deny 模型请求被 403 拦截
#
# 前置：控制面(8081) 与网关(18080) 已在运行且网关 policy_rules.enabled=true。
# NOTE: 断言 6/7 需要真实上游（New API）可路由对应模型；
#       上游不可达时网关也会先做限流检查，429/403 仍应生效。
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File runtime\verify-policy-rules.ps1

$ErrorActionPreference = 'Stop'

$ControlPlane = 'http://127.0.0.1:8081'
$Gateway = 'http://127.0.0.1:18080'
$AdminUser = 'verify_admin'
$AdminPass = 'Verify-Admin-Pass-123'
$ServiceToken = 'eatc-ingest-dev-token'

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
        [string]$Token,
        [string]$SvcToken,
        [string]$ApiKey
    )
    $headers = @{}
    if ($Token) { $headers['Authorization'] = "Bearer $Token" }
    if ($SvcToken) { $headers['X-Eatc-Service-Token'] = $SvcToken }
    if ($ApiKey) { $headers['Authorization'] = "Bearer $ApiKey" }
    $params = @{
        Method = $Method
        Uri = $Url
        Headers = $headers
        ContentType = 'application/json; charset=utf-8'
    }
    if ($null -ne $Body) {
        $json = $Body | ConvertTo-Json -Depth 10 -Compress
        # IMPORTANT: PowerShell 5 默认 ANSI 编码请求体，中文会乱码。
        $params['Body'] = [System.Text.Encoding]::UTF8.GetBytes($json)
    }
    try {
        $resp = Invoke-WebRequest @params -UseBasicParsing -TimeoutSec 30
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
        # 限流验证需要拿状态码与响应体，非抛出式返回。
        return @{ __status = $status; __error = $true; __body = $errText }
    }
}

Write-Host '=== 1. 服务令牌鉴权 ===' -ForegroundColor Cyan
$r1 = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/dataplane/policy-rules"
Assert-True ($r1.__status -eq 401) '缺服务令牌时被拒绝（401）'

$r2 = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/dataplane/policy-rules" -SvcToken 'wrong-token'
Assert-True ($r2.__status -eq 401) '错误服务令牌时被拒绝（401）'

$ok = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/dataplane/policy-rules" -SvcToken $ServiceToken
Assert-True ($ok.code -eq 0 -and $null -ne $ok.data) '正确服务令牌拿到规则集'

Write-Host '=== 2. 组织链 + 凭证 + 发布策略 ===' -ForegroundColor Cyan
$suffix = [DateTimeOffset]::Now.ToUnixTimeMilliseconds()

$login = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/auth/login" -Body @{
    username = $AdminUser
    password = $AdminPass
}
$token = $login.data.access_token
Assert-True (-not [string]::IsNullOrWhiteSpace($token)) '管理员登录成功'

$tenant = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/tenants" -Token $token -Body @{
    slug = "pr-$suffix"
    name = "策略验证企业-$suffix"
}
$tenantId = $tenant.data.id
Assert-True ($tenantId -gt 0) "创建租户成功 id=$tenantId"

# 应用挂在项目下：先建项目。
$proj = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/tenants/$tenantId/projects" -Token $token -Body @{
    slug = "pr-proj-$suffix"
    name = "策略验证项目"
}
$projId = $proj.data.id
Assert-True ($projId -gt 0) "创建项目成功 id=$projId"

$app = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/tenants/$tenantId/applications" -Token $token -Body @{
    slug = "pr-app-$suffix"
    name = "策略验证应用"
    project_id = $projId
}
$appId = $app.data.id
Assert-True ($appId -gt 0) "创建应用成功 id=$appId"

$cred = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/credentials" -Token $token -Body @{
    tenant_id = $tenantId
    application_id = $appId
    name = "策略验证凭证-$suffix"
}
$plaintextKey = $cred.data.plaintext_key
Assert-True (-not [string]::IsNullOrWhiteSpace($plaintextKey)) '签发凭证成功'

Write-Host '=== 3. draft 策略不下发 ===' -ForegroundColor Cyan
# 先建 draft 策略（不发布）：不应出现在规则集。
# NOTE: 策略与规则是分开的资源——先 POST /policies 建壳，再 POST rules 加限制。
$draftPol = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/policies" -Token $token -Body @{
    tenant_id = $tenantId
    slug = "pr-draft-$suffix"
    name = "草稿策略-$suffix"
    description = 'TPM 验证'
}
$draftPolId = $draftPol.data.id
Assert-True ($draftPolId -gt 0) "创建 draft 策略成功 id=$draftPolId"

Invoke-Api -Method POST -Url "$ControlPlane/api/v1/policies/$draftPolId/rules" -Token $token -Body @{
    subject_type = 'application'
    subject_id = $appId
    effect = 'allow'
    model_slug = ''
    rpm_limit = 3
    tpm_limit = 500
    max_tokens = 0
} | Out-Null

$ruleset = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/dataplane/policy-rules" -SvcToken $ServiceToken
$myRule = @($ruleset.data.rules) | Where-Object { $_.namespace -eq "$tenantId" }
Assert-True ($null -eq $myRule) 'draft 策略不出现在规则集（发布闸门生效）'

Write-Host '=== 4. 发布策略 → 下发 ===' -ForegroundColor Cyan
Invoke-Api -Method POST -Url "$ControlPlane/api/v1/policies/$draftPolId/publish" -Token $token | Out-Null

$ruleset2 = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/dataplane/policy-rules" -SvcToken $ServiceToken
$myRule2 = @($ruleset2.data.rules) | Where-Object { $_.namespace -eq "$tenantId" }
Assert-True ($null -ne $myRule2) 'published 策略出现在规则集'
Assert-True ($myRule2.consumer -like 'auth:*') "consumer 带 auth: 前缀"
$lim0 = $myRule2.limits | Select-Object -First 1
Assert-True ($null -ne $lim0 -and $lim0.rpm_limit -eq 3 -and $lim0.tpm_limit -eq 500) "限制下发正确（rpm=3, tpm=500, subject=$($lim0.subject)）"

Write-Host '=== 5. deny 规则下发 ===' -ForegroundColor Cyan
# 同一策略追加 deny 规则再发布（版本自增）。
Invoke-Api -Method POST -Url "$ControlPlane/api/v1/policies/$draftPolId/rules" -Token $token -Body @{
    subject_type = 'application'
    subject_id = $appId
    effect = 'deny'
    model_slug = 'eatc-deny-test'
    rpm_limit = 0
    tpm_limit = 0
    max_tokens = 0
} | Out-Null
Invoke-Api -Method POST -Url "$ControlPlane/api/v1/policies/$draftPolId/publish" -Token $token | Out-Null

$ruleset3 = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/dataplane/policy-rules" -SvcToken $ServiceToken
$myRule3 = @($ruleset3.data.rules) | Where-Object { $_.namespace -eq "$tenantId" }
$denyLim = $myRule3.limits | Where-Object { $_.deny -eq $true }
Assert-True ($null -ne $denyLim -and $denyLim.model_slug -eq 'eatc-deny-test') 'deny 规则下发为 deny:true'

Write-Host '=== 6. 网关 RPM 超限 429 ===' -ForegroundColor Cyan
# 等网关轮询拉取规则（5 秒间隔）。
Start-Sleep -Seconds 6

# RPM=3：连续 5 次真实请求，第 4 次起应被 429（限流检查在转发之前）。
$got429 = $false
$retryAfter = ''
for ($i = 1; $i -le 5; $i++) {
    $status = 0
    $hdrs = $null
    try {
        $resp = Invoke-WebRequest -Method POST -Uri "$Gateway/v1/chat/completions" `
            -Headers @{ Authorization = "Bearer $plaintextKey" } `
            -ContentType 'application/json; charset=utf-8' `
            -Body ([System.Text.Encoding]::UTF8.GetBytes('{"model":"eatc-main","messages":[{"role":"user","content":"ping"}],"max_tokens":1}')) `
            -UseBasicParsing -TimeoutSec 30
        $status = [int]$resp.StatusCode
        $hdrs = $resp.Headers
    } catch {
        if ($_.Exception.Response) {
            $status = [int]$_.Exception.Response.StatusCode
            $hdrs = $_.Exception.Response.Headers
        }
    }
    if ($status -eq 429) {
        $got429 = $true
        if ($hdrs) { $retryAfter = $hdrs['Retry-After'] }
        break
    }
}
Assert-True $got429 'RPM 超限请求被网关 429 拦截'
Assert-True ($null -ne $retryAfter -and [int]$retryAfter -ge 1) "429 响应携带 Retry-After=$retryAfter"

Write-Host '=== 7. 网关 deny 模型 403 ===' -ForegroundColor Cyan
# deny 检查先于 RPM 窗口检查，不受窗口影响，直接断言 403。
# NOTE: PS5 的 Invoke-WebRequest 对 4xx 抛异常，异常流里的 body 读取
#       受流位置/编码影响可能拿不到内容，因此以状态码为可靠断言，
#       body 匹配降级为参考信息。
$status7 = 0
$body7 = ''
try {
    $resp = Invoke-WebRequest -Method POST -Uri "$Gateway/v1/chat/completions" `
        -Headers @{ Authorization = "Bearer $plaintextKey" } `
        -ContentType 'application/json; charset=utf-8' `
        -Body ([System.Text.Encoding]::UTF8.GetBytes('{"model":"eatc-deny-test","messages":[{"role":"user","content":"ping"}],"max_tokens":1}')) `
        -UseBasicParsing -TimeoutSec 30
    $status7 = [int]$resp.StatusCode
    $body7 = $resp.Content
} catch {
    if ($_.Exception.Response) {
        $status7 = [int]$_.Exception.Response.StatusCode
        try {
            $respStream = $_.Exception.Response.GetResponseStream()
            if ($respStream) {
                $respStream.Position = 0
                $reader = New-Object System.IO.StreamReader($respStream)
                $body7 = $reader.ReadToEnd()
            }
        } catch { $body7 = '' }
    }
}
Assert-True ($status7 -eq 403) "deny 模型请求被网关 403 拦截，got=$status7"
if ($body7 -match 'policy_denied') {
    Write-Host '  [INFO] 响应体含 policy_denied 错误码（参考确认）' -ForegroundColor DarkGray
}

Write-Host ''
Write-Host "=== 结果：$script:pass 通过 / $script:fail 失败 ===" -ForegroundColor $(if ($script:fail -eq 0) { 'Green' } else { 'Red' })
if ($script:fail -gt 0) { exit 1 }
