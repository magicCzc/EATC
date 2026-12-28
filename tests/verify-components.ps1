# 校验组件实例管理 API（UTF-8 BOM）。
$ErrorActionPreference = 'Stop'
$base = 'http://127.0.0.1:8081'

function Post-Json($uri, $body, $headers) {
    $json = $body | ConvertTo-Json -Compress -Depth 5
    $bytes = [System.Text.Encoding]::UTF8.GetBytes($json)
    Invoke-RestMethod -Method POST -Uri $uri -Headers $headers `
        -ContentType 'application/json; charset=utf-8' -Body $bytes -UseBasicParsing
}

function Put-Json($uri, $body, $headers) {
    $json = $body | ConvertTo-Json -Compress -Depth 5
    $bytes = [System.Text.Encoding]::UTF8.GetBytes($json)
    Invoke-RestMethod -Method PUT -Uri $uri -Headers $headers `
        -ContentType 'application/json; charset=utf-8' -Body $bytes -UseBasicParsing
}

function Invoke-Del($uri, $headers) {
    Invoke-RestMethod -Method DELETE -Uri $uri -Headers $headers -UseBasicParsing
}

$login = Post-Json "$base/api/v1/auth/login" `
    @{ username = 'verify_admin'; password = 'Verify-Admin-Pass-123' } @{}
$h = @{ Authorization = "Bearer $($login.data.access_token)" }

$sfx = [string][DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds()
$fail = 0
function Assert($cond, $label) {
    if ($cond) { Write-Output "  PASS  $label" }
    else { Write-Output "  FAIL  $label"; $script:fail++ }
}

Write-Output '--- 1. 登记组件 ---'
$c = Post-Json "$base/api/v1/components" `
    @{ name = "验证组件-$sfx"; component_type = 'newapi'; version = 'v0.9.6';
       base_url = 'http://127.0.0.1:3000'; status = 'running';
       description = 'verify' } $h
$cid = $c.data.id
Assert ($c.code -eq 0 -and $cid -gt 0) "登记组件 id=$cid slug=$($c.data.slug)"
Assert ($c.data.component_type -eq 'newapi') '组件类型正确'
Assert ($c.data.version -eq 'v0.9.6') '版本号正确'
Assert ($c.data.status -eq 'running') '状态正确'
Assert ($c.data.created_at -ne $null) 'created_at 非空'

Write-Output '--- 2. version=latest 应 422（PRD 原则 14）---'
try {
    Post-Json "$base/api/v1/components" `
        @{ name = "latest-$sfx"; component_type = 'litellm'; version = 'latest' } $h | Out-Null
    Assert $false 'latest 未被拦截'
} catch {
    Assert ([int]$_.Exception.Response.StatusCode -eq 422) 'version=latest 返回 422'
}

Write-Output '--- 3. 非法 component_type 应 422 ---'
try {
    Post-Json "$base/api/v1/components" `
        @{ name = "bad-$sfx"; component_type = 'nginx'; version = '1.0' } $h | Out-Null
    Assert $false '非法类型未被拦截'
} catch {
    Assert ([int]$_.Exception.Response.StatusCode -eq 422) '非法 component_type 返回 422'
}

Write-Output '--- 4. 缺 version 应 422 ---'
try {
    Post-Json "$base/api/v1/components" `
        @{ name = "nov-$sfx"; component_type = 'redis' } $h | Out-Null
    Assert $false '缺 version 未被拦截'
} catch {
    Assert ([int]$_.Exception.Response.StatusCode -eq 422) '缺 version 返回 422'
}

Write-Output '--- 5. 查询列表与单个 ---'
$list = Invoke-RestMethod -Uri "$base/api/v1/components" -Headers $h -UseBasicParsing
Assert ($list.code -eq 0 -and $list.data.Count -ge 1) "列表返回 $($list.data.Count) 条"
$one = Invoke-RestMethod -Uri "$base/api/v1/components/$cid" -Headers $h -UseBasicParsing
Assert ($one.data.id -eq $cid) '按 ID 查询正确'

Write-Output '--- 6. 按类型过滤 ---'
$filtered = Invoke-RestMethod -Uri "$base/api/v1/components?type=newapi" `
    -Headers $h -UseBasicParsing
$allNewApi = ($filtered.data | Where-Object { $_.component_type -ne 'newapi' }).Count -eq 0
Assert $allNewApi 'type=newapi 过滤生效'

Write-Output '--- 7. 更新组件 ---'
$up = Put-Json "$base/api/v1/components/$cid" `
    @{ name = "验证组件-$sfx"; version = 'v1.0.0'; status = 'degraded';
       base_url = 'http://127.0.0.1:3100' } $h
Assert ($up.data.version -eq 'v1.0.0') '版本号已更新'
Assert ($up.data.status -eq 'degraded') '状态已更新'

Write-Output '--- 8. 重复删除应 404 ---'
Invoke-Del "$base/api/v1/components/$cid" $h | Out-Null
Assert $true '首次删除成功'
try {
    Invoke-Del "$base/api/v1/components/$cid" $h | Out-Null
    Assert $false '重复删除未报错'
} catch {
    Assert ([int]$_.Exception.Response.StatusCode -eq 404) '重复删除返回 404'
}

Write-Output '--- 9. 只读用户写操作应 403 ---'
$viewerName = "vc-$sfx"
Post-Json "$base/api/v1/tenants/13/members" `
    @{ username = $viewerName; password = 'Verify-Viewer-Pass-123';
       role = 'tenant_viewer'; display_name = 'component gate' } $h | Out-Null
$vo = Post-Json "$base/api/v1/auth/login" `
    @{ username = $viewerName; password = 'Verify-Viewer-Pass-123' } @{}
if ($vo.code -eq 0) {
    $vh = @{ Authorization = "Bearer $($vo.data.access_token)" }
    try {
        Post-Json "$base/api/v1/components" `
            @{ name = "x-$sfx"; component_type = 'redis'; version = '1.0' } $vh | Out-Null
        Assert $false '只读用户登记组件未被拦截'
    } catch {
        Assert ([int]$_.Exception.Response.StatusCode -eq 403) '只读用户登记组件返回 403'
    }
    # 读取应放行
    try {
        Invoke-RestMethod -Uri "$base/api/v1/components" -Headers $vh -UseBasicParsing | Out-Null
        Assert $true '只读用户查询组件返回 200'
    } catch {
        Assert $false '只读用户查询组件被拦截（不应发生）'
    }
} else {
    Assert $false "只读用户登录失败"
}

if ($fail -eq 0) { Write-Output 'ALL PASS' } else { Write-Output "FAILED: $fail"; exit 1 }
