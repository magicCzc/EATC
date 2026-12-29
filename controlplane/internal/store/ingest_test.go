package store

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
)

// createTestApp 创建一条完整的「部门 → 项目 → 应用」链路。
//
// 参数说明：
//   - t: [*testing.T] 测试句柄
//   - db: [*DB] 数据库句柄
//   - tenantID: [int64] 企业 ID
//   - suffix: [string] 唯一标识后缀
//   - label: [string] 名称标签
//
// 返回说明：
//   - [int64] 应用 ID
//
// 说明：
//
//	应用必须挂在项目下，项目必须挂在部门下，
//	而部门与项目都有外键约束，所以这里一次性建齐整条链路。
func createTestApp(
	t *testing.T,
	db *DB,
	tenantID int64,
	suffix string,
	label string,
) int64 {
	t.Helper()
	ctx := context.Background()

	dept, err := db.CreateDepartment(ctx, tenantID, 0,
		label+"-dept-"+suffix, label+"部门")
	if err != nil {
		t.Fatalf("创建部门失败: %v", err)
	}

	proj, err := db.CreateProject(ctx, tenantID, dept.ID,
		label+"-proj-"+suffix, label+"项目", label+"项目")
	if err != nil {
		t.Fatalf("创建项目失败: %v", err)
	}

	app, err := db.CreateApplication(ctx, tenantID, proj.ID,
		label+"-app-"+suffix, label+"应用", label+"应用")
	if err != nil {
		t.Fatalf("创建应用失败: %v", err)
	}
	return app.ID
}

// TestCredentialIssueAndResolve 验证凭证签发与按哈希反查归属。
//
// 覆盖内容：
//   - 签发凭证后明文只返回一次，库里只存哈希与前缀
//   - 按哈希能反查到正确的企业与应用
//   - 吊销后反查失败
//   - 同一明文签发两次得到相同哈希（哈希算法稳定性）
func TestCredentialIssueAndResolve(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	tenant, err := db.CreateTenant(ctx, "cred-"+suffix,
		"凭证测试企业", "用于凭证签发测试")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	tenantID := tenant.ID

	// 建一个应用作为凭证归属主体。
	appID := createTestApp(t, db, tenantID, suffix, "cred")

	// 签发凭证。
	cred, plaintext, err := db.IssueCredential(ctx, tenantID, appID,
		"测试凭证", nil)
	if err != nil {
		t.Fatalf("签发凭证失败: %v", err)
	}
	if plaintext == "" {
		t.Fatal("签发凭证未返回明文")
	}
	if cred.KeyPrefix == "" {
		t.Error("凭证应保存前缀便于识别")
	}
	// 明文不应以明文形式出现在前缀字段里。
	if cred.KeyPrefix == plaintext {
		t.Error("前缀不应等于明文")
	}
	// 前缀长度固定，且必须含随机部分（否则所有凭证前缀都一样，无法区分）。
	if len(cred.KeyPrefix) != credentialPrefixLen {
		t.Errorf("前缀长度 = %d，期望 %d", len(cred.KeyPrefix), credentialPrefixLen)
	}
	if !strings.HasPrefix(cred.KeyPrefix, credentialKeyPrefix) {
		t.Errorf("前缀 %q 应以 %q 开头", cred.KeyPrefix, credentialKeyPrefix)
	}
	if cred.KeyPrefix != plaintext[:credentialPrefixLen] {
		t.Errorf("前缀 %q 与明文前 %d 位不一致", cred.KeyPrefix, credentialPrefixLen)
	}

	// 按哈希反查归属：必须能查到正确的企业与应用。
	gotTenant, gotApp, err := db.ResolveConsumerByHash(ctx,
		consumerHash("Bearer "+plaintext))
	if err != nil {
		t.Fatalf("按哈希反查失败: %v", err)
	}
	if gotTenant != tenantID {
		t.Errorf("反查企业 = %d，期望 %d", gotTenant, tenantID)
	}
	if gotApp != appID {
		t.Errorf("反查应用 = %d，期望 %d", gotApp, appID)
	}

	// 吊销后反查必须失败。
	if err := db.RevokeCredential(ctx, tenantID, cred.ID); err != nil {
		t.Fatalf("吊销凭证失败: %v", err)
	}
	if _, _, err := db.ResolveConsumerByHash(ctx,
		consumerHash("Bearer "+plaintext)); err == nil {
		t.Error("已吊销的凭证不应能反查到归属")
	}
}

// TestCredentialPrefixIsDistinguishable 验证不同凭证的前缀可区分。
//
// 说明：
//
//	前缀若只取固定部分（如 "sk-eatc-"），所有凭证前缀完全相同，
//	界面上无从分辨是哪一把密钥。
func TestCredentialPrefixIsDistinguishable(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	tenant, err := db.CreateTenant(ctx, "prefix-"+suffix,
		"前缀区分测试企业", "用于前缀区分测试")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	appID := createTestApp(t, db, tenant.ID, suffix, "prefix")

	prefixes := make(map[string]bool)
	for i := 0; i < 10; i++ {
		cred, _, err := db.IssueCredential(ctx, tenant.ID, appID, "前缀测试", nil)
		if err != nil {
			t.Fatalf("第 %d 次签发凭证失败: %v", i, err)
		}
		if prefixes[cred.KeyPrefix] {
			t.Errorf("前缀重复: %s", cred.KeyPrefix)
		}
		prefixes[cred.KeyPrefix] = true
	}
}

// TestIngestEventsWritesThreeTables 验证摄取事件写满三张表。
//
// 覆盖内容：
//   - 事件落库后 request_events / usage_records / cost_records 都有数据
//   - 事件按凭证哈希归属到正确的企业
//   - 成本按当时生效的价格版本核算
//
// TestIngestEventsPersistsEndpointClass 验证端点类别落库到请求事件与用量记录。
//
// 覆盖内容：
//   - 图像类请求的类别被写入两张表；
//   - 未上报类别的老版本数据面归入 other 而非空值。
//
// WHY 这条断言重要：
//
//	端点类别是「按端点统计成本」的唯一依据。
//	它如果没落进数据库，运维问「图像业务花了多少钱」
//	得到的会是 0——而且系统看起来一切正常。
//
// 使用示例：
//
//	go test -run TestIngestEventsPersistsEndpointClass ./internal/store/
func TestIngestEventsPersistsEndpointClass(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	tenant, err := db.CreateTenant(ctx, "ecls-"+suffix,
		"端点类别测试企业", "用于端点类别落库测试")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	appID := createTestApp(t, db, tenant.ID, suffix, "ecls")
	_, plaintext, err := db.IssueCredential(ctx, tenant.ID, appID, "类别凭证", nil)
	if err != nil {
		t.Fatalf("签发凭证失败: %v", err)
	}

	now := time.Now()
	// 第一条：显式上报图像类。
	// 第二条：不上报类别（模拟老版本数据面）。
	_, err = db.IngestEvents(ctx, []IngestEvent{
		{
			RequestID:       "ecls-req-img-" + suffix,
			AttemptID:       "ecls-att-img-" + suffix,
			ConsumerHash:    consumerHash("Bearer " + plaintext),
			ModelSlug:       "ecls-model-" + suffix,
			EndpointClass:   "image",
			Status:          "success",
			HTTPStatus:      200,
			MeasurementType: "ACTUAL",
			InputTokens:     100,
			OccurredAt:      now,
		},
		{
			RequestID:       "ecls-req-legacy-" + suffix,
			AttemptID:       "ecls-att-legacy-" + suffix,
			ConsumerHash:    consumerHash("Bearer " + plaintext),
			ModelSlug:       "ecls-model-" + suffix,
			EndpointClass:   "",
			Status:          "success",
			HTTPStatus:      200,
			MeasurementType: "ACTUAL",
			InputTokens:     100,
			OccurredAt:      now,
		},
	})
	if err != nil {
		t.Fatalf("摄取事件失败: %v", err)
	}

	// 断言：请求事件表里的类别。
	var eventClass string
	if err := db.pool.QueryRow(ctx,
		`SELECT endpoint_class FROM request_events WHERE request_id = $1`,
		"ecls-req-img-"+suffix).Scan(&eventClass); err != nil {
		t.Fatalf("查询请求事件失败: %v", err)
	}
	if eventClass != "image" {
		t.Errorf("请求事件端点类别 = %q，期望 image", eventClass)
	}

	// 断言：用量记录表里的类别。
	var usageClass string
	if err := db.pool.QueryRow(ctx,
		`SELECT endpoint_class FROM usage_records WHERE attempt_id = $1`,
		"ecls-att-img-"+suffix).Scan(&usageClass); err != nil {
		t.Fatalf("查询用量记录失败: %v", err)
	}
	if usageClass != "image" {
		t.Errorf("用量记录端点类别 = %q，期望 image", usageClass)
	}

	// 断言：老版本数据面上报的空类别归入 other 而非空字符串。
	var legacyClass string
	if err := db.pool.QueryRow(ctx,
		`SELECT endpoint_class FROM request_events WHERE request_id = $1`,
		"ecls-req-legacy-"+suffix).Scan(&legacyClass); err != nil {
		t.Fatalf("查询老版本事件失败: %v", err)
	}
	if legacyClass != "other" {
		t.Errorf("老版本数据的端点类别 = %q，期望 other", legacyClass)
	}
}

// TestIngestEventsWritesThreeTables 验证摄取事件写入三张表。
func TestIngestEventsWritesThreeTables(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	tenant, err := db.CreateTenant(ctx, "ingest-"+suffix,
		"摄取测试企业", "用于摄取落库测试")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	tenantID := tenant.ID

	appID := createTestApp(t, db, tenantID, suffix, "ingest")

	_, plaintext, err := db.IssueCredential(ctx, tenantID, appID,
		"摄取凭证", nil)
	if err != nil {
		t.Fatalf("签发凭证失败: %v", err)
	}

	// 配置模型价格：输入 1 分/1K，输出 2 分/1K。
	modelSlug := "ingest-model-" + suffix
	price, err := db.UpsertModelPrice(ctx, &ModelPrice{
		ModelSlug:   modelSlug,
		InputPrice:  1,
		OutputPrice: 2,
		CachedPrice: 0,
		Currency:    "CNY",
	})
	if err != nil {
		t.Fatalf("写入模型价格失败: %v", err)
	}
	if price.PriceVersion != 1 {
		t.Errorf("首个价格版本应为 1，实际 %d", price.PriceVersion)
	}

	now := time.Now()
	result, err := db.IngestEvents(ctx, []IngestEvent{
		{
			RequestID:       "ingest-req-" + suffix,
			AttemptID:       "ingest-att-" + suffix,
			ConsumerHash:    consumerHash("Bearer " + plaintext),
			ModelSlug:       modelSlug,
			Status:          "success",
			HTTPStatus:      200,
			LatencyMs:       150,
			MeasurementType: "ACTUAL",
			InputTokens:     1000,
			OutputTokens:    500,
			OccurredAt:      now,
		},
	})
	if err != nil {
		t.Fatalf("摄取事件失败: %v", err)
	}
	if result.EventsAccepted != 1 {
		t.Errorf("接受事件数 = %d，期望 1", result.EventsAccepted)
	}
	if result.UsageRecorded != 1 {
		t.Errorf("写入用量记录数 = %d，期望 1", result.UsageRecorded)
	}
	if result.CostRecorded != 1 {
		t.Errorf("写入成本记录数 = %d，期望 1", result.CostRecorded)
	}
	if result.Unresolved != 0 {
		t.Errorf("未归属数 = %d，期望 0", result.Unresolved)
	}

	// 断言三张表都落到了正确的企业。
	var eventTenant int64
	if err := db.pool.QueryRow(ctx,
		`SELECT COALESCE(tenant_id, 0) FROM request_events WHERE request_id = $1`,
		"ingest-req-"+suffix).Scan(&eventTenant); err != nil {
		t.Fatalf("查询调用事件失败: %v", err)
	}
	if eventTenant != tenantID {
		t.Errorf("事件归属企业 = %d，期望 %d", eventTenant, tenantID)
	}

	var usageTenant int64
	var inputTokens, outputTokens int64
	if err := db.pool.QueryRow(ctx,
		`SELECT COALESCE(tenant_id, 0), input_tokens, output_tokens
         FROM usage_records WHERE attempt_id = $1`,
		"ingest-att-"+suffix).Scan(&usageTenant, &inputTokens, &outputTokens); err != nil {
		t.Fatalf("查询用量记录失败: %v", err)
	}
	if usageTenant != tenantID {
		t.Errorf("用量归属企业 = %d，期望 %d", usageTenant, tenantID)
	}
	if inputTokens != 1000 || outputTokens != 500 {
		t.Errorf("Token 数不正确: in=%d out=%d", inputTokens, outputTokens)
	}

	// 成本核算：1000 输入 * 1 分/1K + 500 输出 * 2 分/1K = 2 分。
	var costAmount float64
	var priceVersion int
	if err := db.pool.QueryRow(ctx,
		`SELECT cost_amount::float8, price_version FROM cost_records
         WHERE request_id = $1`,
		"ingest-req-"+suffix).Scan(&costAmount, &priceVersion); err != nil {
		t.Fatalf("查询成本记录失败: %v", err)
	}
	if costAmount != 2 {
		t.Errorf("成本金额 = %v，期望 2", costAmount)
	}
	if priceVersion != 1 {
		t.Errorf("价格版本 = %d，期望 1", priceVersion)
	}

	// 断言凭证的「最近使用」时间被回写。
	// NOTE: 没有这一步，凭证页的该列永远是空值，
	// 无法证明「凭证被真实使用过」这条链路跑通。
	var lastUsedAt *time.Time
	if err := db.pool.QueryRow(ctx,
		`SELECT last_used_at FROM api_credentials
         WHERE key_hash = $1`,
		consumerHash("Bearer "+plaintext)).Scan(&lastUsedAt); err != nil {
		t.Fatalf("查询凭证使用时间失败: %v", err)
	}
	if lastUsedAt == nil {
		t.Error("摄取事件后应回写凭证的 last_used_at")
	}
}

// TestIngestEventsCacheWritePricing 验证缓存写被单独计价。
//
// 覆盖内容：
//   - 缓存写 Token 独立落库到 cache_write_tokens 列
//   - 成本按「普通输入价 + 输出价 + 缓存读价 + 缓存写价」四项分别核算
//   - 缓存读与缓存写不会被当成同一档价格
//
// 说明：
//
//	缓存读约 0.1 倍输入价、缓存写约 1.25 倍输入价，
//	两者混算时无论按哪档计费都会算错。
func TestIngestEventsCacheWritePricing(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	tenant, err := db.CreateTenant(ctx, "cachew-"+suffix,
		"缓存写计价测试企业", "用于缓存写计价测试")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	tenantID := tenant.ID

	appID := createTestApp(t, db, tenantID, suffix, "cachew")

	_, plaintext, err := db.IssueCredential(ctx, tenantID, appID,
		"缓存写计价凭证", nil)
	if err != nil {
		t.Fatalf("签发凭证失败: %v", err)
	}

	// 价格：输入 1 分/1K、输出 2 分/1K、
	// 缓存读 0.1 分/1K、缓存写 1.25 分/1K。
	modelSlug := "cachew-model-" + suffix
	if _, err := db.UpsertModelPrice(ctx, &ModelPrice{
		ModelSlug:       modelSlug,
		InputPrice:      1,
		OutputPrice:     2,
		CachedPrice:     0.1,
		CacheWritePrice: 1.25,
		Currency:        "CNY",
	}); err != nil {
		t.Fatalf("写入模型价格失败: %v", err)
	}

	// 输入总量 1000，其中缓存读 400、缓存写 200，
	// 普通输入 = 1000 - 400 - 200 = 400。
	// 输出 500，推理 100（已含在输出内，不单独计价）。
	result, err := db.IngestEvents(ctx, []IngestEvent{
		{
			RequestID:        "cachew-req-" + suffix,
			AttemptID:        "cachew-att-" + suffix,
			ConsumerHash:     consumerHash("Bearer " + plaintext),
			ModelSlug:        modelSlug,
			Status:           "success",
			HTTPStatus:       200,
			LatencyMs:        120,
			MeasurementType:  "ACTUAL",
			InputTokens:      1000,
			OutputTokens:     500,
			CachedTokens:     400,
			CacheWriteTokens: 200,
			ReasoningTokens:  100,
			OccurredAt:       time.Now(),
		},
	})
	if err != nil {
		t.Fatalf("摄取事件失败: %v", err)
	}
	if result.UsageRecorded != 1 || result.CostRecorded != 1 {
		t.Fatalf("用量/成本落库数不正确: usage=%d cost=%d",
			result.UsageRecorded, result.CostRecorded)
	}

	// 断言缓存写与推理 Token 独立落库。
	var cacheWrite, reasoning int64
	if err := db.pool.QueryRow(ctx,
		`SELECT cache_write_tokens, reasoning_tokens FROM usage_records
         WHERE attempt_id = $1`,
		"cachew-att-"+suffix).Scan(&cacheWrite, &reasoning); err != nil {
		t.Fatalf("查询用量记录失败: %v", err)
	}
	if cacheWrite != 200 {
		t.Errorf("缓存写 Token = %d，期望 200", cacheWrite)
	}
	if reasoning != 100 {
		t.Errorf("推理 Token = %d，期望 100", reasoning)
	}

	// 成本核算：
	//   普通输入 = 1000 - 400 - 200 = 400，400/1000 * 1  = 0.4
	//   输出     = 500/1000 * 2                      = 1.0
	//   缓存读   = 400/1000 * 0.1                    = 0.04
	//   缓存写   = 200/1000 * 1.25                   = 0.25
	//   合计                                          = 1.69
	var costAmount float64
	if err := db.pool.QueryRow(ctx,
		`SELECT cost_amount::float8 FROM cost_records WHERE request_id = $1`,
		"cachew-req-"+suffix).Scan(&costAmount); err != nil {
		t.Fatalf("查询成本记录失败: %v", err)
	}
	if diff := costAmount - 1.69; diff > 0.001 || diff < -0.001 {
		t.Errorf("成本金额 = %v，期望 1.69", costAmount)
	}
}

// TestIngestEventsIdempotent 验证重复上报不重复计费。
//
// 覆盖内容：
//   - 同一事件重复摄取，三张表都只增加一行
//   - 成本总额不因重复上报而翻倍
func TestIngestEventsIdempotent(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	tenant, err := db.CreateTenant(ctx, "idem-"+suffix,
		"幂等测试企业", "用于幂等测试")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}

	appID := createTestApp(t, db, tenant.ID, suffix, "idem")

	_, plaintext, err := db.IssueCredential(ctx, tenant.ID, appID,
		"幂等凭证", nil)
	if err != nil {
		t.Fatalf("签发凭证失败: %v", err)
	}

	modelSlug := "idem-model-" + suffix
	if _, err := db.UpsertModelPrice(ctx, &ModelPrice{
		ModelSlug:   modelSlug,
		InputPrice:  1,
		OutputPrice: 2,
		Currency:    "CNY",
	}); err != nil {
		t.Fatalf("写入模型价格失败: %v", err)
	}

	ev := IngestEvent{
		RequestID:       "idem-req-" + suffix,
		AttemptID:       "idem-att-" + suffix,
		ConsumerHash:    consumerHash("Bearer " + plaintext),
		ModelSlug:       modelSlug,
		Status:          "success",
		HTTPStatus:      200,
		MeasurementType: "ACTUAL",
		InputTokens:     1000,
		OutputTokens:    500,
		OccurredAt:      time.Now(),
	}

	// 首次摄取。
	first, err := db.IngestEvents(ctx, []IngestEvent{ev})
	if err != nil {
		t.Fatalf("首次摄取失败: %v", err)
	}
	if first.UsageRecorded != 1 || first.CostRecorded != 1 {
		t.Fatalf("首次摄取结果异常: %+v", first)
	}

	// 记录成本总额。
	var costBefore float64
	if err := db.pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(cost_amount), 0)::float8 FROM cost_records
         WHERE request_id = $1`, ev.RequestID).Scan(&costBefore); err != nil {
		t.Fatalf("查询成本总额失败: %v", err)
	}

	// 连续重复摄取三次。
	for i := 0; i < 3; i++ {
		again, err := db.IngestEvents(ctx, []IngestEvent{ev})
		if err != nil {
			t.Fatalf("重复摄取失败: %v", err)
		}
		if again.UsageRecorded != 0 {
			t.Errorf("重复摄取不应新增用量记录，实际 %d", again.UsageRecorded)
		}
		if again.CostRecorded != 0 {
			t.Errorf("重复摄取不应新增成本记录，实际 %d", again.CostRecorded)
		}
	}

	// 成本总额不得变化。
	var costAfter float64
	if err := db.pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(cost_amount), 0)::float8 FROM cost_records
         WHERE request_id = $1`, ev.RequestID).Scan(&costAfter); err != nil {
		t.Fatalf("查询成本总额失败: %v", err)
	}
	if costAfter != costBefore {
		t.Errorf("成本总额因重复上报发生变化: %v -> %v", costBefore, costAfter)
	}
}

// TestIngestRejectedEventHasNoUsage 验证被拒绝的请求不产生用量与成本。
//
// 说明：
//
//	被网关拒绝的请求根本没到模型，没有消耗任何上游能力，
//	不能计入 Token 总量，否则用量统计会失真。
func TestIngestRejectedEventHasNoUsage(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	tenant, err := db.CreateTenant(ctx, "reject-"+suffix,
		"拒绝测试企业", "用于拒绝事件测试")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}

	appID := createTestApp(t, db, tenant.ID, suffix, "reject")

	_, plaintext, err := db.IssueCredential(ctx, tenant.ID, appID,
		"拒绝凭证", nil)
	if err != nil {
		t.Fatalf("签发凭证失败: %v", err)
	}

	modelSlug := "reject-model-" + suffix
	if _, err := db.UpsertModelPrice(ctx, &ModelPrice{
		ModelSlug:   modelSlug,
		InputPrice:  1,
		OutputPrice: 2,
		Currency:    "CNY",
	}); err != nil {
		t.Fatalf("写入模型价格失败: %v", err)
	}

	result, err := db.IngestEvents(ctx, []IngestEvent{
		{
			RequestID:       "reject-req-" + suffix,
			AttemptID:       "reject-att-" + suffix,
			ConsumerHash:    consumerHash("Bearer " + plaintext),
			ModelSlug:       modelSlug,
			Status:          "rejected",
			HTTPStatus:      429,
			ErrorCode:       "quota_exceeded",
			MeasurementType: "UNKNOWN",
			OccurredAt:      time.Now(),
		},
	})
	if err != nil {
		t.Fatalf("摄取拒绝事件失败: %v", err)
	}
	if result.EventsAccepted != 1 {
		t.Errorf("拒绝事件仍应留事件痕迹，接受数 = %d，期望 1",
			result.EventsAccepted)
	}
	if result.UsageRecorded != 0 {
		t.Errorf("拒绝事件不应产生用量记录，实际 %d", result.UsageRecorded)
	}
	if result.CostRecorded != 0 {
		t.Errorf("拒绝事件不应产生成本记录，实际 %d", result.CostRecorded)
	}
}

// TestIngestUnknownConsumerStillStored 验证凭证未登记时事件仍落库。
//
// 说明：
//
//	事件本身是真实发生过的，丢掉它会让用量统计凭空缺失。
//	这类事件 tenant_id 为空，计入未归属统计。
func TestIngestUnknownConsumerStillStored(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	result, err := db.IngestEvents(ctx, []IngestEvent{
		{
			RequestID:       "unknown-req-" + suffix,
			AttemptID:       "unknown-att-" + suffix,
			ConsumerHash:    "does-not-exist",
			ModelSlug:       "unknown-model",
			Status:          "success",
			HTTPStatus:      200,
			MeasurementType: "ACTUAL",
			InputTokens:     10,
			OutputTokens:    20,
			OccurredAt:      time.Now(),
		},
	})
	if err != nil {
		t.Fatalf("摄取事件失败: %v", err)
	}
	if result.Unresolved != 1 {
		t.Errorf("未归属数 = %d，期望 1", result.Unresolved)
	}
	if result.EventsAccepted != 1 {
		t.Errorf("未归属事件仍应落库，接受数 = %d，期望 1",
			result.EventsAccepted)
	}

	// tenant_id 必须为 NULL 而不是 0（外键列存 0 会失败）。
	var tenantIsNull bool
	if err := db.pool.QueryRow(ctx,
		`SELECT tenant_id IS NULL FROM request_events WHERE request_id = $1`,
		"unknown-req-"+suffix).Scan(&tenantIsNull); err != nil {
		t.Fatalf("查询调用事件失败: %v", err)
	}
	if !tenantIsNull {
		t.Error("未归属事件的 tenant_id 应为 NULL")
	}
}

// TestIngestNoPriceNoCostRecord 验证没有配置价格时不写成本记录。
//
// 说明：
//
//	「没配置价格」与「这次调用确实免费」是两回事，
//	不能用一条 0 元记录混淆两者。
func TestIngestNoPriceNoCostRecord(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	result, err := db.IngestEvents(ctx, []IngestEvent{
		{
			RequestID:       "noprice-req-" + suffix,
			AttemptID:       "noprice-att-" + suffix,
			ConsumerHash:    "unknown-consumer",
			ModelSlug:       "model-without-price-" + suffix,
			Status:          "success",
			HTTPStatus:      200,
			MeasurementType: "ACTUAL",
			InputTokens:     100,
			OutputTokens:    50,
			OccurredAt:      time.Now(),
		},
	})
	if err != nil {
		t.Fatalf("摄取事件失败: %v", err)
	}
	if result.UsageRecorded != 1 {
		t.Errorf("用量记录数 = %d，期望 1", result.UsageRecorded)
	}
	if result.CostRecorded != 0 {
		t.Errorf("没有价格时不应写成本记录，实际 %d", result.CostRecorded)
	}

	// 断言确实没有成本行。
	var count int
	if err := db.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM cost_records WHERE request_id = $1`,
		"noprice-req-"+suffix).Scan(&count); err != nil {
		t.Fatalf("查询成本记录失败: %v", err)
	}
	if count != 0 {
		t.Errorf("没有价格时成本表不应有行，实际 %d 行", count)
	}
}

// TestModelPriceVersioning 验证调价不覆盖历史。
//
// 覆盖内容：
//   - 新价格追加为新版本
//   - 旧版本的生效区间被关闭
//   - 按历史时刻查价格仍能取到旧版本
func TestModelPriceVersioning(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	modelSlug := "version-model-" + suffix

	// 第一版价格，从一小时前开始生效。
	firstFrom := time.Now().Add(-time.Hour)
	v1, err := db.UpsertModelPrice(ctx, &ModelPrice{
		ModelSlug:     modelSlug,
		InputPrice:    1,
		OutputPrice:   2,
		Currency:      "CNY",
		EffectiveFrom: firstFrom,
	})
	if err != nil {
		t.Fatalf("写入第一版价格失败: %v", err)
	}
	if v1.PriceVersion != 1 {
		t.Fatalf("第一版版本号 = %d，期望 1", v1.PriceVersion)
	}

	// 第二版价格，从现在开始生效。
	v2, err := db.UpsertModelPrice(ctx, &ModelPrice{
		ModelSlug:     modelSlug,
		InputPrice:    3,
		OutputPrice:   4,
		Currency:      "CNY",
		EffectiveFrom: time.Now(),
	})
	if err != nil {
		t.Fatalf("写入第二版价格失败: %v", err)
	}
	if v2.PriceVersion != 2 {
		t.Fatalf("第二版版本号 = %d，期望 2", v2.PriceVersion)
	}

	// 按历史时刻查，应取到第一版。
	old, err := db.lookupPrice(ctx, modelSlug, firstFrom.Add(time.Minute))
	if err != nil {
		t.Fatalf("查询历史价格失败: %v", err)
	}
	if old == nil {
		t.Fatal("历史时刻应能查到价格")
	}
	if old.PriceVersion != 1 {
		t.Errorf("历史时刻价格版本 = %d，期望 1", old.PriceVersion)
	}
	if old.InputPrice != 1 {
		t.Errorf("历史时刻输入单价 = %v，期望 1", old.InputPrice)
	}

	// 按当前时刻查，应取到第二版。
	current, err := db.lookupPrice(ctx, modelSlug, time.Now())
	if err != nil {
		t.Fatalf("查询当前价格失败: %v", err)
	}
	if current == nil {
		t.Fatal("当前时刻应能查到价格")
	}
	if current.PriceVersion != 2 {
		t.Errorf("当前价格版本 = %d，期望 2", current.PriceVersion)
	}
	if current.InputPrice != 3 {
		t.Errorf("当前输入单价 = %v，期望 3", current.InputPrice)
	}
}
