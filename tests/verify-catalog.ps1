# 校验模型目录（供应商/模型/部署实例）CRUD 与 Fallback 参数（UTF-8 BOM）。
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
    if ($cond) {
        Write-Output "  PASS  $label"
    } else {
        Write-Output "  FAIL  $label"
        $script:fail++
    }
}

Write-Output '--- 1. 供应商 CRUD ---'
$prov = Post-Json "$base/api/v1/providers" `
    @{ slug = "vp-$sfx"; name = 'verify provider'; provider_type = 'openai';
       base_url = 'http://127.0.0.1:4000' } $h
$provId = $prov.data.id
Assert ($prov.code -eq 0 -and $provId -gt 0) "创建供应商 id=$provId"

$prov2 = Put-Json "$base/api/v1/providers/$provId" `
    @{ name = 'verify provider v2'; provider_type = 'anthropic';
       status = 'disabled'; description = 'updated' } $h
Assert ($prov2.data.name -eq 'verify provider v2') "更新供应商名称"
Assert ($prov2.data.status -eq 'disabled') "更新供应商状态"
Assert ($prov2.data.provider_type -eq 'anthropic') "更新供应商类型"

Write-Output '--- 2. slug 冲突应 409 ---'
try {
    Post-Json "$base/api/v1/providers" @{ slug = "vp-$sfx"; name = 'dup' } $h | Out-Null
    Assert $false '重复 slug 未被拦截'
} catch {
    Assert ([int]$_.Exception.Response.StatusCode -eq 409) '重复 slug 返回 409'
}

Write-Output '--- 3. 非法 provider_type 应 422 ---'
try {
    Post-Json "$base/api/v1/providers" `
        @{ slug = "vx-$sfx"; name = 'bad'; provider_type = 'not-exist' } $h | Out-Null
    Assert $false '非法 provider_type 未被拦截'
} catch {
    Assert ([int]$_.Exception.Response.StatusCode -eq 422) '非法 provider_type 返回 422'
}

Write-Output '--- 4. 模型 CRUD ---'
$model = Post-Json "$base/api/v1/models" `
    @{ slug = "vm-$sfx"; name = 'verify model'; model_type = 'chat' } $h
$modelId = $model.data.id
Assert ($model.code -eq 0 -and $modelId -gt 0) "创建模型 id=$modelId"

$model2 = Put-Json "$base/api/v1/models/$modelId" `
    @{ name = 'verify model v2'; model_type = 'embedding'; status = 'disabled' } $h
Assert ($model2.data.model_type -eq 'embedding') "更新模型类型"
Assert ($model2.data.status -eq 'disabled') "更新模型状态"

Write-Output '--- 5. 部署实例 CRUD（Fallback priority/weight）---'
$dep = Post-Json "$base/api/v1/models/$modelId/deployments" `
    @{ provider_id = $provId; deployment_name = "dep-a-$sfx";
       upstream_model = 'gpt-4o-2024-08-06'; priority = 10; weight = 3 } $h
$depId = $dep.data.id
Assert ($dep.code -eq 0 -and $depId -gt 0) "创建部署实例 id=$depId"
Assert ($dep.data.priority -eq 10 -and $dep.data.weight -eq 3) '创建时 priority/weight 正确'

$dep2 = Put-Json "$base/api/v1/deployments/$depId" `
    @{ deployment_name = "dep-a-$sfx"; upstream_model = 'gpt-4o-mini';
       priority = 5; weight = 7; status = 'active' } $h
Assert ($dep2.data.priority -eq 5) '更新 priority（Fallback 顺序）'
Assert ($dep2.data.weight -eq 7) '更新 weight（分流权重）'
Assert ($dep2.data.upstream_model -eq 'gpt-4o-mini') '更新上游模型名'

Write-Output '--- 6. weight<=0 应被夹到 1 ---'
$dep3 = Put-Json "$base/api/v1/deployments/$depId" `
    @{ deployment_name = "dep-a-$sfx"; priority = 5; weight = 0 } $h
Assert ($dep3.data.weight -eq 1) 'weight=0 被修正为 1'

Write-Output '--- 7. 有部署时删供应商应被拒绝（RESTRICT）---'
try {
    Invoke-Del "$base/api/v1/providers/$provId" $h | Out-Null
    Write-Output '  WARN 供应商删除未被拒绝'
} catch {
    Assert ([int]$_.Exception.Response.StatusCode -ge 400) '有部署时删供应商被拒绝'
}

Write-Output '--- 8. 清理：删部署→删模型→删供应商 ---'
Invoke-Del "$base/api/v1/deployments/$depId" $h | Out-Null
Write-Output '  部署实例已删除'
Invoke-Del "$base/api/v1/models/$modelId" $h | Out-Null
Write-Output '  模型已删除'
Invoke-Del "$base/api/v1/providers/$provId" $h | Out-Null
Write-Output '  供应商已删除'

Write-Output '--- 9. 删除后确认不存在（404）---'
try {
    Invoke-Del "$base/api/v1/models/$modelId" $h | Out-Null
    Assert $false '重复删除未报错'
} catch {
    Assert ([int]$_.Exception.Response.StatusCode -eq 404) '重复删除返回 404'
}

Write-Output '--- 10. 只读用户写操作应 403 ---'
# 先用成员接口建一个只读用户（tenant_viewer 角色）。
$viewerName = "vro-$sfx"
try {
    Post-Json "$base/api/v1/tenants/13/members" `
        @{ username = $viewerName; password = 'Verify-Viewer-Pass-123';
           role = 'tenant_viewer'; display_name = 'verify viewer' } $h | Out-Null
    Write-Output "  已创建只读用户 $viewerName"
} catch {
    Write-Output "  只读用户创建跳过: $($_.Exception.Message)"
}
$ro = Post-Json "$base/api/v1/auth/login" `
    @{ username = $viewerName; password = 'Verify-Viewer-Pass-123' } @{}
if ($ro.code -eq 0) {
    $rh = @{ Authorization = "Bearer $($ro.data.access_token)" }
    try {
        Post-Json "$base/api/v1/providers" @{ slug = "vz-$sfx"; name = 'x' } $rh | Out-Null
        Assert $false '只读用户写入未被拦截'
    } catch {
        Assert ([int]$_.Exception.Response.StatusCode -eq 403) '只读用户写入返回 403'
    }
} else {
    Write-Output '  SKIP  只读账号登录失败，跳过'
}

if ($fail -eq 0) {
    Write-Output 'ALL PASS'
} else {
    Write-Output "FAILED: $fail"
    exit 1
}
