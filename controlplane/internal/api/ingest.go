package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// ingestHandler 处理数据面事件摄取与凭证、价格管理。
//
// 说明：
//
//	摄取接口与用户接口的鉴权方式不同：
//	  - 用户接口用 JWT + 权限码（操作者是人）
//	  - 摄取接口用服务令牌（上报方是网关组件，不是人）
//
//	两者分开的原因：网关不是「用户」，给它签发用户令牌会让
//	权限模型变脏；服务令牌是组件间认证，语义更准确也更安全。
type ingestHandler struct {
	// db 是数据库句柄。
	db *store.DB
	// log 是结构化日志器。
	log interface {
		Info(msg string, args ...any)
		Error(msg string, args ...any)
		Warn(msg string, args ...any)
	}
	// serviceToken 是数据面上报用的服务令牌。
	//
	// IMPORTANT: 用指针而不是值。
	// Server 在 NewServer 内部就完成了路由注册，
	// 而服务令牌是注册之后才通过 WithServiceToken 设置的。
	// 存值会把「注册那一刻」的空串固化下来，
	// 导致令牌永远校验不过、摄取入口形同虚设。
	serviceToken *string
}

// ingestRequest 是摄取接口的请求体。
type ingestRequest struct {
	// Events 是待摄取的事件列表。
	Events []ingestEventItem `json:"events"`
}

// ingestEventItem 是单条上报事件的传输格式。
type ingestEventItem struct {
	// RequestID 是逻辑请求 ID。
	RequestID string `json:"request_id"`
	// TraceID 是调用链 ID（W3C Trace Context），可为空。
	//
	// 说明：
	//
	//	同一业务链上的多个组件会带上同一个 trace_id，
	//	控制面据此把分散的请求事件聚合成一条可追溯的业务链。
	TraceID string `json:"trace_id"`
	// AttemptID 是单次尝试 ID。
	AttemptID string `json:"attempt_id"`
	// Consumer 是调用方凭证哈希（可带 "auth:" 前缀）。
	Consumer string `json:"consumer"`
	// AgentSlug 是调用方声明的智能体标识，可为空。
	//
	// 说明：
	//
	//	数据面不做智能体鉴权，只透传调用方在 X-Eatc-Agent 头
	//	里声明的 slug。控制面按 (租户, slug) 解析成注册表记录，
	//	解析不到就不写审计流水——声明了但没注册，等于没声明。
	AgentSlug string `json:"agent_slug"`
	// Model 是模型标识。
	Model string `json:"model"`
	// Class 是端点类别：chat / embedding / rerank / batch /
	// image / audio / moderation / other。
	//
	// WHY 需要这个维度：
	//	不同端点的计费口径完全不同——
	//	对话按 Token、图像按张、音频按秒。
	//	没有这一维度就无法回答「图像业务花了多少钱」。
	//
	// NOTE: 可为空（老版本数据面未上报），
	//	落库时归入 "other"，不丢事件。
	Class string `json:"class"`
	// Provider 是供应商标识。
	Provider string `json:"provider"`
	// Deployment 是部署名。
	Deployment string `json:"deployment"`
	// Status 是状态：success / failed / rejected。
	Status string `json:"status"`
	// HTTPStatus 是返回给业务方的状态码。
	HTTPStatus int `json:"http_status"`
	// LatencyMs 是整体耗时。
	LatencyMs int `json:"latency_ms"`
	// TTFTMs 是首字延迟。
	TTFTMs int `json:"ttft_ms"`
	// ErrorCode 是错误码。
	ErrorCode string `json:"error_code"`
	// AttemptCount 是尝试次数。
	AttemptCount int `json:"attempt_count"`
	// MeasurementType 是测量类型：ACTUAL / ESTIMATED / UNKNOWN。
	MeasurementType string `json:"measurement_type"`
	// InputTokens 是输入 Token 数（含缓存读与缓存写部分）。
	InputTokens int64 `json:"input_tokens"`
	// OutputTokens 是输出 Token 数。
	OutputTokens int64 `json:"output_tokens"`
	// CachedTokens 是缓存读（命中上游缓存）的输入 Token 数。
	CachedTokens int64 `json:"cached_tokens"`
	// CacheWriteTokens 是缓存写（新建上游缓存）的输入 Token 数。
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	// ReasoningTokens 是推理 Token 数（已含在 OutputTokens 内）。
	ReasoningTokens int64 `json:"reasoning_tokens"`
	// OccurredAt 是事件发生时刻（RFC3339）。
	OccurredAt string `json:"occurred_at"`
}

// handleIngest 接收数据面上报的事件并落库。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 请求体：
//   - events: [[]ingestEventItem] 事件列表
//
// 返回说明：
//   - [200] 摄取成功，返回落库统计
//   - [401] 服务令牌无效
//   - [422] 请求体格式不合法
func (h *ingestHandler) handleIngest(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")

	if !h.checkServiceToken(r) {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"服务令牌无效", requestID)
		return
	}

	var req ingestRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}
	if len(req.Events) == 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"events 不能为空", requestID)
		return
	}

	events := make([]store.IngestEvent, 0, len(req.Events))
	for _, item := range req.Events {
		ev, err := item.toStoreEvent()
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
				"事件字段不合法: "+err.Error(), requestID)
			return
		}
		events = append(events, *ev)
	}

	result, err := h.db.IngestEvents(r.Context(), events)
	if err != nil {
		h.log.Error("摄取用量事件失败", "error", err, "count", len(events))
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	h.log.Info("摄取用量事件完成",
		"accepted", result.EventsAccepted,
		"usage", result.UsageRecorded,
		"cost", result.CostRecorded,
		"unresolved", result.Unresolved)

	writeOK(w, requestID, result)
}

// toStoreEvent 把传输格式转换为存储层事件。
//
// 参数说明：
//   - item: [ingestEventItem] 传输格式事件
//
// 返回说明：
//   - [*store.IngestEvent] 存储层事件
//   - [error] 字段不合法时的错误
func (item ingestEventItem) toStoreEvent() (*store.IngestEvent, error) {
	if strings.TrimSpace(item.RequestID) == "" {
		return nil, errMissingField("request_id")
	}
	if strings.TrimSpace(item.AttemptID) == "" {
		return nil, errMissingField("attempt_id")
	}

	occurredAt := time.Now()
	if raw := strings.TrimSpace(item.OccurredAt); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, errInvalidField("occurred_at", raw)
		}
		occurredAt = parsed
	}

	return &store.IngestEvent{
		RequestID:    strings.TrimSpace(item.RequestID),
		TraceID:      strings.TrimSpace(item.TraceID),
		AttemptID:    strings.TrimSpace(item.AttemptID),
		ConsumerHash: strings.TrimSpace(item.Consumer),
		AgentSlug:    strings.TrimSpace(item.AgentSlug),
		ModelSlug:    strings.TrimSpace(item.Model),
		// 端点类别：空值归入 other，兼容不上报该字段的老版本数据面。
		EndpointClass:   store.NormalizeEndpointClass(item.Class),
		ProviderSlug:    strings.TrimSpace(item.Provider),
		DeploymentName:  strings.TrimSpace(item.Deployment),
		Status:          strings.TrimSpace(item.Status),
		HTTPStatus:      item.HTTPStatus,
		LatencyMs:       item.LatencyMs,
		TTFTMs:          item.TTFTMs,
		ErrorCode:       strings.TrimSpace(item.ErrorCode),
		AttemptCount:    item.AttemptCount,
		MeasurementType: strings.TrimSpace(item.MeasurementType),
		InputTokens:     item.InputTokens,
		OutputTokens:    item.OutputTokens,
		CachedTokens:    item.CachedTokens,
		// IMPORTANT: 缓存写与推理 Token 是独立维度，
		// 必须原样透传，缺失时按 0 处理（老版本网关不上报这两项）。
		CacheWriteTokens: item.CacheWriteTokens,
		ReasoningTokens:  item.ReasoningTokens,
		OccurredAt:       occurredAt,
	}, nil
}

// checkServiceToken 校验服务令牌。
//
// 参数说明：
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - [bool] 令牌是否有效
//
// 说明：
//
//	用恒定时间比较，避免通过响应时间差逐字节猜测令牌。
func (h *ingestHandler) checkServiceToken(r *http.Request) bool {
	token := ""
	if h.serviceToken != nil {
		token = *h.serviceToken
	}
	if token == "" {
		// 未配置服务令牌时禁用摄取入口，而不是放行所有请求。
		return false
	}
	provided := strings.TrimSpace(r.Header.Get("X-Eatc-Service-Token"))
	if provided == "" {
		return false
	}
	return subtle.ConstantTimeCompare(
		[]byte(provided), []byte(token),
	) == 1
}

// handleListCredentials 列出应用凭证。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 查询参数：
//   - tenant_id: [int64] 租户 ID
//   - application_id: [int64] 应用 ID
func (h *ingestHandler) handleListCredentials(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	tenantID, err := h.resolveIngestTenant(r, p)
	if err != nil {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权访问该企业数据", requestID)
		return
	}

	applicationID := int64(0)
	if raw := r.URL.Query().Get("application_id"); raw != "" {
		applicationID, err = strconv.ParseInt(raw, 10, 64)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
				"查询参数 application_id 不是合法整数", requestID)
			return
		}
	}

	creds, err := h.db.ListCredentials(r.Context(), tenantID, applicationID,
		queryLimit(r))
	if err != nil {
		h.log.Error("查询凭证列表失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, creds)
}

// handleIssueCredential 签发应用凭证。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 请求体：
//   - tenant_id: [int64] 目标租户
//   - application_id: [int64] 应用 ID
//   - name: [string] 凭证名称
//   - expires_at: [RFC3339] 过期时间，可为空
//
// 说明：
//
//	明文 Key 只在本次响应里返回一次，之后无法再取回。
func (h *ingestHandler) handleIssueCredential(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	var req struct {
		// TenantID 是目标租户。
		TenantID int64 `json:"tenant_id"`
		// ApplicationID 是应用 ID。
		ApplicationID int64 `json:"application_id"`
		// Name 是凭证名称。
		Name string `json:"name"`
		// ExpiresAt 是过期时间。
		ExpiresAt string `json:"expires_at"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}
	if req.ApplicationID == 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"application_id 必填", requestID)
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		req.Name = "默认凭证"
	}

	tenantID, err := h.resolveIngestTenant(r, p)
	if err != nil {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权在该企业下签发凭证", requestID)
		return
	}
	if req.TenantID > 0 {
		if !p.CanAccessTenant(req.TenantID) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				"无权在该企业下签发凭证", requestID)
			return
		}
		tenantID = req.TenantID
	}
	if tenantID == 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"签发凭证必须指定租户", requestID)
		return
	}

	// 先确认应用确实属于该企业，避免把凭证挂到别人的应用上。
	if err := h.db.EnsureApplication(r.Context(), tenantID, req.ApplicationID); err != nil {
		writeStoreError(w, err, h.log, requestID, "校验应用归属失败")
		return
	}

	var expiresAt *time.Time
	if raw := strings.TrimSpace(req.ExpiresAt); raw != "" {
		parsed, perr := time.Parse(time.RFC3339, raw)
		if perr != nil {
			writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
				"expires_at 不是合法时间", requestID)
			return
		}
		expiresAt = &parsed
	}

	cred, plaintext, err := h.db.IssueCredential(
		r.Context(), tenantID, req.ApplicationID, req.Name, expiresAt)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "签发凭证失败")
		return
	}

	h.auditIngest(r, p, tenantID, "credential.issue", "credential",
		strconv.FormatInt(cred.ID, 10), "")

	writeOK(w, requestID, map[string]any{
		"credential": cred,
		// 明文只出现这一次，客户端必须立即保存。
		"plaintext_key": plaintext,
	})
}

// handleRevokeCredential 吊销凭证。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - credential_id: [int64] 凭证 ID
func (h *ingestHandler) handleRevokeCredential(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	credentialID, err := strconv.ParseInt(r.PathValue("credential_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 credential_id 不是合法整数", requestID)
		return
	}

	tenantID, err := h.resolveIngestTenant(r, p)
	if err != nil {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权吊销该企业的凭证", requestID)
		return
	}

	if err := h.db.RevokeCredential(r.Context(), tenantID, credentialID); err != nil {
		writeStoreError(w, err, h.log, requestID, "吊销凭证失败")
		return
	}

	h.auditIngest(r, p, tenantID, "credential.revoke", "credential",
		strconv.FormatInt(credentialID, 10), "")
	writeOK(w, requestID, map[string]any{"revoked": true})
}

// handleRotateCredential 轮换凭证：吊销旧凭证并签发新凭证。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - 无（结果写入响应）
//
// 异常情况：
//   - 未认证：返回 401
//   - credential_id 非法：返回 422
//   - 无权操作该企业凭证：返回 403
//   - 凭证不存在：返回 404
//
// 说明：
//
//	与「先吊销、再签发」两次调用相比，本端点把两个动作放进同一事务，
//	避免中途失败留下「旧凭证已废、新凭证未发」的不可用窗口。
//
// IMPORTANT: 新凭证明文只在本次响应中出现一次，
//
//	系统内不留存明文——丢失后只能再次轮换。
func (h *ingestHandler) handleRotateCredential(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	credentialID, err := strconv.ParseInt(r.PathValue("credential_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 credential_id 不是合法整数", requestID)
		return
	}

	tenantID, err := h.resolveIngestTenant(r, p)
	if err != nil {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权轮换该企业的凭证", requestID)
		return
	}

	// 请求体可选：允许指定新名称与过期时间。
	//
	// NOTE: 解析失败不阻断——名称与过期时间都是可选增强项，
	// 空请求体走「沿用旧名称、长期有效」的默认轮换。
	var body struct {
		Name      string  `json:"name"`
		ExpiresAt *string `json:"expires_at"`
	}
	if r.Body != nil {
		dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
		if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
				"请求体不是合法 JSON", requestID)
			return
		}
	}

	var expiresAt *time.Time
	if body.ExpiresAt != nil {
		parsed, err := time.Parse(time.RFC3339, *body.ExpiresAt)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
				"expires_at 不是合法的 RFC3339 时间", requestID)
			return
		}
		expiresAt = &parsed
	}

	cred, plaintext, err := h.db.RotateCredential(
		r.Context(), tenantID, credentialID, body.Name, expiresAt)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "轮换凭证失败")
		return
	}

	h.auditIngest(r, p, tenantID, "credential.rotate", "credential",
		strconv.FormatInt(credentialID, 10), cred.KeyPrefix)

	// IMPORTANT: plaintext 只出现在这一个响应里。
	writeOK(w, requestID, map[string]any{
		"credential": cred,
		"plaintext":  plaintext,
	})
}

// handleListModelPrices 列出模型价格版本。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 查询参数：
//   - model: [string] 模型标识，空表示全部
func (h *ingestHandler) handleListModelPrices(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")

	prices, err := h.db.ListModelPrices(r.Context(),
		r.URL.Query().Get("model"), queryLimit(r))
	if err != nil {
		h.log.Error("查询模型价格失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, prices)
}

// handleUpsertModelPrice 追加模型价格版本。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 请求体：
//   - model: [string] 模型标识
//   - price_version: [int] 版本号，0 表示自动递增
//   - price_unit: [string] 计价单位
//   - input_price / output_price / cached_price / cache_write_price: [float64] 单价，单位「分」
//   - effective_from: [RFC3339] 生效时刻
//   - currency: [string] 币种
func (h *ingestHandler) handleUpsertModelPrice(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	var req struct {
		// Model 是模型标识（兼容字段名）。
		Model string `json:"model"`
		// ModelSlug 是模型标识（与凭证等其他接口统一的字段名）。
		ModelSlug string `json:"model_slug"`
		// PriceVersion 是版本号。
		PriceVersion int `json:"price_version"`
		// PriceUnit 是计价单位。
		PriceUnit string `json:"price_unit"`
		// InputPrice 是输入单价。
		InputPrice float64 `json:"input_price"`
		// OutputPrice 是输出单价。
		OutputPrice float64 `json:"output_price"`
		// CachedPrice 是缓存读单价。
		CachedPrice float64 `json:"cached_price"`
		// CacheWritePrice 是缓存写单价。
		//
		// NOTE: 通常约为输入价的 1.25 倍，
		//	与缓存读价（≈0.1 倍）必须分开配置。
		CacheWritePrice float64 `json:"cache_write_price"`
		// EffectiveFrom 是生效时刻。
		EffectiveFrom string `json:"effective_from"`
		// Currency 是币种。
		Currency string `json:"currency"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}
	// model 与 model_slug 都接受，取其一。
	// 说明：控制台前端统一用 model_slug，
	// 而早期脚本用 model，两者并存避免调用方踩坑。
	modelSlug := strings.TrimSpace(req.ModelSlug)
	if modelSlug == "" {
		modelSlug = strings.TrimSpace(req.Model)
	}
	if modelSlug == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"model_slug 必填", requestID)
		return
	}
	if req.InputPrice < 0 || req.OutputPrice < 0 ||
		req.CachedPrice < 0 || req.CacheWritePrice < 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"价格不能为负数", requestID)
		return
	}

	var effectiveFrom time.Time
	if raw := strings.TrimSpace(req.EffectiveFrom); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
				"effective_from 不是合法时间", requestID)
			return
		}
		effectiveFrom = parsed
	}

	price, err := h.db.UpsertModelPrice(r.Context(), &store.ModelPrice{
		ModelSlug:       modelSlug,
		PriceVersion:    req.PriceVersion,
		PriceUnit:       req.PriceUnit,
		InputPrice:      req.InputPrice,
		OutputPrice:     req.OutputPrice,
		CachedPrice:     req.CachedPrice,
		CacheWritePrice: req.CacheWritePrice,
		EffectiveFrom:   effectiveFrom,
		Currency:        req.Currency,
	})
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"写入价格失败: "+err.Error(), requestID)
		return
	}

	h.auditIngest(r, p, 0, "price.upsert", "model_price",
		price.ModelSlug, "version="+strconv.Itoa(price.PriceVersion))
	writeOK(w, requestID, price)
}

// resolveIngestTenant 解析目标租户。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - p: [*auth.Principal] 当前主体
//
// 返回说明：
//   - [int64] 租户 ID，0 表示不限
//   - [error] 无权访问时的错误
func (h *ingestHandler) resolveIngestTenant(
	r *http.Request,
	p *auth.Principal,
) (int64, error) {
	raw := r.URL.Query().Get("tenant_id")
	if raw == "" {
		if !p.IsPlatformAdmin() {
			return p.TenantID, nil
		}
		return 0, nil
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, err
	}
	if id != 0 && !p.CanAccessTenant(id) {
		return 0, errForbiddenTenant
	}
	return id, nil
}

// auditIngest 写入一条审计日志。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - p: [*auth.Principal] 操作者
//   - tenantID: [int64] 租户 ID
//   - action: [string] 操作动作
//   - resourceType: [string] 资源类型
//   - resourceID: [string] 资源 ID
//   - detail: [string] 详情
//
// 说明：
//
//	审计失败只记日志，不阻断业务响应。
func (h *ingestHandler) auditIngest(
	r *http.Request,
	p *auth.Principal,
	tenantID int64,
	action, resourceType, resourceID, detail string,
) {
	if err := h.db.WriteAuditLog(r.Context(), tenantID, p.UserID,
		p.Username, action, resourceType, resourceID, detail); err != nil {
		h.log.Warn("写入审计日志失败", "error", err, "action", action)
	}
}

// errMissingField 表示缺少必填字段。
type fieldError struct {
	// Field 是字段名。
	Field string
	// Value 是字段值。
	Value string
}

// Error 实现 error 接口。
func (e *fieldError) Error() string {
	if e.Value == "" {
		return "缺少必填字段: " + e.Field
	}
	return "字段不合法: " + e.Field + "=" + e.Value
}

// errMissingField 构造缺少字段错误。
//
// 参数说明：
//   - field: [string] 字段名
//
// 返回说明：
//   - [error] 错误对象
func errMissingField(field string) error {
	return &fieldError{Field: field}
}

// errInvalidField 构造字段值非法错误。
//
// 参数说明：
//   - field: [string] 字段名
//   - value: [string] 字段值
//
// 返回说明：
//   - [error] 错误对象
func errInvalidField(field, value string) error {
	return &fieldError{Field: field, Value: value}
}

// registerIngestRoutes 注册摄取与凭证、价格路由。
//
// 参数说明：
//   - mux: [*http.ServeMux] 路由表
//   - h: [*ingestHandler] 处理器
//   - tm: [*auth.TokenManager] 令牌管理器
func registerIngestRoutes(
	mux *http.ServeMux,
	h *ingestHandler,
	tm *auth.TokenManager,
	provider auth.StateProvider,
) {
	// 摄取入口用服务令牌，不走用户 JWT。
	mux.Handle("/api/v1/ingest/events", http.HandlerFunc(h.handleIngest))

	// 凭证与价格管理走用户 JWT + 权限码。
	guard := func(pattern, perm string, handler http.HandlerFunc) {
		mux.Handle(pattern,
			authenticate(tm, provider, requirePermission(perm, handler)))
	}

	guard("GET /api/v1/credentials", auth.PermCredentialRead,
		h.handleListCredentials)
	guard("POST /api/v1/credentials", auth.PermCredentialWrite,
		h.handleIssueCredential)
	guard("DELETE /api/v1/credentials/{credential_id}", auth.PermCredentialWrite,
		h.handleRevokeCredential)
	// 凭证轮换：同一事务内吊销旧凭证并签发新凭证。
	guard("POST /api/v1/credentials/{credential_id}/rotate", auth.PermCredentialWrite,
		h.handleRotateCredential)

	guard("GET /api/v1/model-prices", auth.PermConfigRead,
		h.handleListModelPrices)
	guard("POST /api/v1/model-prices", auth.PermConfigWrite,
		h.handleUpsertModelPrice)
}
