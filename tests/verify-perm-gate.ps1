# 校验只读账号的写操作门控（UTF-8 BOM）。
$ErrorActionPreference = 'Stop'
$base = 'http://127.0.0.1:8081'

function Post-Json($uri, $body, $headers) {
    $json = $body | ConvertTo-Json -Compress -Depth 5
    $bytes = [System.Text.Encoding]::UTF8.GetBytes($json)
    Invoke-RestMethod -Method POST -Uri $uri -Headers $headers `
        -ContentType 'application/json; charset=utf-8' -Body $bytes -UseBasicParsing
}

$admin = Post-Json "$base/api/v1/auth/login" `
    @{ username = 'verify_admin'; password = 'Verify-Admin-Pass-123' } @{}
$ah = @{ Authorization = "Bearer $($admin.data.access_token)" }

$sfx = [string][DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds()

# 建一个只读用户并绑定到企业 13。
$viewerName = "vg-$sfx"
Post-Json "$base/api/v1/tenants/13/members" `
    @{ username = $viewerName; password = 'Verify-Viewer-Pass-123';
       role = 'tenant_viewer'; display_name = 'gate verify' } $ah | Out-Null
Write-Output "只读用户: $viewerName"

$vo = Post-Json "$base/api/v1/auth/login" `
    @{ username = $viewerName; password = 'Verify-Viewer-Pass-123' } @{}
if ($vo.code -ne 0) {
    Write-Output "只读用户登录失败: $($vo.message)"
    exit 1
}
$vh = @{ Authorization = "Bearer $($vo.data.access_token)" }

# 读取 /me 拿到权限码列表。
$me = Invoke-RestMethod -Uri "$base/api/v1/auth/me" -Headers $vh -UseBasicParsing
Write-Output "只读用户权限码: $(($me.data.permissions) -join ', ')"

$fail = 0
function Assert($cond, $label) {
    if ($cond) { Write-Output "  PASS  $label" }
    else { Write-Output "  FAIL  $label"; $script:fail++ }
}

Write-Output '--- 只读账号的写接口应全部 403 ---'
$cases = @(
    @{ label = 'POST /providers'; uri = "$base/api/v1/providers";
       body = @{ slug = "vgp-$sfx"; name = 'x' } },
    @{ label = 'POST /models'; uri = "$base/api/v1/models";
       body = @{ slug = "vgm-$sfx"; name = 'x' } },
    @{ label = 'POST /policies'; uri = "$base/api/v1/policies";
       body = @{ tenant_id = 13; slug = "vgpol-$sfx"; name = 'x' } }
)
foreach ($c in $cases) {
    try {
        Post-Json $c.uri $c.body $vh | Out-Null
        Assert $false "$($c.label) 未被拦截"
    } catch {
        Assert ([int]$_.Exception.Response.StatusCode -eq 403) "$($c.label) 返回 403"
    }
}

Write-Output '--- 只读账号的只读接口应 200 ---'
$reads = @(
    @{ label = 'GET /providers'; uri = "$base/api/v1/providers" },
    @{ label = 'GET /models'; uri = "$base/api/v1/models" },
    @{ label = 'GET /policies'; uri = "$base/api/v1/policies" }
)
foreach ($r in $reads) {
    try {
        Invoke-RestMethod -Uri $r.uri -Headers $vh -UseBasicParsing | Out-Null
        Assert $true "$($r.label) 返回 200"
    } catch {
        Assert $false "$($r.label) 被拦截（不应发生）"
    }
}

Write-Output '--- 管理员对照：写接口应 200/201 ---'
try {
    $p = Post-Json "$base/api/v1/providers" `
        @{ slug = "vga-$sfx"; name = 'admin ok' } $ah
    Assert ($p.code -eq 0) '管理员建供应商成功'
    Invoke-RestMethod -Method DELETE -Uri "$base/api/v1/providers/$($p.data.id)" `
        -Headers $ah -UseBasicParsing | Out-Null
} catch {
    Assert $false "管理员建供应商失败: $($_.Exception.Message)"
}

if ($fail -eq 0) { Write-Output 'ALL PASS' } else { Write-Output "FAILED: $fail"; exit 1 }
