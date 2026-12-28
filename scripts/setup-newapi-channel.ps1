# 在 New API 中创建指向 LiteLLM 的渠道与令牌（Phase 0 初始化）
#
# 用途：把 LiteLLM 作为一个 OpenAI 类型渠道接入 New API，形成
#       业务应用 → 入口代理 → New API → LiteLLM → 模型供应商 的完整链路。
#
# 前置条件：
#   - New API 运行在 127.0.0.1:3000
#   - LiteLLM 运行在 127.0.0.1:4000
#   - 已执行 scripts/init-newapi.ps1 完成 root 初始化
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File scripts/setup-newapi-channel.ps1

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$stateFile = Join-Path $root 'runtime\newapi-channel.json'

$newapi = 'http://127.0.0.1:3000'
$litellm = 'http://127.0.0.1:4000'

# 现场登录获取访问令牌。
# NOTE: New API 的访问令牌有有效期，缓存到文件里会过期，
# 因此每次执行都重新登录取新令牌。
# New API 管理员账号。
#
# IMPORTANT: 口令属敏感凭据，公开仓库中不保留明文。
#   生产/正式环境：设置环境变量 EATC_NEWAPI_ADMIN_USERNAME / EATC_NEWAPI_ADMIN_PASSWORD
#   本机开发：未设置时回退到开发默认值（仅本机 New API 实例，生产严禁）
$adminUsername = if ($env:EATC_NEWAPI_ADMIN_USERNAME) { $env:EATC_NEWAPI_ADMIN_USERNAME } else { 'eadmin' }
$adminPassword = if ($env:EATC_NEWAPI_ADMIN_PASSWORD) { $env:EATC_NEWAPI_ADMIN_PASSWORD } else { 'EATC@2026' }
if (-not $env:EATC_NEWAPI_ADMIN_PASSWORD) {
    Write-Host '提示: 未设置 EATC_NEWAPI_ADMIN_PASSWORD，使用本机默认开发口令'
}

$newapiAdmin = @{ username = $adminUsername; password = $adminPassword } | ConvertTo-Json
$loginResp = Invoke-RestMethod -Uri "$newapi/api/user/login" -Method Post -Body $newapiAdmin `
    -ContentType 'application/json' -TimeoutSec 20
if (-not $loginResp.success -or -not $loginResp.data.access_token) {
    Write-Error "登录失败: $($loginResp.message)"
    exit 1
}
$accessToken = $loginResp.data.access_token
$tokenFile = Join-Path $root 'runtime\newapi-token.txt'
Set-Content -Path $tokenFile -Value $accessToken -NoNewline -Encoding UTF8

$headers = @{ Authorization = "Bearer $accessToken" }

# LiteLLM 的 master key 作为渠道密钥。
#
# IMPORTANT: master key 属敏感凭据，公开仓库中不保留明文。
#   生产环境：设置环境变量 LITELLM_MASTER_KEY（须与 LiteLLM 侧一致）
#   本机开发：未设置时回退到开发默认值（仅本机，生产严禁）
$litellmKey = $env:LITELLM_MASTER_KEY
if (-not $litellmKey) {
    $litellmKey = 'sk-eatc-phase0-local-master-key'
    Write-Host '提示: 未设置 LITELLM_MASTER_KEY，使用本机默认开发密钥'
}

Write-Host '=== 1. 创建渠道（OpenAI 类型，指向 LiteLLM）==='
# NOTE: New API v1.0.0-rc.53 的创建渠道请求体是嵌套结构 {"channel": {...}, "mode": "..."}，
# 不是平铺字段。平铺会被判为 channel 为空而报错。
# NOTE: header_override 用 {client_header:x-request-id} 把入口代理的统一请求 ID
# 透传给 LiteLLM。New API 只在响应里回写 X-Oneapi-Request-Id，不转发给上游，
# 不做这一步则 LiteLLM 侧无法把该 ID 回写，upstream_request_id 会一直是空。
$headerOverride = @{
    'X-Oneapi-Request-Id' = '{client_header:x-request-id}'
} | ConvertTo-Json -Compress

$channelBody = @{
    mode = 'single'
    channel = @{
        name            = 'litellm-local'
        type            = 1
        base_url        = $litellm
        key             = $litellmKey
        models          = 'eatc-main,eatc-backup,eatc-broken,eatc-err400,eatc-err401,eatc-err429,eatc-timeout'
        group           = 'default'
        priority        = 10
        weight          = 1
        status          = 1
        model_mapping   = '{"eatc-main":"eatc-main","eatc-backup":"eatc-backup","eatc-broken":"eatc-broken","eatc-err400":"eatc-err400","eatc-err401":"eatc-err401","eatc-err429":"eatc-err429","eatc-timeout":"eatc-timeout"}'
        header_override = $headerOverride
        other_info      = 'Phase 0 本机链路验证渠道'
    }
} | ConvertTo-Json -Depth 6

$channel = Invoke-RestMethod -Uri "$newapi/api/channel/" -Method Post -Body $channelBody `
    -Headers $headers -ContentType 'application/json' -TimeoutSec 20
Write-Host "渠道创建结果: success=$($channel.success) msg=$($channel.message)"
$channelId = $null
if ($channel.data) { $channelId = $channel.data.id }

if (-not $channelId) {
    Write-Host '渠道创建失败，尝试按名称查询已存在渠道'
    $list = Invoke-RestMethod -Uri "$newapi/api/channel/?p=0&page_size=100" -Headers $headers -TimeoutSec 20
    $found = $list.data.records | Where-Object { $_.name -eq 'litellm-local' } | Select-Object -First 1
    if ($found) {
        $channelId = $found.id
        Write-Host "复用已存在渠道 id=$channelId"
    } else {
        Write-Error "渠道创建失败: $($channel.message)"
        exit 1
    }
}

Write-Host '=== 2. 配置模型定价（New API 计费前提）==='
# NOTE: New API 按 ModelRatio 折算额度。未配置定价的模型在调用时会报
# "price not configured"，除非开启自用模式（自用模式会跳过计费）。
# 本项目 PRD 要求做预算硬上限，因此必须保留计费能力，改为配置定价系数。
$modelRatio = @{
    'eatc-main'     = 1.25
    'eatc-backup'   = 1.25
    'eatc-broken'   = 1.25
    'eatc-err400'   = 1.25
    'eatc-err401'   = 1.25
    'eatc-err429'   = 1.25
    'eatc-timeout'  = 1.25
} | ConvertTo-Json -Compress

$ratioResp = Invoke-RestMethod -Uri "$newapi/api/option/" -Method Put `
    -Body (@{ key = 'ModelRatio'; value = $modelRatio } | ConvertTo-Json) `
    -Headers $headers -ContentType 'application/json' -TimeoutSec 20
Write-Host "定价配置: success=$($ratioResp.success) msg=$($ratioResp.message)"

Write-Host '=== 3. 测试渠道连通性 ==='
try {
    $test = Invoke-RestMethod -Uri "$newapi/api/channel/test/$channelId" -Headers $headers -TimeoutSec 40
    Write-Host "渠道测试: success=$($test.success) msg=$($test.message)"
} catch {
    Write-Host "渠道测试异常: $($_.Exception.Message)"
}

Write-Host '=== 4. 清理历史同名令牌 ==='
# NOTE: 重复执行会堆积同名令牌，先清理保证令牌列表干净。
$existing = Invoke-RestMethod -Uri "$newapi/api/token/?p=0&page_size=100" -Headers $headers -TimeoutSec 20
# NOTE: 令牌列表的分页数据在 data.items 字段，不是 data.records。
$oldTokens = @($existing.data.items | Where-Object { $_.name -eq 'eatc-phase0-app' })
foreach ($t in $oldTokens) {
    try {
        Invoke-RestMethod -Uri "$newapi/api/token/$($t.id)" -Method Delete -Headers $headers -TimeoutSec 20 | Out-Null
        Write-Host "已删除旧令牌 id=$($t.id)"
    } catch {
        Write-Host "删除旧令牌 id=$($t.id) 失败: $($_.Exception.Message)"
    }
}

Write-Host '=== 5. 创建业务令牌 ==='
# NOTE: 令牌创建是平铺结构（tokenRequest 内嵌 model.Token），与渠道的嵌套结构不同。
$tokenBody = @{
    name                 = 'eatc-phase0-app'
    remain_quota         = 5000000
    unlimited_quota      = $true
    expired_time         = -1
    model_limits_enabled = $true
    model_limits         = 'eatc-main,eatc-backup,eatc-broken,eatc-err400,eatc-err401,eatc-err429,eatc-timeout'
    group                = 'default'
} | ConvertTo-Json -Depth 5

$tokenResp = Invoke-RestMethod -Uri "$newapi/api/token/" -Method Post -Body $tokenBody `
    -Headers $headers -ContentType 'application/json' -TimeoutSec 20
Write-Host "令牌创建: success=$($tokenResp.success) msg=$($tokenResp.message)"

# 取明文 key（New API 的 key 存库，可随时取回）。
$tokenList = Invoke-RestMethod -Uri "$newapi/api/token/?p=0&page_size=100" -Headers $headers -TimeoutSec 20
$matched = @($tokenList.data.items | Where-Object { $_.name -eq 'eatc-phase0-app' })
if ($matched.Count -eq 0) {
    Write-Error "令牌列表中未找到 eatc-phase0-app"
    exit 1
}
$tokenId = $matched[0].id
Write-Host "令牌 id=$tokenId"

$keyResp = Invoke-RestMethod -Uri "$newapi/api/token/$tokenId/key" -Method Post -Headers $headers -TimeoutSec 20
$appKey = $keyResp.data.key
if (-not $appKey) {
    Write-Error "令牌明文 key 获取失败，响应: $($keyResp | ConvertTo-Json -Compress)"
    exit 1
}
Write-Host "令牌明文已取回，长度=$($appKey.Length)"

Write-Host '=== 6. 落盘状态 ==='
@{
    channelId   = $channelId
    tokenId     = $tokenId
    appKey      = $appKey
    newapiBase  = $newapi
    litellmBase = $litellm
} | ConvertTo-Json | Set-Content -Path $stateFile -Encoding UTF8
Write-Host "状态已写入: $stateFile"

Write-Host '=== 7. 注册租户额度规则 ==='
# 用内联哈希函数（FNV-1a 64 位）计算十六进制串。
#
# 参数说明：
# - s: [string] 原始字符串
#
# 返回说明：
# - [string] 十六进制串（与 Go fmt %x 一致，不补零）
#
# IMPORTANT: PS 5 的 [uint64] 乘法会溢出转 double 导致哈希错误（实测踩坑），
# 必须用 BigInteger 做精确的 64 位模乘；
# BigInteger 的 ToString('x') 会在最高位 ≥ 8 时多打一个 0 符号位，
# 需 TrimStart 与 Go %x（1-16 位不补零）对齐。
function Format-Fnv1aHex {
    param([Parameter(Mandatory = $true)][string]$s)
    $h = [System.Numerics.BigInteger]14695981039346656037
    $prime = [System.Numerics.BigInteger]1099511628211
    # 2^64，用 decimal 中转避免 PS 5 字面量溢出。
    $mod = [System.Numerics.BigInteger][decimal]18446744073709551616
    $bytes = [System.Text.Encoding]::UTF8.GetBytes($s)
    foreach ($b in $bytes) {
        $h = $h -bxor [System.Numerics.BigInteger]$b
        $h = ($h * $prime) % $mod
    }
    $hex = $h.ToString('x').TrimStart('0')
    if ($hex -eq '') { return '0' }
    return $hex
}

# 把业务令牌的哈希写进 tenants.yaml（多租户额度注册表）。
#
# IMPORTANT: consumer 只存哈希不存明文（PRD「API Key 不得明文持久化」）。
# 哈希算法必须与网关 requestid.go 的 resolveConsumer 同源：
#   FNV-1a 64 位，输入 = Authorization 头原始值（"Bearer <key>"），输出 fmt %x。
# 同源测试见 gateway/internal/quota/registry_test.go 的 TestComputeConsumerHashMatchesProxy。
$tenantsFile = Join-Path $root 'deploy\quota\tenants.yaml'
$consumerHash = 'auth:' + (Format-Fnv1aHex ("Bearer $appKey"))

if (Test-Path $tenantsFile) {
    $lines = [System.IO.File]::ReadAllLines($tenantsFile, [System.Text.Encoding]::UTF8)
    $already = $lines | Where-Object { $_ -match [regex]::Escape($consumerHash) }
    if ($already) {
        Write-Host "租户规则已存在，跳过: $consumerHash"
    }
    else {
        # 追加到 tenants: 列表下；首个注册时把 `tenants: []` 改成展开形式。
        $out = New-Object System.Collections.Generic.List[string]
        $appended = $false
        foreach ($line in $lines) {
            if ($line -match '^tenants:\s*\[\]\s*$') {
                $out.Add('tenants:')
                $out.Add("  - consumer: `"$consumerHash`"")
                $out.Add('    namespace: tenant-default')
                $out.Add('    subject_id: app-default')
                $out.Add('    limit: 10000000')
                $appended = $true
            }
            else {
                $out.Add($line)
            }
        }
        if (-not $appended) {
            Write-Error "tenants.yaml 格式不支持自动注册（未找到 tenants: [] 行），请手工添加 consumer: $consumerHash"
            exit 1
        }
        [System.IO.File]::WriteAllLines($tenantsFile, $out, (New-Object System.Text.UTF8Encoding($false)))
        Write-Host "租户规则已写入: $tenantsFile" -ForegroundColor Green
        Write-Host "  consumer: $consumerHash  namespace: tenant-default  limit: 10000000"
        Write-Host '  （网关在运行中会约 2 秒内热更新生效）'
    }
}
else {
    Write-Warning "未找到 $tenantsFile，跳过租户注册（额度层将全部落到 default 规则）"
}
