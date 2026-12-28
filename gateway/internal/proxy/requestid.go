package proxy

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// 请求标识体系说明
//
// 本文件实现三层 ID 语义，职责严格区分，不可混用：
//
//	request_id —— 逻辑请求级。一次 HTTP 请求只有一个，跨所有上游尝试保持稳定。
//	              仅用于观测、对账、日志关联，**不参与额度占用**。
//	attempt_id —— 单次尝试级。每打一次上游唯一，是额度预占与结算的幂等键。
//	consumer   —— 消费方标识（租户/令牌）。与 request_id 组合成幂等键。
//
// 为什么必须有 attempt_id：
//
//	网关遇到 429/5xx 会重试，同一个 request_id 会打上游多次。
//	若额度按 request_id 预占，第二次尝试命中幂等检查不扣额度，
//	但上游照样真实消耗 —— 账上记 1 倍、上游花 N 倍，静默超卖。
//	SDK 重试 3 次 × 网关重试 3 次，最多可放大 9 倍。
//
// 为什么幂等键要绑定 consumer：
//
//	client 可任意设置 x-request-id。若直接当幂等键，
//	重复提交同一个 id 就能反复获得"免费额度"。
//	绑定 consumer 后跨租户碰撞被消除，同租户内碰撞只能让攻击者
//	少扣自己的额度，因此仍需配合租户级配额上限兜底。

const (
	// HeaderRequestID 统一请求 ID 头。客户端可传入，服务端会沿用。
	HeaderRequestID = "x-request-id"

	// HeaderAttemptID 单次尝试 ID 头。由入口代理生成并回写。
	HeaderAttemptID = "x-attempt-id"

	// HeaderConsumer 消费方标识头。上游回写时用于关联。
	HeaderConsumer = "x-eatc-consumer"

	// HeaderQuotaRemaining 额度余量响应头（P6-2）。
	//
	// 取值口径：预占（reserve）时点扣减后的剩余额度；
	// 链式预算（多桶）时为「链上最紧桶」的余量（与拒绝语义同构）；
	// -1 表示该维度不限额；头部缺失表示本次请求未做额度预占
	// （额度层未启用或 Redis 故障放行）。
	//
	// 时序说明：额度结算发生在响应体写出之后，普通响应头放不下
	// 「结算后的精确值」，业界 X-RateLimit-Remaining 同样取预占时点，
	// 属已知且接受的近似口径。
	HeaderQuotaRemaining = "X-Eatc-Quota-Remaining"

	// maxIDLength ID 长度上限。ID 会进 Redis key，不限长会撑爆 key 空间。
	maxIDLength = 256

	// idempotencySeparator 幂等键分隔符。
	idempotencySeparator = "|"
)

// attemptCounter 进程内自增计数器，用于保证 attempt_id 在同一进程内唯一。
//
// 为什么不用纳秒时间戳：同一节点跨进程重启时系统时钟可能回拨，
// 导致生成的 attempt_id 重复，进而误判幂等命中。
var attemptCounter atomic.Uint64

// instanceSuffix 实例随机后缀。区分同机不同进程，避免多实例 attempt_id 碰撞。
var instanceSuffix = randomSuffix(4)

// RequestIDs 承载一次请求的完整标识集合。
type RequestIDs struct {
	// RequestID 逻辑请求 ID，跨所有尝试稳定。
	RequestID string

	// AttemptID 单次尝试 ID，每次调用上游唯一。
	AttemptID string

	// Consumer 消费方标识，用于构造幂等键。
	Consumer string

	// IdempotencyKey 额度预占的幂等键，格式为 consumer|attempt_id。
	IdempotencyKey string
}

// resolveRequestIDs 解析本次请求的标识集合。
//
// 参数说明：
// - r: [*http.Request] 请求
//
// 返回说明：
// - [RequestIDs] 标识集合
func resolveRequestIDs(r *http.Request) RequestIDs {
	consumer := resolveConsumer(r)
	requestID := resolveRequestID(r)
	attemptID := generateAttemptID()

	return RequestIDs{
		RequestID:     requestID,
		AttemptID:     attemptID,
		Consumer:      consumer,
		IdempotencyKey: consumer + idempotencySeparator + attemptID,
	}
}

// resolveRequestID 解析统一请求 ID。
//
// 优先级：
//  1. 客户端传入的 x-request-id —— 沿用以保证端到端可关联
//  2. 服务端生成
//
// 参数说明：
// - r: [*http.Request] 请求
//
// 返回说明：
// - [string] 请求 ID
func resolveRequestID(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get(HeaderRequestID)); v != "" {
		if len(v) > maxIDLength {
			v = v[:maxIDLength]
		}
		return sanitizeID(v)
	}
	return generateRequestID()
}

// resolveConsumer 解析消费方标识。
//
// 优先取调用方凭证（Authorization / X-Api-Key），回落客户端 IP。
// 凭证本身是敏感信息，此处只取其哈希前缀，避免明文进入日志与 Redis key。
//
// 参数说明：
// - r: [*http.Request] 请求
//
// 返回说明：
// - [string] 消费方标识
func resolveConsumer(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		return "auth:" + hashPrefix(auth)
	}
	if key := strings.TrimSpace(r.Header.Get("X-Api-Key")); key != "" {
		return "key:" + hashPrefix(key)
	}
	host := clientIP(r)
	if host == "" {
		return "anon"
	}
	return "ip:" + host
}

// clientIP 取客户端 IP。
//
// 参数说明：
// - r: [*http.Request] 请求
//
// 返回说明：
// - [string] IP 地址，取不到返回空串
func clientIP(r *http.Request) string {
	host, _, err := splitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// generateAttemptID 生成单次尝试 ID。
//
// 格式：req_<时间戳>_<实例后缀>_<计数器>
// 实例后缀区分进程，计数器保证同进程内单调唯一，
// 二者组合可避免时钟回拨导致的重复。
//
// 返回说明：
// - [string] 尝试 ID
func generateAttemptID() string {
	seq := attemptCounter.Add(1)
	return fmt.Sprintf("req_%s_%s_%d",
		time.Now().UTC().Format("20060102T150405"),
		instanceSuffix,
		seq)
}

// generateRequestID 生成带时间前缀的唯一请求 ID。
//
// 返回说明：
// - [string] 形如 "req_20261218T100000_ab12cd34ef" 的 ID
func generateRequestID() string {
	return fmt.Sprintf("req_%s_%s",
		time.Now().UTC().Format("20060102T150405"),
		randomSuffix(8))
}

// randomSuffix 生成指定字节长度的随机十六进制后缀。
//
// 参数说明：
// - n: [int] 字节数
//
// 返回说明：
// - [string] 十六进制字符串
func randomSuffix(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		// 极端情况下退化为时间戳，仍保证可关联。
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// hashPrefix 计算字符串的短哈希前缀，用于脱敏凭证。
//
// 参数说明：
// - s: [string] 原始字符串
//
// 返回说明：
// - [string] 16 位十六进制哈希
func hashPrefix(s string) string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "unknown"
	}
	// 用 FNV-1a 做稳定哈希，保证同一凭证每次得到相同标识，
	// 否则限流分桶会失效（每次都变成新桶）。
	return fmt.Sprintf("%x", fnv1a64(s))
}

// fnv1a64 计算 FNV-1a 64 位哈希。
//
// 参数说明：
// - s: [string] 原始字符串
//
// 返回说明：
// - [uint64] 哈希值
func fnv1a64(s string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	return h
}

// sanitizeID 清洗 ID 中的非法字符。
//
// 控制字符会破坏日志与 Redis key 的可读性，统一替换为下划线。
//
// 参数说明：
// - s: [string] 原始 ID
//
// 返回说明：
// - [string] 清洗后的 ID
func sanitizeID(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '_'
		}
		return r
	}, s)
}
