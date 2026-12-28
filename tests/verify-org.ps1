# 校验组织层级 CRUD 完整链路（UTF-8 BOM，PowerShell 5 兼容）。
$ErrorActionPreference = 'Stop'
$base = 'http://127.0.0.1:8081'

function Post-Json($uri, $body, $headers) {
    $json = $body | ConvertTo-Json -Compress -Depth 5
    $bytes = [System.Text.Encoding]::UTF8.GetBytes($json)
    Invoke-RestMethod -Method POST -Uri $uri -Headers $headers `
        -ContentType 'application/json; charset=utf-8' -Body $bytes -UseBasicParsing
}

function Invoke-Del($uri, $headers) {
    Invoke-RestMethod -Method DELETE -Uri $uri -Headers $headers -UseBasicParsing
}

$login = Post-Json "$base/api/v1/auth/login" `
    @{ username = 'verify_admin'; password = 'Verify-Admin-Pass-123' } @{}
$t = $login.data.access_token
$h = @{ Authorization = "Bearer $t" }

$sfx = [string][DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds()
$tid = 13

Write-Output '--- 1. 建部门 ---'
$dep = Post-Json "$base/api/v1/tenants/$tid/departments" `
    @{ slug = "vd-$sfx"; name = '验证部门' } $h
$depId = $dep.data.id
Write-Output "dept id=$depId path=$($dep.data.path)"

Write-Output '--- 2. 建子部门 ---'
$dep2 = Post-Json "$base/api/v1/tenants/$tid/departments" `
    @{ slug = "vs-$sfx"; name = '验证子部门'; parent_id = $depId } $h
Write-Output "sub id=$($dep2.data.id) path=$($dep2.data.path)"

Write-Output '--- 3. 建项目 ---'
$proj = Post-Json "$base/api/v1/tenants/$tid/projects" `
    @{ slug = "vp-$sfx"; name = '验证项目'; department_id = $depId } $h
$projId = $proj.data.id
Write-Output "proj id=$projId"

Write-Output '--- 4. 建应用 ---'
$app = Post-Json "$base/api/v1/tenants/$tid/applications" `
    @{ slug = "va-$sfx"; name = '验证应用'; project_id = $projId } $h
$appId = $app.data.id
Write-Output "app id=$appId created_at=$($app.data.created_at)"

Write-Output '--- 5. 主体链路（删除前查，应用仍在） ---'
$chain = Invoke-RestMethod -Uri "$base/api/v1/subjects/application/$appId/chain" `
    -Headers $h -UseBasicParsing
Write-Output "chain count=$($chain.data.Count)"

Write-Output '--- 6. 级联拦截：部门有下级时删除应 409 ---'
try {
    Invoke-Del "$base/api/v1/tenants/$tid/departments/$depId" $h | Out-Null
    Write-Output 'FAIL: 部门删除未拦截'
} catch {
    Write-Output "OK 拦截 HTTP=$([int]$_.Exception.Response.StatusCode)"
}

Write-Output '--- 7. 级联拦截：项目有应用时删除应 409 ---'
try {
    Invoke-Del "$base/api/v1/tenants/$tid/projects/$projId" $h | Out-Null
    Write-Output 'FAIL: 项目删除未拦截'
} catch {
    Write-Output "OK 拦截 HTTP=$([int]$_.Exception.Response.StatusCode)"
}

Write-Output '--- 8. 自底向上删除 ---'
Invoke-Del "$base/api/v1/tenants/$tid/applications/$appId" $h | Out-Null
Write-Output 'app deleted'
Invoke-Del "$base/api/v1/tenants/$tid/projects/$projId" $h | Out-Null
Write-Output 'proj deleted'
Invoke-Del "$base/api/v1/tenants/$tid/departments/$($dep2.data.id)" $h | Out-Null
Write-Output 'sub dept deleted'
Invoke-Del "$base/api/v1/tenants/$tid/departments/$depId" $h | Out-Null
Write-Output 'dept deleted'

Write-Output '--- 9. 新建企业 created_at 校验 ---'
$nt = Post-Json "$base/api/v1/tenants" `
    @{ slug = "vt-$sfx"; name = '验证企业' } $h
Write-Output "tenant id=$($nt.data.id) created_at=$($nt.data.created_at)"

Write-Output '--- 10. 刷新令牌 ---'
$rt = $login.data.refresh_token
$ref = Post-Json "$base/api/v1/auth/refresh" @{ refresh_token = $rt } @{}
Write-Output "refresh ok=$($ref.code) new_access_len=$($ref.data.access_token.Length) new_refresh_len=$($ref.data.refresh_token.Length)"

Write-Output 'DONE'
