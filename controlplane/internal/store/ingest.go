package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// IngestEvent 是数据面上报的一条调用事件。
//
// 说明：
//
//	这是「数据面 → 控制面」上报通道的数据契约。
//	一条事件对应一次逻辑请求（request_id 唯一），
//	其中可能包含多次模型尝试（每次尝试一个 attempt_id）。
type IngestEvent struct {
	// RequestID 是逻辑请求 ID，全链路唯一。
	RequestID string
	// TraceID 是调用链 ID（W3C Trace Context），可为空。
	//
	// 说明：
	//
	//	同一条业务链上的多次调用共享同一个 trace_id，
	//	控制面据此把分散的请求事件聚合成一条可追溯的链路。
	TraceID string
	// AttemptID 是单次尝试 ID，同一请求内唯一。
	//
	// 说明：
	//
	//	网关每次向上游发起调用都会生成新的 attempt_id，
	//	Fallback 会产生多个 attempt_id，对应同��个 RequestID。
	AttemptID string
	// ConsumerHash 是调用方凭证哈希（不带 "auth:" 前缀）。
	//
	// 说明：
	//
	//	数据面只持有哈希不持有明文凭证，
	//	控制面据此反查租户归属。
	ConsumerHash string
	// AgentSlug 是调用方声明的智能体标识，可为空。
	//
	// 说明：
	//
	//	这是「声明式身份」：数据面不做智能体鉴权，
	//	只把调用方在 X-Eatc-Agent 头里声明的 slug 原样上报。
	//	控制面按 (tenant_id, slug) 到注册表解析成真实智能体——
	//	租户归属来自凭证（可信），slug 来自声明（需校验），
	//	两者合起来才构成可追溯的身份。
	AgentSlug string
	// ModelSlug 是模型标识。
	ModelSlug string
	// EndpointClass 是端点类别：chat / embedding / rerank / batch /
	// image / audio / moderation / other。
	//
	// WHY 需要这个维度：
	//	不同端点的计费口径不同（对话按 Token、图像按张、音频按秒），
	//	没有这一维度就无法按端点统计成本与用量。
	EndpointClass string
	// ProviderSlug 是供应商标识，可为空。
	ProviderSlug string
	// DeploymentName 是部署名，可为空。
	DeploymentName string
	// Status 是状态：success / failed / rejected。
	Status string
	// HTTPStatus 是最终返回给业务方的状态码。
	HTTPStatus int
	// LatencyMs 是整体耗时。
	LatencyMs int
	// TTFTMs 是首字延迟，0 表示非流式或未采集。
	TTFTMs int
	// ErrorCode 是错误码，成功时为空。
	ErrorCode string
	// AttemptCount 是该逻辑请求的尝试次数。
	AttemptCount int
	// MeasurementType 是用量测量类型：ACTUAL / ESTIMATED / UNKNOWN。
	MeasurementType string
	// InputTokens 是输入 Token 数。
	InputTokens int64
	// OutputTokens 是输出 Token 数。
	OutputTokens int64
	// CachedTokens 是缓存命中（读缓存）的输入 Token 数。
	CachedTokens int64
	// CacheWriteTokens 是写入上游缓存的输入 Token 数（缓存写）。
	//
	// NOTE: 与 CachedTokens 必须分开——
	//	两者单价不同（写缓存约为输入价的 1.25 倍，读缓存约为 0.1 倍），
	//	合并上报等于把两种价格混成一种。
	CacheWriteTokens int64
	// ReasoningTokens 是推理 Token 数。
	//
	// NOTE: 已包含在 OutputTokens 内，仅作观测，不重复计费。
	ReasoningTokens int64
	// OccurredAt 是事件发生时刻。
	OccurredAt time.Time
}

// IngestResult 是一次摄取的结果统计。
type IngestResult struct {
	// EventsAccepted 是成功落库的事件数。
	EventsAccepted int
	// UsageRecorded 是成功写入用量记录的行数。
	UsageRecorded int
	// CostRecorded 是成功写入成本记录的行数。
	CostRecorded int
	// Unresolved 是无法归属租户的事件数。
	//
	// 说明：
	//
	//	这类事件仍然落库，只是 tenant_id 为空，
	//	避免因为凭证未登记就丢数据。
	Unresolved int
}

// IngestEvents 把数据面上报的事件写入用量与成本表。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - events: [[]IngestEvent] 事件列表
//
// 返回说明：
//   - [IngestResult] 落库统计
//   - [error] 执行失败时的错误
//
// 异常情况：
//   - 事件列表为空：直接返回零值统计，不报错
//   - 事件缺少 request_id 或 attempt_id：跳过该条并计入未归属统计
//
// 说明：
//
//	幂等性由数据库唯一约束兜底：
//	  - request_events.request_id 唯一
//	  - usage_records.attempt_id 唯一
//	  - cost_records.usage_id 唯一
//
//	同一事件重复上报不会重复累加，
//	这正是 PRD「多组件重复上报时杜绝重复计费」的要求。
//
//	被网关拒绝的请求（限流、额度不足）没有消耗模型能力，
//	因此只写 request_events，不写 usage_records 与 cost_records——
//	否则用量统计会把「根本没调用模型」的请求算进 Token 总量。
func (d *DB) IngestEvents(
	ctx context.Context,
	events []IngestEvent,
) (*IngestResult, error) {
	result := &IngestResult{}
	if len(events) == 0 {
		return result, nil
	}

	for _, ev := range events {
		if strings.TrimSpace(ev.RequestID) == "" ||
			strings.TrimSpace(ev.AttemptID) == "" {
			result.Unresolved++
			continue
		}

		// 解析租户归属：凭证哈希是唯一依据。
		tenantID, subjectID, credentialID, err :=
			d.resolveIngestOwnerWithCredential(ctx, ev.ConsumerHash)
		if err != nil {
			// 归属解析失败不阻断落库——事件本身是真实发生过的，
			// 丢掉它会让用量统计凭空缺失。
			result.Unresolved++
		} else if credentialID > 0 {
			// 回写凭证最后使用时间。
			// NOTE: 失败不阻断——last_used_at 是展示用的辅助信息，
			// 不能因为它写失败就把真实用量事件丢掉。
			_ = d.TouchCredential(ctx, credentialID)
		}

		// 被拒绝的请求没有真实模型调用，只留事件痕迹。
		if isRejectedEvent(ev.Status) {
			if err := d.writeRequestEvent(ctx, ev, tenantID, subjectID); err != nil {
				return nil, err
			}
			// 被熔断拦下的调用恰恰最需要留痕：
			// 「谁在被禁用后还在尝试调用」正是熔断效果的证据。
			d.writeAgentAuditForEvent(ctx, ev, tenantID)
			result.EventsAccepted++
			continue
		}

		usageID, err := d.writeUsageRecord(ctx, ev, tenantID)
		if err != nil {
			return nil, err
		}
		if usageID > 0 {
			result.UsageRecorded++
		}

		if err := d.writeRequestEvent(ctx, ev, tenantID, subjectID); err != nil {
			return nil, err
		}
		// 审计流水与用量记录同批写入，保证「谁调了什么」与「花了多少」对得上。
		d.writeAgentAuditForEvent(ctx, ev, tenantID)
		result.EventsAccepted++

		if usageID > 0 {
			costID, err := d.writeCostRecord(ctx, usageID, ev, tenantID, subjectID)
			if err != nil {
				return nil, err
			}
			if costID > 0 {
				result.CostRecorded++
			}
		}
	}
	return result, nil
}

// writeAgentAuditForEvent 为一条事件补写智能体行为审计流水。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - ev: [IngestEvent] 事件
//   - tenantID: [int64] 企业 ID，0 表示未解析到
//
// 说明：
//
//	只有同时满足三个条件才写流水：
//	  1. 事件声明了 agent_slug；
//	  2. 租户归属解析成功（tenantID > 0）——
//	     否则不知道该挂到哪个租户的智能体上；
//	  3. 注册表里能查到该 (tenant_id, slug)——
//	     声明了但没注册的 slug 说明调用方在说谎或配置过期，
//	     这类事件写进审计表反而污染数据。
//
//	写流水失败不影响主流程：用量与成本才是计费依据，
//	审计留痕属于辅助信息，不能因为它写失败就把用量事件丢掉。
func (d *DB) writeAgentAuditForEvent(
	ctx context.Context,
	ev IngestEvent,
	tenantID int64,
) {
	slug := strings.TrimSpace(ev.AgentSlug)
	if slug == "" || tenantID <= 0 {
		return
	}

	agent, err := d.FindAgentBySlug(ctx, tenantID, slug)
	if err != nil || agent == nil {
		return
	}

	// 动作名按调用类型区分，让审计流水读起来像一份行为日志。
	action := "model_invoke"
	result := "success"
	switch {
	case isRejectedEvent(ev.Status):
		action = "model_invoke"
		result = "denied"
	case strings.EqualFold(strings.TrimSpace(ev.Status), "failed"):
		result = "failed"
	}

	detail := map[string]any{
		"model":       ev.ModelSlug,
		"provider":    ev.ProviderSlug,
		"deployment":  ev.DeploymentName,
		"http_status": ev.HTTPStatus,
		"error_code":  ev.ErrorCode,
	}

	entry := &AgentAuditLog{
		TenantID:  tenantID,
		AgentID:   agent.ID,
		RequestID: ev.RequestID,
		Action:    action,
		Resource:  ev.ModelSlug,
		Result:    result,
		Detail:    detail,
		LatencyMs: ev.LatencyMs,
	}
	if err := d.WriteAgentAuditLog(ctx, entry); err != nil {
		// NOTE: 审计写入失败只记录不阻断，
		// 用量与成本才是计费依据，不能因辅助信息失败而丢事件。
		return
	}
}

// isRejectedEvent 判断事件是否属于「被网关拒绝」。
//
// 参数说明：
//   - status: [string] 事件状态
//
// 返回说明：
//   - [bool] 是否为 rejected
//
// 说明：
//
//	被拒绝的请求在到达模型之前就返回了，
//	没有产生任何上游调用，因此不计入用量与成本。
func isRejectedEvent(status string) bool {
	return strings.EqualFold(strings.TrimSpace(status), "rejected")
}

// resolveIngestOwnerWithCredential 解析事件归属，并返回命中的凭证 ID。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - consumerHash: [string] 凭证哈希
//
// 返回说明：
//   - [int64] 企业 ID，0 表示未解析到
//   - [int64] 应用 ID，0 表示未解析到
//   - [int64] 凭证 ID，0 表示未解析到
//   - [error] 解析失败时的错误
func (d *DB) resolveIngestOwnerWithCredential(
	ctx context.Context,
	consumerHash string,
) (int64, int64, int64, error) {
	hash := strings.TrimSpace(consumerHash)
	if hash == "" {
		return 0, 0, 0, ErrCredentialNotFound
	}
	// 兼容数据面可能带上 "auth:" 前缀的情况。
	hash = strings.TrimPrefix(hash, "auth:")

	return d.resolveCredentialByHash(ctx, hash)
}

// writeUsageRecord 写入单次模型调用的用量记录。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - ev: [IngestEvent] 事件
//   - tenantID: [int64] 企业 ID，0 表示未解析到
//
// 返回说明：
//   - [int64] 写入的 usage_records 主键，0 表示该事件此前已入库
//   - [error] 执行失败时的错误
func (d *DB) writeUsageRecord(
	ctx context.Context,
	ev IngestEvent,
	tenantID int64,
) (int64, error) {
	measurement := strings.ToUpper(strings.TrimSpace(ev.MeasurementType))
	switch measurement {
	case "ACTUAL", "ESTIMATED", "UNKNOWN":
	default:
		// 未知取值一律降级为 UNKNOWN，绝不把不明来源的数据当实际值入库。
		measurement = "UNKNOWN"
	}
	if measurement == "UNKNOWN" {
		// 测量类型未知时 Token 数没有意义，置零而不是保留来路不明的数值。
		ev.InputTokens = 0
		ev.OutputTokens = 0
		ev.CachedTokens = 0
		ev.CacheWriteTokens = 0
		ev.ReasoningTokens = 0
	}

	// IMPORTANT: 端点类别在存储层再次归一化。
	//	入库是最后一道闸门，不能假设上游已归一化——
	//	空值会直接撞上数据库的 CHECK 约束，导致整条事件被拒。
	endpointClass := NormalizeEndpointClass(ev.EndpointClass)

	const insert = `
INSERT INTO usage_records (
    request_id, attempt_id, tenant_id, model_slug, endpoint_class,
    provider_slug, deployment_name, measurement_type,
    input_tokens, output_tokens, cached_tokens,
    cache_write_tokens, reasoning_tokens, latency_ms,
    http_status, error_code, occurred_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
ON CONFLICT (attempt_id) DO NOTHING
RETURNING id`

	var id int64
	err := d.pool.QueryRow(ctx, insert,
		ev.RequestID, ev.AttemptID, nullableID(tenantID), ev.ModelSlug,
		endpointClass,
		ev.ProviderSlug, ev.DeploymentName, measurement,
		ev.InputTokens, ev.OutputTokens, ev.CachedTokens,
		ev.CacheWriteTokens, ev.ReasoningTokens,
		ev.LatencyMs, ev.HTTPStatus, ev.ErrorCode, ev.OccurredAt,
	).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// 唯一约束命中说明该尝试此前已入库，属正常幂等场景。
			return 0, nil
		}
		return 0, fmt.Errorf("写入用量记录失败: %w", err)
	}
	return id, nil
}

// writeRequestEvent 写入逻辑请求事件。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - ev: [IngestEvent] 事件
//   - tenantID: [int64] 企业 ID，0 表示未解析到
//   - subjectID: [int64] 应用 ID，0 表示未解析到
//
// 返回说明：
//   - [error] 执行失败时的错误
func (d *DB) writeRequestEvent(
	ctx context.Context,
	ev IngestEvent,
	tenantID int64,
	subjectID int64,
) error {
	status := strings.ToLower(strings.TrimSpace(ev.Status))
	switch status {
	case "success", "failed", "rejected":
	default:
		status = "failed"
	}

	attemptCount := ev.AttemptCount
	if attemptCount < 1 {
		attemptCount = 1
	}

	subjectType := ""
	if subjectID > 0 {
		subjectType = "application"
	}

	// IMPORTANT: 端点类别在存储层再次归一化。
	//	入库是最后一道闸门，不能假设上游已归一化——
	//	空值会直接撞上数据库的 CHECK 约束，导致整条事件被拒。
	endpointClass := NormalizeEndpointClass(ev.EndpointClass)

	// IMPORTANT: 用 UPSERT 而非 INSERT。
	// 同一 request_id 可能因重试或多组件上报而多次到达，
	// 唯一约束保证只有一行，冲突时更新为「更完整」的那份信息。
	const upsert = `
INSERT INTO request_events (
    request_id, trace_id, tenant_id, subject_type, subject_id,
    model_slug, endpoint_class, attempt_count, status, http_status,
    latency_ms, ttft_ms, error_code, occurred_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
ON CONFLICT (request_id) DO UPDATE SET
    attempt_count = GREATEST(request_events.attempt_count, EXCLUDED.attempt_count),
    status        = EXCLUDED.status,
    http_status   = EXCLUDED.http_status,
    latency_ms    = GREATEST(request_events.latency_ms, EXCLUDED.latency_ms),
    ttft_ms       = GREATEST(request_events.ttft_ms, EXCLUDED.ttft_ms),
    error_code    = EXCLUDED.error_code,
    model_slug    = CASE WHEN EXCLUDED.model_slug <> ''
                         THEN EXCLUDED.model_slug ELSE request_events.model_slug END,
    endpoint_class = CASE WHEN EXCLUDED.endpoint_class <> ''
                          THEN EXCLUDED.endpoint_class
                          ELSE request_events.endpoint_class END,
    tenant_id     = COALESCE(EXCLUDED.tenant_id, request_events.tenant_id),
    subject_id    = GREATEST(request_events.subject_id, EXCLUDED.subject_id),
    subject_type  = CASE WHEN EXCLUDED.subject_type <> ''
                         THEN EXCLUDED.subject_type ELSE request_events.subject_type END,
    trace_id      = CASE WHEN EXCLUDED.trace_id <> ''
                         THEN EXCLUDED.trace_id ELSE request_events.trace_id END`

	_, err := d.pool.Exec(ctx, upsert,
		ev.RequestID, ev.TraceID, nullableID(tenantID), subjectType, subjectID,
		ev.ModelSlug, endpointClass, attemptCount, status, ev.HTTPStatus,
		ev.LatencyMs, ev.TTFTMs, ev.ErrorCode, ev.OccurredAt,
	)
	if err != nil {
		return fmt.Errorf("写入请求事件失败: %w", err)
	}
	return nil
}

// writeCostRecord 按生效价格核算成本并落库。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - usageID: [int64] 用量记录主键
//   - ev: [IngestEvent] 事件
//   - tenantID: [int64] 企业 ID，0 表示未解析到
//   - subjectID: [int64] 应用 ID，0 表示未解析到
//
// 返回说明：
//   - [int64] 写入的成本记录主键，0 表示未核算
//   - [error] 执行失败时的错误
//
// 说明：
//
//	没有匹配到生效价格时不写成本记录，
//	而不是写一条金额为 0 的记录——
//	「没配置价格」和「这次调用确实免费」是两回事，不能混为一谈。
//
//	同理，测量类型为 UNKNOWN 时也不写成本记录：
//	被网关拒绝的请求（限流、额度不足）根本没到模型，
//	没有产生任何计费用量；上游成功但没回 usage 的请求则用量未知。
//	这两种情况写一条 0 元记录，只会让成本台账被无意义的行污染。
func (d *DB) writeCostRecord(
	ctx context.Context,
	usageID int64,
	ev IngestEvent,
	tenantID int64,
	subjectID int64,
) (int64, error) {
	// 测量类型未知 = 没有可信的计费依据，不核算成本。
	if strings.EqualFold(strings.TrimSpace(ev.MeasurementType), "UNKNOWN") {
		return 0, nil
	}

	price, err := d.lookupPrice(ctx, ev.ModelSlug, ev.OccurredAt)
	if err != nil {
		return 0, err
	}
	if price == nil {
		return 0, nil
	}

	// 输入与输出按各自单价计费，缓存读写各按自己的缓存价计费。
	//
	// IMPORTANT: 缓存读与缓存写都是「输入的一部分」，
	//	所以要用「输入 Token 减去缓存读、减去缓存写」
	//	作为按普通输入价计费的部分。
	//
	//	生活化比喻：一次请求的输入相当于「去超市结账」，
	//	普通商品按原价、会员商品按会员价、
	//	代存柜按寄存费——三类商品各有各的价，
	//	混算就会算错。
	billableInput := ev.InputTokens - ev.CachedTokens - ev.CacheWriteTokens
	if billableInput < 0 {
		billableInput = 0
	}

	// 单价单位是「分 / 每 1K Token」，Token 数除以 1000 得到计费单位数。
	//
	// NOTE: 推理 Token 已包含在输出 Token 内，不单独计价——
	//	否则等于对同一批 Token 收两次钱。
	amount := float64(billableInput)/1000.0*price.InputPrice +
		float64(ev.OutputTokens)/1000.0*price.OutputPrice +
		float64(ev.CachedTokens)/1000.0*price.CachedPrice +
		float64(ev.CacheWriteTokens)/1000.0*price.CacheWritePrice
	if amount < 0 {
		amount = 0
	}

	subjectType := ""
	if subjectID > 0 {
		subjectType = "application"
	}

	const insert = `
INSERT INTO cost_records (
    usage_id, request_id, tenant_id, subject_type, subject_id,
    model_slug, price_version, cost_amount, currency, occurred_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (usage_id) DO UPDATE SET
    cost_amount = EXCLUDED.cost_amount,
    price_version = EXCLUDED.price_version
RETURNING id`

	var id int64
	err = d.pool.QueryRow(ctx, insert,
		usageID, ev.RequestID, nullableID(tenantID), subjectType, subjectID,
		ev.ModelSlug, price.PriceVersion, amount, price.Currency, ev.OccurredAt,
	).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("写入成本记录失败: %w", err)
	}
	return id, nil
}

// nullableID 把「未解析到」的主键转换成 SQL NULL。
//
// 参数说明：
//   - id: [int64] 主键值，0 表示未解析到
//
// 返回说明：
//   - [any] id 为 0 时返回 nil（写入 NULL），否则返回原值
//
// 说明：
//
//	tenant_id 是外键列，存 0 会因为不存在该租户而触发外键约束失败，
//	语义上「未归属」应该是 NULL 而不是 0。
func nullableID(id int64) any {
	if id <= 0 {
		return nil
	}
	return id
}

// ModelPrice 是模型价格版本。
type ModelPrice struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// ModelSlug 是模型标识。
	ModelSlug string `json:"model_slug"`
	// PriceVersion 是价格版本号。
	PriceVersion int `json:"price_version"`
	// PriceUnit 是计价单位：per_1k_tokens / per_1m_tokens / per_call。
	PriceUnit string `json:"price_unit"`
	// InputPrice 是输入单价，单位「分」。
	InputPrice float64 `json:"input_price"`
	// OutputPrice 是输出单价，单位「分」。
	OutputPrice float64 `json:"output_price"`
	// CachedPrice 是缓存读（命中上游缓存）单价，单位「分」。
	CachedPrice float64 `json:"cached_price"`
	// CacheWritePrice 是缓存写（新建上游缓存）单价，单位「分」。
	//
	// NOTE: 通常约为输入价的 1.25 倍，与缓存读价（≈0.1 倍）并列。
	CacheWritePrice float64 `json:"cache_write_price"`
	// Currency 是币种。
	Currency string `json:"currency"`
	// EffectiveFrom 是生效时刻。
	EffectiveFrom time.Time `json:"effective_from"`
	// EffectiveTo 是失效时刻，为空表示当前生效。
	EffectiveTo *time.Time `json:"effective_to"`
}

// lookupPrice 查找某时刻生效的价格版本。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - modelSlug: [string] 模型标识
//   - at: [time.Time] 事件发生时刻
//
// 返回说明：
//   - [*ModelPrice] 生效价格，没有匹配时返回 nil
//   - [error] 查询失败时的错误
//
// 说明：
//
//	按发生时刻取当时的生效版本，而不是取最新版本，
//	这样调价后历史成本仍能按当时价格准确重算（PRD M08 要求）。
func (d *DB) lookupPrice(
	ctx context.Context,
	modelSlug string,
	at time.Time,
) (*ModelPrice, error) {
	if strings.TrimSpace(modelSlug) == "" {
		return nil, nil
	}

	const query = `
SELECT id, model_slug, price_version, price_unit,
       input_price::float8, output_price::float8, cached_price::float8,
       cache_write_price::float8,
       currency, effective_from, effective_to
FROM model_prices
WHERE model_slug = $1
  AND effective_from <= $2
  AND (effective_to IS NULL OR effective_to > $2)
ORDER BY effective_from DESC, price_version DESC
LIMIT 1`

	price := &ModelPrice{}
	err := d.pool.QueryRow(ctx, query, modelSlug, at).Scan(
		&price.ID, &price.ModelSlug, &price.PriceVersion, &price.PriceUnit,
		&price.InputPrice, &price.OutputPrice, &price.CachedPrice,
		&price.CacheWritePrice,
		&price.Currency, &price.EffectiveFrom, &price.EffectiveTo,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("查询模型价格失败: %w", err)
	}
	return price, nil
}

// ListModelPrices 列出模型价格版本。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - modelSlug: [string] 模型标识，空表示全部模型
//   - limit: [int] 返回条数上限
//
// 返回说明：
//   - [[]ModelPrice] 价格版本列表
//   - [error] 查询失败时的错误
func (d *DB) ListModelPrices(
	ctx context.Context,
	modelSlug string,
	limit int,
) ([]ModelPrice, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	const query = `
SELECT id, model_slug, price_version, price_unit,
       input_price::float8, output_price::float8, cached_price::float8,
       cache_write_price::float8,
       currency, effective_from, effective_to
FROM model_prices
WHERE ($1 = '' OR model_slug = $1)
ORDER BY model_slug, price_version DESC
LIMIT $2`

	rows, err := d.pool.Query(ctx, query, strings.TrimSpace(modelSlug), limit)
	if err != nil {
		return nil, fmt.Errorf("查询模型价格列表失败: %w", err)
	}
	defer rows.Close()

	result := make([]ModelPrice, 0, 16)
	for rows.Next() {
		var p ModelPrice
		if err := rows.Scan(
			&p.ID, &p.ModelSlug, &p.PriceVersion, &p.PriceUnit,
			&p.InputPrice, &p.OutputPrice, &p.CachedPrice,
			&p.CacheWritePrice,
			&p.Currency, &p.EffectiveFrom, &p.EffectiveTo,
		); err != nil {
			return nil, fmt.Errorf("扫描模型价格记录失败: %w", err)
		}
		result = append(result, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历模型价格记录失败: %w", err)
	}
	return result, nil
}

// UpsertModelPrice 追加模型的新价格版本。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - price: [ModelPrice] 价格信息，PriceVersion 为 0 表示自动递增
//
// 返回说明：
//   - [*ModelPrice] 写入后的价格版本
//   - [error] 执行失败时的错误
//
// 说明：
//
//	调价不覆盖历史：新版本追加，旧版本的 effective_to 被置为新版本生效时刻，
//	历史成本仍可按当时价格准确重算。
func (d *DB) UpsertModelPrice(
	ctx context.Context,
	price *ModelPrice,
) (*ModelPrice, error) {
	if price == nil || strings.TrimSpace(price.ModelSlug) == "" {
		return nil, fmt.Errorf("模型标识不能为空")
	}
	if price.PriceUnit == "" {
		price.PriceUnit = "per_1k_tokens"
	}
	switch price.PriceUnit {
	case "per_1k_tokens", "per_1m_tokens", "per_call":
	default:
		return nil, fmt.Errorf("不支持的计价单位: %s", price.PriceUnit)
	}
	if price.Currency == "" {
		price.Currency = "CNY"
	}
	if price.EffectiveFrom.IsZero() {
		price.EffectiveFrom = time.Now()
	}

	// 自动分配版本号：取当前最大版本 +1。
	if price.PriceVersion <= 0 {
		const maxQuery = `
SELECT COALESCE(MAX(price_version), 0) + 1
FROM model_prices WHERE model_slug = $1`
		if err := d.pool.QueryRow(ctx, maxQuery, price.ModelSlug).
			Scan(&price.PriceVersion); err != nil {
			return nil, fmt.Errorf("计算价格版本号失败: %w", err)
		}
	}

	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("开启价格事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 关闭上一个版本的生效区间。
	const closePrev = `
UPDATE model_prices
SET effective_to = $2
WHERE model_slug = $1 AND price_version = $3 AND effective_to IS NULL`
	if _, err := tx.Exec(ctx, closePrev,
		price.ModelSlug, price.EffectiveFrom, price.PriceVersion-1); err != nil {
		return nil, fmt.Errorf("关闭历史价格版本失败: %w", err)
	}

	const insert = `
INSERT INTO model_prices (
    model_slug, price_version, price_unit,
    input_price, output_price, cached_price, cache_write_price,
    effective_from, effective_to, currency
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULL, $9)
ON CONFLICT (model_slug, price_version) DO UPDATE SET
    price_unit        = EXCLUDED.price_unit,
    input_price       = EXCLUDED.input_price,
    output_price      = EXCLUDED.output_price,
    cached_price      = EXCLUDED.cached_price,
    cache_write_price = EXCLUDED.cache_write_price,
    effective_from    = EXCLUDED.effective_from,
    currency          = EXCLUDED.currency
RETURNING id, effective_from`

	out := &ModelPrice{}
	err = tx.QueryRow(ctx, insert,
		price.ModelSlug, price.PriceVersion, price.PriceUnit,
		price.InputPrice, price.OutputPrice, price.CachedPrice,
		price.CacheWritePrice,
		price.EffectiveFrom, price.Currency,
	).Scan(&out.ID, &out.EffectiveFrom)
	if err != nil {
		return nil, fmt.Errorf("写入模型价格失败: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("提交价格事务失败: %w", err)
	}

	out.ModelSlug = price.ModelSlug
	out.PriceVersion = price.PriceVersion
	out.PriceUnit = price.PriceUnit
	out.InputPrice = price.InputPrice
	out.OutputPrice = price.OutputPrice
	out.CachedPrice = price.CachedPrice
	out.CacheWritePrice = price.CacheWritePrice
	out.Currency = price.Currency
	return out, nil
}
