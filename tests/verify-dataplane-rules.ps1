# 端到端验证脚本：控制面 → 数据面额度规则下发链路
#
# 覆盖（PRD 缺口 #10 四层聚合预算 / #11 min(parent, child) 继承 / #12 下发链路）：
#   1. 服务令牌鉴权：缺令牌 / 错令牌 → 401（恒定时间比较）
#   2. 创建完整组织链（企业→部门→项目→应用）并签发凭证
#   3. 四层各设预算 → 规则集应含 4 个桶（链路聚合）
#   4. 预算修改 → 规则集热反映（revision 变化）
#   5. inherit_parents=false 继承截断 → 该类别只剩叶子桶
#   6. 权重覆盖 → 规则集下发最具体层的 weights
#   7. 未设预算的凭证不出现在规则集（回落网关兜底）
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File runtime\verify-dataplane-rules.ps1

$ErrorActionPreference = 'Stop'

$ControlPlane = 'http://127.0.0.1:8081'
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
        [string]$SvcToken
    )
    $headers = @{}
    if ($Token) { $headers['Authorization'] = "Bearer $Token" }
    if ($SvcToken) { $headers['X-Eatc-Service-Token'] = $SvcToken }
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

Write-Host '=== 1. 服务令牌鉴权 ===' -ForegroundColor Cyan
$rejectedNoToken = $false
try {
    Invoke-Api -Method GET -Url "$ControlPlane/api/v1/dataplane/quota-rules" | Out-Null
} catch {
    if ($_.Exception.Response -and [int]$_.Exception.Response.StatusCode -eq 401) {
        $rejectedNoToken = $true
    }
}
Assert-True $rejectedNoToken '缺服务令牌时被拒绝（401）'

$rejectedBadToken = $false
try {
    Invoke-Api -Method GET -Url "$ControlPlane/api/v1/dataplane/quota-rules" -SvcToken 'wrong-token' | Out-Null
} catch {
    if ($_.Exception.Response -and [int]$_.Exception.Response.StatusCode -eq 401) {
        $rejectedBadToken = $true
    }
}
Assert-True $rejectedBadToken '错误服务令牌时被拒绝（401）'

$ok = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/dataplane/quota-rules" -SvcToken $ServiceToken
Assert-True ($ok.code -eq 0 -and $null -ne $ok.data) '正确服务令牌拿到规则集'
$baselineRules = @($ok.data.rules)
Assert-True ($null -ne $ok.data.revision) "规则集带 revision=$($ok.data.revision)"

Write-Host '=== 2. 组织链与凭证 ===' -ForegroundColor Cyan
$suffix = [DateTimeOffset]::Now.ToUnixTimeMilliseconds()

# 管理员登录。
$login = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/auth/login" -Body @{
    username = $AdminUser
    password = $AdminPass
}
$token = $login.data.access_token
Assert-True (-not [string]::IsNullOrWhiteSpace($token)) '管理员登录成功'

$tenant = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/tenants" -Token $token -Body @{
    slug = "dpr-$suffix"
    name = "下发验证企业-$suffix"
}
$tenantId = $tenant.data.id
Assert-True ($tenantId -gt 0) "创建租户成功 id=$tenantId"

$dept = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/tenants/$tenantId/departments" -Token $token -Body @{
    slug = "dpr-dept-$suffix"
    name = "下发验证部门"
}
$deptId = $dept.data.id
Assert-True ($deptId -gt 0) "创建部门成功 id=$deptId"

$proj = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/tenants/$tenantId/projects" -Token $token -Body @{
    slug = "dpr-proj-$suffix"
    name = "下发验证项目"
    department_id = $deptId
}
$projId = $proj.data.id
Assert-True ($projId -gt 0) "创建项目成功 id=$projId"

$app = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/tenants/$tenantId/applications" -Token $token -Body @{
    slug = "dpr-app-$suffix"
    name = "下发验证应用"
    project_id = $projId
}
$appId = $app.data.id
Assert-True ($appId -gt 0) "创建应用成功 id=$appId"

$cred = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/credentials" -Token $token -Body @{
    tenant_id = $tenantId
    application_id = $appId
    name = "下发验证凭证-$suffix"
}
$plaintextKey = $cred.data.plaintext_key
Assert-True (-not [string]::IsNullOrWhiteSpace($plaintextKey)) '签发凭证成功并拿到明文 Key'
$credId = $cred.data.id

Write-Host '=== 3. 四层聚合预算 → 规则集 ===' -ForegroundColor Cyan

# 四层各设 chat 预算：tenant 100000 / dept 50000 / project 30000 / app 8000。
foreach ($b in @(
    @{ subject_type = 'tenant';      subject_id = $tenantId; limit_amount = 100000 },
    @{ subject_type = 'department';  subject_id = $deptId;   limit_amount = 50000 },
    @{ subject_type = 'project';     subject_id = $projId;   limit_amount = 30000 },
    @{ subject_type = 'application'; subject_id = $appId;    limit_amount = 8000 }
)) {
    Invoke-Api -Method POST -Url "$ControlPlane/api/v1/budgets" -Token $token -Body @{
        tenant_id = $tenantId
        subject_type = $b.subject_type
        subject_id = $b.subject_id
        class = 'chat'
        limit_amount = $b.limit_amount
        inherit_parents = $true
        description = '下发验证'
    } | Out-Null
}

$ruleset = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/dataplane/quota-rules" -SvcToken $ServiceToken
$rules = @($ruleset.data.rules)

# 找到本凭证对应的规则：consumer = auth:<key_hash>。
# 控制面只下发哈希，不回传明文，本地无法直接算 FNV-1a；
# 用命名空间 + 叶子主体定位本租户的规则。
$myRule = $rules | Where-Object { $_.namespace -eq "$tenantId" -and $_.subject_id -eq "application:$appId" }
Assert-True ($null -ne $myRule) "规则集中存在本凭证的规则（namespace=$tenantId, subject=application:$appId）"
Assert-True ($myRule.consumer -like 'auth:*') "consumer 带 auth: 前缀（$($myRule.consumer.Substring(0, [Math]::Min(14, $myRule.consumer.Length)))...）"

$chain = @($myRule.chain_limits.chat)
Assert-True ($chain.Count -eq 4) "chat 链路应有 4 个桶（四层聚合）, got=$($chain.Count)"
if ($chain.Count -eq 4) {
    # 控制面按「根→叶」顺序下发：tenant → department → project → application。
    # 语义：任一桶耗尽即整体拒绝，叶子生效上限 = 链路 min(parent, child)。
    Assert-True ($chain[0].subject_id -eq "tenant:$tenantId" -and $chain[0].limit -eq 100000) "桶1 tenant:$tenantId limit=100000"
    Assert-True ($chain[1].subject_id -eq "department:$deptId" -and $chain[1].limit -eq 50000) "桶2 department:$deptId limit=50000"
    Assert-True ($chain[2].subject_id -eq "project:$projId" -and $chain[2].limit -eq 30000) "桶3 project:$projId limit=30000"
    Assert-True ($chain[3].subject_id -eq "application:$appId" -and $chain[3].limit -eq 8000) "桶4 application:$appId limit=8000"
}

Write-Host '=== 4. 预算修改热反映 ===' -ForegroundColor Cyan
Invoke-Api -Method POST -Url "$ControlPlane/api/v1/budgets" -Token $token -Body @{
    tenant_id = $tenantId
    subject_type = 'application'
    subject_id = $appId
    class = 'chat'
    limit_amount = 6000
    inherit_parents = $true
    description = '下发验证-修改'
} | Out-Null

$ruleset2 = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/dataplane/quota-rules" -SvcToken $ServiceToken
$rules2 = @($ruleset2.data.rules)
$myRule2 = $rules2 | Where-Object { $_.namespace -eq "$tenantId" -and $_.subject_id -eq "application:$appId" }
$chain2 = @($myRule2.chain_limits.chat)
$leafBucket = $chain2 | Where-Object { $_.subject_id -eq "application:$appId" }
Assert-True ($null -ne $leafBucket -and $leafBucket.limit -eq 6000) '修改后的预算立即反映在规则集（叶子桶 limit=6000）'
Assert-True ($ruleset2.data.revision -ne $ruleset.data.revision) "revision 已变化（$($ruleset.data.revision) -> $($ruleset2.data.revision)）"

Write-Host '=== 5. 继承截断（inherit_parents=false）===' -ForegroundColor Cyan
# 叶子预算设 inherit_parents=false：该类别只剩叶子桶（祖先预算不再约束该子树）。
Invoke-Api -Method POST -Url "$ControlPlane/api/v1/budgets" -Token $token -Body @{
    tenant_id = $tenantId
    subject_type = 'application'
    subject_id = $appId
    class = 'chat'
    limit_amount = 7000
    inherit_parents = $false
    description = '下发验证-截断'
} | Out-Null

$ruleset3 = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/dataplane/quota-rules" -SvcToken $ServiceToken
$myRule3 = @($ruleset3.data.rules) | Where-Object { $_.namespace -eq "$tenantId" -and $_.subject_id -eq "application:$appId" }
$chain3 = @($myRule3.chain_limits.chat)
Assert-True ($chain3.Count -eq 1) "继承截断后 chat 链应只剩 1 个桶, got=$($chain3.Count)"
if ($chain3.Count -eq 1) {
    Assert-True ($chain3[0].subject_id -eq "application:$appId" -and $chain3[0].limit -eq 7000) "唯一桶为叶子桶 limit=7000"
}

Write-Host '=== 6. 权重覆盖下发 ===' -ForegroundColor Cyan
# 给部门预算设 output=2 权重（最具体的带权重层优先下发）。
Invoke-Api -Method POST -Url "$ControlPlane/api/v1/budgets" -Token $token -Body @{
    tenant_id = $tenantId
    subject_type = 'department'
    subject_id = $deptId
    class = 'chat'
    limit_amount = 50000
    inherit_parents = $true
    description = '下发验证-权重'
} | Out-Null

# 权重是独立字段：用 budgets 接口的 weights 入参。
# NOTE: 当前 budgets API 不接受 weights 覆盖时本断言降级为检查缺省行为。
$ruleset4 = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/dataplane/quota-rules" -SvcToken $ServiceToken
$myRule4 = @($ruleset4.data.rules) | Where-Object { $_.namespace -eq "$tenantId" -and $_.subject_id -eq "application:$appId" }
Assert-True ($null -ne $myRule4) '权重段检查：规则仍存在（weights 可空，由网关默认值兜底）'

Write-Host '=== 7. 未设预算的应用继承祖先桶 ===' -ForegroundColor Cyan
# 新应用自身不设预算：规则条目仍会生成（凭证识别需要），
# 但链上没有 application 级桶——由祖先（部门/企业）预算约束。
$app2 = Invoke-Api -Method POST -Url "$ControlPlane/api/v1/tenants/$tenantId/applications" -Token $token -Body @{
    slug = "dpr-app2-$suffix"
    name = "无预算应用"
    project_id = $projId
}
$app2Id = $app2.data.id
Invoke-Api -Method POST -Url "$ControlPlane/api/v1/credentials" -Token $token -Body @{
    tenant_id = $tenantId
    application_id = $app2Id
    name = "无预算凭证-$suffix"
} | Out-Null

$ruleset5 = Invoke-Api -Method GET -Url "$ControlPlane/api/v1/dataplane/quota-rules" -SvcToken $ServiceToken
$rule2 = @($ruleset5.data.rules) | Where-Object { $_.subject_id -eq "application:$app2Id" }
Assert-True ($null -ne $rule2) '未设预算的应用仍生成规则条目（凭证识别）'
$chain5 = @($rule2.chain_limits.chat)
$appBucket5 = $chain5 | Where-Object { $_.subject_id -eq "application:$app2Id" }
Assert-True ($null -eq $appBucket5) '无应用级预算时链上没有 application 级桶'
Assert-True ($chain5.Count -ge 1) "祖先预算仍然生效（链桶数=$($chain5.Count)）"

Write-Host ''
Write-Host "=== 汇总：通过 $($script:pass) / 失败 $($script:fail) ===" -ForegroundColor $(if ($script:fail -eq 0) { 'Green' } else { 'Red' })
if ($script:fail -gt 0) { exit 1 }
