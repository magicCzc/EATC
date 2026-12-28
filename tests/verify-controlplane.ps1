# 控制面验证脚本（组织层级 CRUD + 迁移 + 基础设施）
#
# 用途：
#   端到端验证控制面骨架是否可用：
#   迁移执行 → 服务启动 → 企业/部门/项目/应用四级创建 → 链路查询 → 约束冲突。
#
# 前置条件：
#   - PostgreSQL 已启动（scripts/start-postgres.ps1）
#   - 控制面可执行文件已构建
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File tests/verify-controlplane.ps1
#   powershell -ExecutionPolicy Bypass -File tests/verify-controlplane.ps1 -KeepRunning

param(
    # KeepRunning 为 true 时验证完成后不停止控制面进程。
    [switch]$KeepRunning,
    # Listen 为控制面监听地址。
    [string]$Listen = '127.0.0.1:8081'
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$base = "http://$Listen"

# psql 路径：PostgreSQL 必须在纯 ASCII 路径下运行（Windows ANSI 参数限制）。
# 运行时目录由 scripts/start-postgres.ps1 统一管理。
$psql = Join-Path $env:USERPROFILE '.cache\EATC\postgres\pgsql\bin\psql.exe'
if (-not (Test-Path $psql)) {
    Write-Host "未找到 psql: $psql" -ForegroundColor Red
    Write-Host '请先执行: powershell -ExecutionPolicy Bypass -File scripts/start-postgres.ps1'
    exit 1
}

# 断言计数。
$script:Passed = 0
$script:Failed = 0

function Assert-True {
    param(
        # 说明：Condition 用 [object] 而非 [bool]——
        #   响应体缺失时表达式结果是 $null，
        #   强转 bool 会抛参数绑定异常，把「断言失败」变成「脚本崩在断言上」。
        [Parameter(Mandatory = $true)][AllowNull()]$Condition,
        [Parameter(Mandatory = $true)][string]$Message
    )
    if ($Condition) {
        $script:Passed++
        Write-Host "  [通过] $Message" -ForegroundColor Green
    }
    else {
        $script:Failed++
        Write-Host "  [失败] $Message" -ForegroundColor Red
    }
}

function Assert-Equal {
    param(
        [Parameter(Mandatory = $true)][AllowNull()]$Actual,
        [Parameter(Mandatory = $true)][AllowNull()]$Expected,
        [Parameter(Mandatory = $true)][string]$Message
    )
    # 说明：AllowNull 允许 Actual 为 null，
    # 否则参数绑定会先抛异常，把「断言失败」变成「脚本崩在断言上」。
    if ($null -ne $Actual -and $null -ne $Expected -and $Actual -eq $Expected) {
        $script:Passed++
        Write-Host "  [通过] $Message" -ForegroundColor Green
    }
    else {
        $script:Failed++
        Write-Host "  [失败] $Message (期望=$Expected 实际=$Actual)" -ForegroundColor Red
    }
}

# 调用管理端 API，返回解析后的响应对象。
#
# 参数说明：
#   - Method: [string] HTTP 方法
#   - Path:   [string] 请求路径
#   - Body:   [any]    请求体，null 表示不带
#   - Token:  [string] 访问令牌，不带时该参数为空
#
# 说明：
#   刻意不用 Invoke-WebRequest —— PowerShell 5.1 在非 2xx 响应时会
#   提前消费并丢弃响应体，导致错误响应的 code 字段读不到。
#   这里直接用 .NET HttpWebRequest，成功与失败两条路径都能拿到完整 body。
function Invoke-Api {
    param(
        [Parameter(Mandatory = $true)][string]$Method,
        [Parameter(Mandatory = $true)][string]$Path,
        $Body = $null,
        [string]$Token = ''
    )
    $url = "$base$Path"
    $req = [System.Net.HttpWebRequest]::Create($url)
    $req.Method = $Method
    $req.Timeout = 20000
    $req.ReadWriteTimeout = 20000
    $req.Headers.Add('X-Request-Id', 'req_verify_controlplane')

    # 管理端接口需要认证令牌（未带令牌返回 401）。
    if ($Token) {
        $req.Headers.Add('Authorization', "Bearer $Token")
    }

    if ($null -ne $Body) {
        $payload = [System.Text.Encoding]::UTF8.GetBytes(
            ($Body | ConvertTo-Json -Depth 6))
        $req.ContentType = 'application/json'
        $req.ContentLength = $payload.Length
        $stream = $req.GetRequestStream()
        $stream.Write($payload, 0, $payload.Length)
        $stream.Close()
    }

    $status = 0
    $text = ''
    try {
        $resp = $req.GetResponse()
        $status = [int]$resp.StatusCode
        $reader = New-Object System.IO.StreamReader($resp.GetResponseStream())
        $text = $reader.ReadToEnd()
        $reader.Close()
        $resp.Close()
    }
    catch [System.Net.WebException] {
        # 4xx/5xx 走异常路径，body 在 Exception.Response 里。
        $resp = $_.Exception.Response
        if ($resp) {
            $status = [int]$resp.StatusCode
            $reader = New-Object System.IO.StreamReader($resp.GetResponseStream())
            $text = $reader.ReadToEnd()
            $reader.Close()
            $resp.Close()
        }
    }

    $json = $null
    if ($text) {
        try { $json = $text | ConvertFrom-Json } catch { $json = $null }
    }
    return [pscustomobject]@{ Status = $status; Json = $json; Raw = $text }
}

Write-Host '=== 用例 1：迁移执行 ==='

# 构建控制面可执行文件。
$binDir = Join-Path $root 'runtime\bin'
New-Item -ItemType Directory -Force -Path $binDir | Out-Null
$exe = Join-Path $binDir 'controlplane.exe'
Push-Location (Join-Path $root 'controlplane')
& go build -o $exe ./cmd/controlplane
$buildExit = $LASTEXITCODE
Pop-Location
Assert-Equal $buildExit 0 '控制面可执行文件构建成功'

# 检查数据库连通性（未启动则明确报错，不静默跳过）。
$pgCheck = & $psql -h 127.0.0.1 -p 5432 -U eatc -d eatc -tAc 'SELECT 1' 2>&1 | Out-String
if ($LASTEXITCODE -ne 0) {
    Write-Host "数据库不可用: $pgCheck" -ForegroundColor Red
    Write-Host '请先执行: powershell -ExecutionPolicy Bypass -File scripts/start-postgres.ps1'
    exit 1
}
Assert-Equal $pgCheck.Trim() '1' 'PostgreSQL 连接正常'

# 首次迁移。
$migOut = & $exe -config (Join-Path $root 'controlplane\configs\controlplane.yaml') migrate 2>&1 | Out-String
$migExit = $LASTEXITCODE
Assert-Equal $migExit 0 '迁移执行成功'
Assert-True ($migOut -match '数据库迁移完成') '迁移输出包含完成标识'

# 迁移幂等：重复执行不报错，且不重复应用。
$migOut2 = & $exe -config (Join-Path $root 'controlplane\configs\controlplane.yaml') migrate 2>&1 | Out-String
Assert-Equal $LASTEXITCODE 0 '迁移重复执行成功（幂等）'
Assert-True ($migOut2 -match 'applied=0') '迁移重复执行应用数为 0'

# 迁移状态查询。
$statusOut = & $exe -config (Join-Path $root 'controlplane\configs\controlplane.yaml') migrate-status 2>&1 | Out-String
Assert-Equal $LASTEXITCODE 0 '迁移状态查询成功'
Assert-True ($statusOut -match '已执行') '迁移状态显示已执行'
Assert-True ($statusOut -match 'org_core') '迁移状态包含 org_core'

# 校验关键表已建立。
$tableCheck = & $psql `
    -h 127.0.0.1 -p 5432 -U eatc -d eatc -tAc `
    "SELECT count(*) FROM information_schema.tables WHERE table_schema='public' AND table_name IN ('tenants','departments','projects','applications','api_credentials','users','roles','permissions','role_permissions','memberships','audit_logs','providers','models','model_deployments','policies','policy_rules','budgets','request_events','usage_records','model_prices','cost_records','alerts','component_instances','component_credentials','config_revisions','config_deployments','config_change_logs','schema_migrations')" 2>&1 | Out-String
Assert-Equal $tableCheck.Trim() '28' '28 张业务表全部建立'

Write-Host ''
Write-Host '=== 用例 2：服务启动与基础设施 ==='

# 启动控制面。
$logFile = Join-Path $root 'runtime\controlplane.log'
if (Test-Path $logFile) { Remove-Item $logFile -Force }
$proc = Start-Process -FilePath $exe `
    -ArgumentList @('-config', (Join-Path $root 'controlplane\configs\controlplane.yaml'), 'serve') `
    -RedirectStandardOutput $logFile `
    -RedirectStandardError (Join-Path $root 'runtime\controlplane.err.log') `
    -PassThru -WindowStyle Hidden

# 等待就绪。
$ready = $false
for ($i = 0; $i -lt 40; $i++) {
    Start-Sleep -Milliseconds 500
    try {
        $h = Invoke-WebRequest -Uri "$base/healthz" -TimeoutSec 3 -UseBasicParsing
        if ($h.StatusCode -eq 200) { $ready = $true; break }
    }
    catch { }
}
Assert-True $ready '控制面服务启动并响应 /healthz'

if (-not $ready) {
    Write-Host '服务未启动，日志:' -ForegroundColor Red
    if (Test-Path $logFile) { Get-Content $logFile -Tail 30 }
    if (Test-Path (Join-Path $root 'runtime\controlplane.err.log')) {
        Get-Content (Join-Path $root 'runtime\controlplane.err.log') -Tail 30
    }
    Stop-Process -Id $proc.Id -Force -ErrorAction SilentlyContinue
    exit 1
}

$health = Invoke-Api -Method GET -Path '/healthz'
Assert-Equal $health.Status 200 '/healthz 返回 200'
Assert-Equal $health.Json.code 0 '/healthz 使用统一返回结构 code=0'
Assert-True ($null -ne $health.Json.request_id) '/healthz 响应含 request_id'

$readyResp = Invoke-Api -Method GET -Path '/readyz'
Assert-Equal $readyResp.Status 200 '/readyz 返回 200（数据库可达）'

$metrics = Invoke-WebRequest -Uri "$base/metrics" -TimeoutSec 10 -UseBasicParsing
Assert-Equal $metrics.StatusCode 200 '/metrics 返回 200'
Assert-True ($metrics.Content -match 'eatc_controlplane_request_total') '/metrics 暴露请求计数指标'
Assert-True ($metrics.Content -match 'eatc_controlplane_db_up') '/metrics 暴露数据库连通性指标'

$notFound = Invoke-Api -Method GET -Path '/api/v1/unknown-endpoint'
Assert-Equal $notFound.Status 404 '未匹配接口返回 404'
Assert-Equal $notFound.Json.code 40400 '未匹配接口返回统一错误码 40400'

Write-Host ''
Write-Host '=== 用例 2.5：管理员初始化与登录 ==='

# 首次使用时库里没有用户，先用离线子命令创建平台管理员。
# 说明：bootstrap-admin 会先跑一次迁移，保证内置角色 platform_admin 存在。
# -reset-password 让脚本可重复执行（重跑时重置密码，保证登录凭据一致）。
$adminUser = 'verify_admin'
$adminPass = 'Verify-Admin-Pass-123'
$env:EATC_BOOTSTRAP_PASSWORD = $adminPass
$bootOut = & $exe -config (Join-Path $root 'controlplane\configs\controlplane.yaml') `
    bootstrap-admin -username $adminUser -reset-password 2>&1 | Out-String
$bootExit = $LASTEXITCODE
Assert-Equal $bootExit 0 '平台管理员初始化成功'

# 登录换取访问令牌。
$loginResp = Invoke-Api -Method POST -Path '/api/v1/auth/login' -Body @{
    username = $adminUser
    password = $adminPass
}
Assert-Equal $loginResp.Status 200 '管理员登录成功'
Assert-Equal $loginResp.Json.code 0 '登录返回统一结构 code=0'
$token = $loginResp.Json.data.access_token
Assert-True (-not [string]::IsNullOrEmpty($token)) '登录响应包含访问令牌'
Assert-Equal $loginResp.Json.data.token_type 'Bearer' '令牌类型为 Bearer'
Assert-True ($loginResp.Json.data.expires_in -gt 0) '登录响应包含令牌有效期'
Assert-True ($loginResp.Json.data.permissions -contains 'org:tenant:write') '管理员持有 org:tenant:write 权限'

# 未带令牌访问管理接口应返回 401。
$noAuth = Invoke-Api -Method GET -Path '/api/v1/tenants'
Assert-Equal $noAuth.Status 401 '未带令牌访问管理接口返回 401'
Assert-Equal $noAuth.Json.code 40100 '未认证返回统一错误码 40100'

# 带令牌可访问当前用户信息。
$meResp = Invoke-Api -Method GET -Path '/api/v1/auth/me' -Token $token
Assert-Equal $meResp.Status 200 '带令牌访问 /auth/me 返回 200'
Assert-Equal $meResp.Json.data.user.username $adminUser '当前用户信息正确'
Assert-True ($meResp.Json.data.is_platform_admin) '管理员被识别为平台管理员'

Write-Host ''
Write-Host '=== 用例 3：组织层级四级创建 ==='

# 用例 3.1：创建企业。
$suffix = [DateTimeOffset]::UtcNow.ToUnixTimeSeconds()
$tenantResp = Invoke-Api -Method POST -Path '/api/v1/tenants' -Token $token -Body @{
    slug = "verify-tenant-$suffix"
    name = '验证企业'
    description = '控制面验证脚本创建'
}
Assert-Equal $tenantResp.Status 200 '创建企业成功'
Assert-Equal $tenantResp.Json.data.status 'active' '企业默认状态为 active'
$tenantId = $tenantResp.Json.data.id
Assert-True ($tenantId -gt 0) '企业返回自增主键'

# 用例 3.2：slug 重复应返回 409。
$dupTenant = Invoke-Api -Method POST -Path '/api/v1/tenants' -Token $token -Body @{
    slug = "verify-tenant-$suffix"
    name = '重复企业'
}
Assert-Equal $dupTenant.Status 409 '企业 slug 重复返回 409'
Assert-Equal $dupTenant.Json.code 40900 'slug 重复返回统一错误码 40900'

# 用例 3.3：参数缺失应返回 422。
$badTenant = Invoke-Api -Method POST -Path '/api/v1/tenants' -Token $token -Body @{ name = '缺 slug' }
Assert-Equal $badTenant.Status 422 '缺少 slug 返回 422'
Assert-Equal $badTenant.Json.code 42200 '参数错误返回统一错误码 42200'

# 用例 3.4：创建根部门。
$rootDep = Invoke-Api -Method POST -Path "/api/v1/tenants/$tenantId/departments" -Token $token -Body @{
    slug = 'verify-dept-root'
    name = '验证根部门'
}
Assert-Equal $rootDep.Status 200 '创建根部门成功'
Assert-Equal $rootDep.Json.data.depth 1 '根部门深度为 1'
$rootDepId = $rootDep.Json.data.id
Assert-True ($rootDep.Json.data.path -match "/$rootDepId/$") '根部门物化路径形如 /<id>/'

# 用例 3.5：创建子部门，验证物化路径拼接。
$childDep = Invoke-Api -Method POST -Path "/api/v1/tenants/$tenantId/departments" -Token $token -Body @{
    slug = 'verify-dept-child'
    name = '验证子部门'
    parent_id = $rootDepId
}
Assert-Equal $childDep.Status 200 '创建子部门成功'
Assert-Equal $childDep.Json.data.depth 2 '子部门深度为 2'
$childDepId = $childDep.Json.data.id
Assert-True ($childDep.Json.data.path -match "/$rootDepId/$childDepId/") '子部门物化路径包含父级 ID'

# 用例 3.6：创建项目。
$project = Invoke-Api -Method POST -Path "/api/v1/tenants/$tenantId/projects" -Token $token -Body @{
    slug = 'verify-project'
    name = '验证项目'
    department_id = $childDepId
    description = '控制面验证脚本创建'
}
Assert-Equal $project.Status 200 '创建项目成功'
$projectId = $project.Json.data.id
Assert-Equal $project.Json.data.department_id $childDepId '项目归属部门正确'

# 用例 3.7：创建应用。
$app = Invoke-Api -Method POST -Path "/api/v1/tenants/$tenantId/applications" -Token $token -Body @{
    slug = 'verify-app'
    name = '验证应用'
    project_id = $projectId
    description = '控制面验证脚本创建'
}
Assert-Equal $app.Status 200 '创建应用成功'
$appId = $app.Json.data.id
Assert-Equal $app.Json.data.project_id $projectId '应用归属项目正确'

# 用例 3.8：应用必须挂项目（project_id 必填）。
$badApp = Invoke-Api -Method POST -Path "/api/v1/tenants/$tenantId/applications" -Token $token -Body @{
    slug = 'verify-app-bad'
    name = '缺项目应用'
}
Assert-Equal $badApp.Status 422 '应用缺 project_id 返回 422'

Write-Host ''
Write-Host '=== 用例 4：列表与主体链路 ==='

$tenants = Invoke-Api -Method GET -Path '/api/v1/tenants' -Token $token
Assert-Equal $tenants.Status 200 '企业列表查询成功'
Assert-True ($tenants.Json.data.Count -ge 1) '企业列表至少包含一条'

$deps = Invoke-Api -Method GET -Path "/api/v1/tenants/$tenantId/departments" -Token $token
Assert-Equal $deps.Status 200 '部门列表查询成功'
Assert-Equal $deps.Json.data.Count 2 '该企业下有 2 个部门'

$projects = Invoke-Api -Method GET -Path "/api/v1/tenants/$tenantId/projects" -Token $token
Assert-Equal $projects.Status 200 '项目列表查询成功'
Assert-Equal $projects.Json.data.Count 1 '该企业下有 1 个项目'

$apps = Invoke-Api -Method GET -Path "/api/v1/tenants/$tenantId/applications" -Token $token
Assert-Equal $apps.Status 200 '应用列表查询成功'
Assert-Equal $apps.Json.data.Count 1 '该企业下有 1 个应用'

# 主体链路：应用 → 部门（根+子，共 2 级）→ 项目 → 企业。
# 说明：验证用的部门是两级嵌套，所以链路是 5 段而不是 4 段。
$chain = Invoke-Api -Method GET -Path "/api/v1/subjects/application/$appId/chain" -Token $token
Assert-Equal $chain.Status 200 '应用主体链路查询成功'
Assert-Equal $chain.Json.data.Count 5 '应用链路包含 5 段（企业→部门×2→项目→应用）'
Assert-Equal $chain.Json.data[0].type 'tenant' '链路首层为企业'
Assert-Equal $chain.Json.data[1].type 'department' '链路第二层为根部门'
Assert-Equal $chain.Json.data[2].type 'department' '链路第三层为子部门'
Assert-Equal $chain.Json.data[3].type 'project' '链路第四层为项目'
Assert-Equal $chain.Json.data[4].type 'application' '链路末层为应用'

# 主体链路：项目 → 部门（2 级）→ 企业。
$projectChain = Invoke-Api -Method GET -Path "/api/v1/subjects/project/$projectId/chain" -Token $token
Assert-Equal $projectChain.Status 200 '项目主体链路查询成功'
Assert-Equal $projectChain.Json.data.Count 4 '项目链路包含 4 段（企业→部门×2→项目）'
Assert-Equal $projectChain.Json.data[0].type 'tenant' '项目链路首层为企业'
Assert-Equal $projectChain.Json.data[3].type 'project' '项目链路末层为项目'

# 主体链路：部门 → 企业。
$depChain = Invoke-Api -Method GET -Path "/api/v1/subjects/department/$childDepId/chain" -Token $token
Assert-Equal $depChain.Status 200 '部门主体链路查询成功'
Assert-Equal $depChain.Json.data.Count 3 '部门链路包含 3 段（企业→部门×2）'

# 主体链路：企业自身。
$tenantChain = Invoke-Api -Method GET -Path "/api/v1/subjects/tenant/$tenantId/chain" -Token $token
Assert-Equal $tenantChain.Status 200 '企业主体链路查询成功'
Assert-Equal $tenantChain.Json.data.Count 1 '企业链路只有 1 层'

# 不存在的应用应返回 404。
$missing = Invoke-Api -Method GET -Path "/api/v1/subjects/application/999999999/chain" -Token $token
Assert-Equal $missing.Status 404 '不存在的主体返回 404'
Assert-Equal $missing.Json.code 40400 '不存在的主体返回统一错误码 40400'

# 非法主体类型是参数错误，应返回 422 而非 500。
$badType = Invoke-Api -Method GET -Path "/api/v1/subjects/unknown_type/$tenantId/chain" -Token $token
Assert-Equal $badType.Status 422 '非法主体类型返回 422'
Assert-Equal $badType.Json.code 42200 '非法主体类型返回统一错误码 42200'

Write-Host ''
Write-Host '=== 用例 4.5：RBAC 越权与租户边界 ==='

# 准备第二个企业，用于验证租户隔离。
$tenantBResp = Invoke-Api -Method POST -Path '/api/v1/tenants' -Token $token -Body @{
    slug = "verify-tenant-b-$suffix"
    name = '验证企业B'
}
Assert-Equal $tenantBResp.Status 200 '创建企业B成功'
$tenantBId = $tenantBResp.Json.data.id

# 创建一个只读用户（tenant_viewer 角色），并绑到企业B。
# 说明：租户内角色必须用 -tenant 指定企业短名。
$viewerUser = "verify_viewer_$suffix"
$viewerPass = 'Verify-Viewer-Pass-123'
$env:EATC_BOOTSTRAP_PASSWORD = $viewerPass
$viewerBoot = & $exe -config (Join-Path $root 'controlplane\configs\controlplane.yaml') `
    bootstrap-admin -username $viewerUser -role tenant_viewer `
    -tenant "verify-tenant-b-$suffix" -reset-password 2>&1 | Out-String
Assert-Equal $LASTEXITCODE 0 '只读测试用户初始化成功'

# 只读用户登录（自动归属其唯一所属租户）。
$viewerLogin = Invoke-Api -Method POST -Path '/api/v1/auth/login' -Body @{
    username = $viewerUser
    password = $viewerPass
}
Assert-Equal $viewerLogin.Status 200 '只读用户登录成功'
$viewerToken = $viewerLogin.Json.data.access_token
Assert-Equal $viewerLogin.Json.data.tenant_id $tenantBId '只读用户租户上下文为企业B'
Assert-True ($viewerLogin.Json.data.permissions -contains 'org:tenant:read') '只读用户持有查看权限'
Assert-True (-not ($viewerLogin.Json.data.permissions -contains 'org:tenant:write')) '只读用户不含创建企业权限'

# 只读用户创建企业 → 403。
$viewerCreate = Invoke-Api -Method POST -Path '/api/v1/tenants' -Token $viewerToken -Body @{
    slug = "verify-denied-$suffix"
    name = '越权创建'
}
Assert-Equal $viewerCreate.Status 403 '只读用户创建企业被拒绝（403）'
Assert-Equal $viewerCreate.Json.code 40300 '越权返回统一错误码 40300'

# 只读用户读本租户部门列表 → 200。
$viewerOk = Invoke-Api -Method GET -Path "/api/v1/tenants/$tenantBId/departments" -Token $viewerToken
Assert-Equal $viewerOk.Status 200 '只读用户读本租户数据成功'

# 只读用户读其他租户 → 403（租户边界）。
$viewerCross = Invoke-Api -Method GET -Path "/api/v1/tenants/$tenantId/departments" -Token $viewerToken
Assert-Equal $viewerCross.Status 403 '只读用户跨租户访问被拒绝（403）'
Assert-Equal $viewerCross.Json.code 40300 '跨租户返回统一错误码 40300'

# 平台管理员跨租户访问 → 200。
$adminCross = Invoke-Api -Method GET -Path "/api/v1/tenants/$tenantBId/departments" -Token $token
Assert-Equal $adminCross.Status 200 '平台管理员可跨租户访问'

# 伪造令牌 → 401。
$forged = Invoke-Api -Method GET -Path '/api/v1/auth/me' -Token 'not.a.real.token'
Assert-Equal $forged.Status 401 '伪造令牌被拒绝（401）'
Assert-Equal $forged.Json.code 40100 '伪造令牌返回统一错误码 40100'

# 刷新令牌换新令牌 → 200。
$refreshResp = Invoke-Api -Method POST -Path '/api/v1/auth/refresh' -Body @{
    refresh_token = $loginResp.Json.data.refresh_token
}
Assert-Equal $refreshResp.Status 200 '刷新令牌换取新令牌成功'
Assert-True (-not [string]::IsNullOrEmpty($refreshResp.Json.data.access_token)) '刷新响应包含新的访问令牌'

# 访问令牌不能当刷新令牌用（令牌类型混淆防护）。
$typeConfuse = Invoke-Api -Method POST -Path '/api/v1/auth/refresh' -Body @{
    refresh_token = $token
}
Assert-Equal $typeConfuse.Status 401 '访问令牌不能当刷新令牌使用'

# 密码错误 → 401（不区分用户不存在与密码错误）。
$badPass = Invoke-Api -Method POST -Path '/api/v1/auth/login' -Body @{
    username = $adminUser
    password = 'definitely-wrong-password'
}
Assert-Equal $badPass.Status 401 '密码错误返回 401'
Assert-Equal $badPass.Json.code 40100 '密码错误返回统一错误码 40100'

Write-Host ''
Write-Host '=== 用例 6：管理端查询 API（前端控制台数据源） ==='

# 用例 6.1：概览指标。
$overview = Invoke-Api -Method GET -Path '/api/v1/overview' -Token $token
Assert-Equal $overview.Status 200 '概览指标查询成功'
Assert-True ($null -ne $overview.Json.data.tenant_count) '概览返回企业计数'
Assert-True ($null -ne $overview.Json.data.request_count_24h) '概览返回 24 小时请求数'
Assert-True ($null -ne $overview.Json.data.token_count_24h) '概览返回 24 小时 Token 总量'
Assert-True ($null -ne $overview.Json.data.cost_amount_24h) '概览返回 24 小时成本'
Assert-True ($overview.Json.data.policy_count -ge 0) '概览返回策略计数'

# 用例 6.2：用量统计（按天/按小时两种粒度）。
$usageDay = Invoke-Api -Method GET -Path '/api/v1/usage/stats?interval=day' -Token $token
Assert-Equal $usageDay.Status 200 '用量统计（按天）查询成功'
Assert-True ($null -ne $usageDay.Json.data.summary) '用量统计返回汇总数组'
Assert-True ($null -ne $usageDay.Json.data.total_requests) '用量统计返回总请求数'

$usageHour = Invoke-Api -Method GET -Path '/api/v1/usage/stats?interval=hour' -Token $token
Assert-Equal $usageHour.Status 200 '用量统计（按小时）查询成功'

# 用例 6.3：非法时间参数 → 422。
$usageBad = Invoke-Api -Method GET -Path '/api/v1/usage/stats?from=not-a-date' -Token $token
Assert-Equal $usageBad.Status 422 '非法时间参数返回 422'

# 用例 6.4：调用事件与成本明细。
$events = Invoke-Api -Method GET -Path '/api/v1/usage/events?limit=10' -Token $token
Assert-Equal $events.Status 200 '调用事件查询成功'

$costs = Invoke-Api -Method GET -Path '/api/v1/cost/records?limit=10' -Token $token
Assert-Equal $costs.Status 200 '成本明细查询成功'

# 用例 6.5：模型资源查询。
$providers = Invoke-Api -Method GET -Path '/api/v1/providers' -Token $token
Assert-Equal $providers.Status 200 '供应商列表查询成功'

$models = Invoke-Api -Method GET -Path '/api/v1/models' -Token $token
Assert-Equal $models.Status 200 '模型列表查询成功'

$deploys = Invoke-Api -Method GET -Path '/api/v1/models/0/deployments' -Token $token
Assert-Equal $deploys.Status 200 '模型部署列表查询成功'

# 用例 6.6：策略全生命周期（创建 → 加规则 → 发布 → 查规则）。
$policyResp = Invoke-Api -Method POST -Path '/api/v1/policies' -Token $token -Body @{
    slug = "verify-policy-$suffix"
    name = 'Verify Policy'
    description = 'controlplane verify script'
    tenant_id = $tenantId
}
Assert-Equal $policyResp.Status 200 '创建策略成功'
Assert-Equal $policyResp.Json.data.status 'draft' '新策略初始状态为 draft'
$policyId = $policyResp.Json.data.id

$ruleResp = Invoke-Api -Method POST -Path "/api/v1/policies/$policyId/rules" -Token $token -Body @{
    subject_type = 'tenant'
    subject_id = $tenantId
    effect = 'allow'
    rpm_limit = 120
    tpm_limit = 30000
}
Assert-Equal $ruleResp.Status 200 '创建策略规则成功'
Assert-Equal $ruleResp.Json.data.rpm_limit 120 '策略规则保存 RPM 上限'

$rulesResp = Invoke-Api -Method GET -Path "/api/v1/policies/$policyId/rules" -Token $token
Assert-Equal $rulesResp.Status 200 '策略规则列表查询成功'
Assert-Equal $rulesResp.Json.data.Count 1 '策略下有 1 条规则'

$publishResp = Invoke-Api -Method POST -Path "/api/v1/policies/$policyId/publish" -Token $token
Assert-Equal $publishResp.Status 200 '发布策略成功'
Assert-Equal $publishResp.Json.data.status 'published' '发布后状态为 published'
Assert-Equal $publishResp.Json.data.version 2 '发布后版本号自增到 2'

# 非法 effect → 422。
$badRule = Invoke-Api -Method POST -Path "/api/v1/policies/$policyId/rules" -Token $token -Body @{
    subject_type = 'tenant'
    subject_id = $tenantId
    effect = 'maybe'
}
Assert-Equal $badRule.Status 422 '非法 effect 返回 422'

# 用例 6.7：预算设置（upsert 幂等）。
$budgetResp = Invoke-Api -Method POST -Path '/api/v1/budgets' -Token $token -Body @{
    subject_type = 'tenant'
    subject_id = $tenantId
    class = 'chat'
    limit_amount = 500000
    inherit_parents = $true
    tenant_id = $tenantId
}
Assert-Equal $budgetResp.Status 200 '设置预算成功'
Assert-Equal $budgetResp.Json.data.limit_amount 500000 '预算上限保存正确'

$budgetResp2 = Invoke-Api -Method POST -Path '/api/v1/budgets' -Token $token -Body @{
    subject_type = 'tenant'
    subject_id = $tenantId
    class = 'chat'
    limit_amount = 800000
    inherit_parents = $true
    tenant_id = $tenantId
}
Assert-Equal $budgetResp2.Status 200 '重复设置预算成功（同主体同类别覆盖）'
Assert-Equal $budgetResp2.Json.data.limit_amount 800000 '重复设置后上限被更新'

$budgetsList = Invoke-Api -Method GET -Path "/api/v1/budgets?tenant_id=$tenantId" -Token $token
Assert-Equal $budgetsList.Status 200 '预算列表查询成功'
Assert-Equal $budgetsList.Json.data.Count 1 '同主体同类别只有一条预算记录'

# 负数上限 → 422。
$badBudget = Invoke-Api -Method POST -Path '/api/v1/budgets' -Token $token -Body @{
    subject_type = 'tenant'
    subject_id = $tenantId
    class = 'chat'
    limit_amount = -1
    tenant_id = $tenantId
}
Assert-Equal $badBudget.Status 422 '负数预算上限返回 422'

# 用例 6.8：成员管理（添加 → 列表 → 移除）。
$memberResp = Invoke-Api -Method POST -Path "/api/v1/tenants/$tenantId/members" -Token $token -Body @{
    username = "verify_member_$suffix"
    password = 'Verify-Member-Pass-123'
    role = 'tenant_viewer'
    display_name = 'Verify Member'
}
Assert-Equal $memberResp.Status 200 '添加成员成功'
Assert-Equal $memberResp.Json.data.role_slug 'tenant_viewer' '成员绑定角色正确'

$membersResp = Invoke-Api -Method GET -Path "/api/v1/tenants/$tenantId/members" -Token $token
Assert-Equal $membersResp.Status 200 '成员列表查询成功'
Assert-True ($membersResp.Json.data.Count -ge 1) '成员列表至少 1 条'

$removeResp = Invoke-Api -Method DELETE -Path "/api/v1/tenants/$tenantId/members?user_id=$($memberResp.Json.data.user_id)&role=tenant_viewer" -Token $token
Assert-Equal $removeResp.Status 200 '移除成员成功'
Assert-True ($removeResp.Json.data.removed) '移除成员返回 removed=true'

# 用例 6.9：审计日志应记录上述写操作。
$auditResp = Invoke-Api -Method GET -Path '/api/v1/audit-logs?limit=50' -Token $token
Assert-Equal $auditResp.Status 200 '审计日志查询成功'
$auditActions = @($auditResp.Json.data | ForEach-Object { $_.action })
Assert-True ($auditActions -contains 'policy.create') '审计记录了策略创建'
Assert-True ($auditActions -contains 'policy.publish') '审计记录了策略发布'
Assert-True ($auditActions -contains 'budget.upsert') '审计记录了预算变更'
Assert-True ($auditActions -contains 'member.add') '审计记录了成员添加'

# 用例 6.10：只读用户不能写（RBAC 覆盖新接口）。
$viewerPolicy = Invoke-Api -Method POST -Path '/api/v1/policies' -Token $viewerToken -Body @{
    slug = "viewer-denied-$suffix"
    name = '越权策略'
}
Assert-Equal $viewerPolicy.Status 403 '只读用户创建策略被拒绝（403）'

$viewerBudget = Invoke-Api -Method POST -Path '/api/v1/budgets' -Token $viewerToken -Body @{
    subject_type = 'tenant'
    subject_id = $tenantBId
    class = 'chat'
    limit_amount = 999
}
Assert-Equal $viewerBudget.Status 403 '只读用户设置预算被拒绝（403）'

# 只读用户读用量 → 允许（tenant_viewer 含 %:read 权限）。
$viewerUsage = Invoke-Api -Method GET -Path '/api/v1/usage/stats' -Token $viewerToken
Assert-Equal $viewerUsage.Status 200 '只读用户查询用量统计成功'

Write-Host ''
Write-Host '=== 用例 7：前端控制台静态资源 ==='

# 用例 7.1：首页返回 HTML。
$indexPage = Invoke-WebRequest -Uri "$base/" -TimeoutSec 10 -UseBasicParsing
Assert-Equal $indexPage.StatusCode 200 '控制台首页返回 200'
Assert-True ($indexPage.Content -match '<div id="root">') '首页包含前端挂载点'
Assert-True ($indexPage.Content -match 'assets/') '首页引用构建产物'

# 用例 7.2：SPA 路由回落（前端路由刷新不应 404）。
$spaPage = Invoke-WebRequest -Uri "$base/usage" -TimeoutSec 10 -UseBasicParsing
Assert-Equal $spaPage.StatusCode 200 '前端路由回落 index.html（200）'
Assert-True ($spaPage.Content -match '<div id="root">') '回落结果仍是前端入口页'

# 用例 7.3：静态资源可访问且带长缓存头。
$assetMatch = [regex]::Match($indexPage.Content, 'src="([^"]+\.js)"')
Assert-True ($assetMatch.Success) '首页解析出 JS 资源路径'
if ($assetMatch.Success) {
    $assetPath = $assetMatch.Groups[1].Value -replace '^\./', ''
    $assetResp = Invoke-WebRequest -Uri "$base/$assetPath" -TimeoutSec 10 -UseBasicParsing
    Assert-Equal $assetResp.StatusCode 200 'JS 构建产物可访问'
    Assert-True ($assetResp.RawContentLength -gt 10000) 'JS 构建产物非空'
    Assert-True ($assetResp.Headers['Cache-Control'] -match 'immutable') '静态资源带 immutable 缓存头'
}

# 用例 7.4：未匹配的 API 路径仍返回 JSON 404（不被前端回落吞掉）。
$apiNotFound = Invoke-Api -Method GET -Path '/api/v1/definitely-missing'
Assert-Equal $apiNotFound.Status 404 '未匹配 API 仍返回 404'
Assert-Equal $apiNotFound.Json.code 40400 '未匹配 API 仍返回统一错误码 40400'

Write-Host ''
Write-Host '=== 用例 5：数据真实性与持久化 ==='
# 直接查库确认数据真的落库了（不是只在内存里返回）。
$dbCount = & $psql `
    -h 127.0.0.1 -p 5432 -U eatc -d eatc -tAc `
    "SELECT count(*) FROM applications WHERE id = $appId AND slug = 'verify-app'" 2>&1 | Out-String
Assert-Equal $dbCount.Trim() '1' '应用记录确实落库'

# 密码哈希落库校验：不能是明文。
$hashRaw = & $psql `
    -h 127.0.0.1 -p 5432 -U eatc -d eatc -tAc `
    "SELECT password_hash FROM users WHERE username = '$adminUser'" 2>&1 | Out-String
$storedHash = $hashRaw.Trim()
Assert-True ($storedHash -like '$argon2id$*') '密码以 argon2id 哈希存储（非明文）'
Assert-True (-not ($storedHash -match $adminPass)) '数据库中不含明文密码'

# 迁移记录表里应有 7 条记录。
$migCount = & $psql `
    -h 127.0.0.1 -p 5432 -U eatc -d eatc -tAc `
    'SELECT count(*) FROM schema_migrations' 2>&1 | Out-String
Assert-Equal $migCount.Trim() '7' '迁移记录表有 7 条记录'

# updated_at 触发器应自动维护。
$tsCheck = & $psql `
    -h 127.0.0.1 -p 5432 -U eatc -d eatc -tAc `
    "SELECT (updated_at >= created_at) FROM tenants WHERE id = $tenantId" 2>&1 | Out-String
Assert-Equal $tsCheck.Trim() 't' 'updated_at 触发器自动维护时间戳'

# 清理本次验证产生的数据，保持库干净。
# 说明：删企业会级联清理部门/项目/应用/成员关系；
#       测试用户本身保留（下次跑脚本可直接复用）。
& $psql `
    -h 127.0.0.1 -p 5432 -U eatc -d eatc -c `
    "DELETE FROM tenants WHERE id IN ($tenantId, $tenantBId)" 2>&1 | Out-Null

if (-not $KeepRunning) {
    Stop-Process -Id $proc.Id -Force -ErrorAction SilentlyContinue
    Write-Host ''
    Write-Host '控制面进程已停止'
}
else {
    Write-Host ''
    Write-Host "控制面进程保持运行, PID=$($proc.Id), 地址=$base"
}

Write-Host ''
Write-Host "通过: $script:Passed  失败: $script:Failed"
if ($script:Failed -gt 0) {
    Write-Host '控制面验证未全部通过' -ForegroundColor Red
    exit 1
}
Write-Host '控制面验证全部通过。' -ForegroundColor Green
