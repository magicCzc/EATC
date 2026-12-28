// Package alerter 提供控制面侧的告警评估后台任务与外部通知。
//
// 说明：
//
//	当前实现预算用量阈值预警（budget_usage）：
//	周期比对「主体当日加权 Token 用量」与「预算合并限额」，
//	超过规则阈值时写入 alerts 表（同规则同日去重），
//	并可通过 Webhook 把告警推送到外部系统（企业微信 / 钉钉 / 飞书等）。
package alerter

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// WebhookTimeout 是外发告警的单次请求超时。
//
// 说明：
//
//	10 秒对绝大多数内网 webhook 足够；
//	再长只会拖慢评估轮次，而评估轮次有固定周期。
const WebhookTimeout = 10 * time.Second

// WebhookPayload 是外发给外部系统的告警载荷。
//
// 说明：
//
//	字段命名对齐常见 IM 机器人协议（企业微信 / 钉钉 / 飞书），
//	三者都能从 title / content 字段取到可读文本。
type WebhookPayload struct {
	// Title 是告警标题。
	Title string `json:"title"`
	// Content 是告警正文。
	Content string `json:"content"`
	// Severity 是告警级别（info / warning / critical）。
	Severity string `json:"severity"`
	// TenantID 是租户 ID。
	TenantID int64 `json:"tenant_id"`
	// RuleID 是触发规则的 ID。
	RuleID int64 `json:"rule_id"`
	// Subject 是触发主体，形如 "organization/1"。
	Subject string `json:"subject"`
	// UsagePct 是用量占限额的比例。
	UsagePct int `json:"usage_pct"`
	// Timestamp 是告警产生时刻（RFC3339）。
	Timestamp string `json:"timestamp"`
}

// Notifier 负责把告警推送到外部 Webhook。
//
// 说明：
//
//	用接口而非具体类型，是为了能在测试里替换成替身，
//	避免单元测试真的发出网络请求。
type Notifier interface {
	// Notify 推送一条告警。
	//
	// 参数说明：
	//   - ctx: [context.Context] 上下文
	//   - payload: [WebhookPayload] 告警载荷
	//
	// 返回说明：
	//   - [error] 推送失败时的错误
	Notify(ctx context.Context, payload WebhookPayload) error
}

// WebhookNotifier 是基于 HTTP POST 的 Webhook 通知器。
type WebhookNotifier struct {
	// url 是接收地址。
	url string
	// client 是 HTTP 客户端。
	client *http.Client
	// secret 是签名密钥，用于校验消息来源（HMAC-SHA256）。
	//
	// 说明：
	//
	//	为空表示不签名。签名算法为
	//	signature = hex(HMAC-SHA256(secret, timestamp + "\n" + body))，
	//	放在 X-EATC-Signature 头里，供接收方校验。
	secret string
}

// NewWebhookNotifier 创建 Webhook 通知器。
//
// 参数说明：
//   - url: [string] 接收地址
//   - secret: [string] 签名密钥，空表示不签名
//   - timeout: [time.Duration] 单次请求超时，0 表示用默认 10 秒
//
// 返回说明：
//   - [*WebhookNotifier] 通知器实例
func NewWebhookNotifier(url, secret string, timeout time.Duration) *WebhookNotifier {
	if timeout <= 0 {
		timeout = WebhookTimeout
	}
	return &WebhookNotifier{
		url:    url,
		client: &http.Client{Timeout: timeout},
		secret: secret,
	}
}

// Notify 推送一条告警到 Webhook。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - payload: [WebhookPayload] 告警载荷
//
// 返回说明：
//   - [error] 推送失败时的错误
//
// 异常情况：
//
//   - 非 2xx 响应：返回错误，调用方只记日志不影响评估流程
//   - 网络超时：返回错误
//
// 说明：
//
//	推送失败不影响告警本身的落库——
//	告警已经在 alerts 表里，外发只是额外的通知渠道。
func (n *WebhookNotifier) Notify(ctx context.Context, payload WebhookPayload) error {
	if n.url == "" {
		return fmt.Errorf("webhook 地址未配置")
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("序列化告警载荷失败: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("构造 webhook 请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-EATC-Timestamp", payload.Timestamp)
	if n.secret != "" {
		req.Header.Set("X-EATC-Signature", signPayload(n.secret, payload.Timestamp, body))
	}

	resp, err := n.client.Do(req)
	if err != nil {
		return fmt.Errorf("发送 webhook 失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook 返回非成功状态码: %d", resp.StatusCode)
	}
	return nil
}

// signPayload 计算告警载荷的 HMAC-SHA256 签名。
//
// 参数说明：
//   - secret: [string] 签名密钥
//   - timestamp: [string] 时间戳字符串
//   - body: [[]byte] 请求体字节
//
// 返回说明：
//   - [string] 十六进制签名字符串
func signPayload(secret, timestamp string, body []byte) string {
	// 说明：签名覆盖「时间戳 + 换行 + 请求体」，
	// 时间戳参与签名可防止重放攻击。
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("\n"))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
