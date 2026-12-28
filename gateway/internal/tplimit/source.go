package tplimit

// 本文件实现策略规则的 HTTP 拉取源（控制面 → 数据面下发链路）。
//
// 与 quota/httpsource.go 同构：周期 GET 控制面的策略规则接口，
// 失败沿用旧快照（fail-safe）。规则来自可信来源（服务令牌鉴权的控制面），
// 解析时只做形态校验，不做语义裁决——语义决策在控制面合并阶段完成。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// PolicySource 周期拉取策略规则并热更新限流器。
type PolicySource struct {
	// endpoint 是规则接口完整 URL。
	endpoint string
	// token 是服务令牌（X-Eatc-Service-Token）。
	token string
	// client 是 HTTP 客户端。
	client *http.Client
	// lim 是限流器。
	lim *Limiter
	// log 是结构化日志器。
	log *slog.Logger
}

// policyEnvelope 是控制面统一响应信封。
type policyEnvelope struct {
	Code int            `json:"code"`
	Data *PolicyRuleset `json:"data"`
}

// NewPolicySource 创建策略规则拉取源。
//
// 参数说明：
//   - endpoint: [string] 规则接口完整 URL
//     （如 http://127.0.0.1:8081/api/v1/dataplane/policy-rules）
//   - token: [string] 服务令牌
//   - lim: [*Limiter] 限流器
//   - log: [*slog.Logger] 日志器
//
// 返回说明：
//   - [*PolicySource] 拉取源实例
func NewPolicySource(endpoint, token string, lim *Limiter, log *slog.Logger) *PolicySource {
	return &PolicySource{
		endpoint: endpoint,
		token:    token,
		client:   &http.Client{Timeout: 5 * time.Second},
		lim:      lim,
		log:      log,
	}
}

// Start 启动周期拉取。
//
// 参数说明：
//   - interval: [time.Duration] 轮询间隔，<= 0 时取 5 秒
//
// 返回说明：
//   - 无
//
// 说明：
//
//	启动即拉取一次 + 周期轮询；失败只告警不退出，
//	沿用旧快照继续服务（与额度规则源一致的 fail-safe）。
func (s *PolicySource) Start(interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	go func() {
		if err := s.Fetch(context.Background()); err != nil {
			s.log.Warn("TPM 限流规则首次拉取失败，沿用空规则（不限流）",
				"endpoint", s.endpoint, "error", err)
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			if err := s.Fetch(context.Background()); err != nil {
				s.log.Warn("TPM 限流规则拉取失败，沿用旧规则",
					"endpoint", s.endpoint, "error", err)
			}
		}
	}()
}

// Fetch 拉取一次规则并应用。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [error] 拉取或解析失败时的错误
//
// 异常情况：
//   - 非 200 响应 / 非 0 业务码 / 解析失败：返回错误，旧快照保留
func (s *PolicySource) Fetch(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.endpoint, nil)
	if err != nil {
		return fmt.Errorf("tplimit: 构造规则请求失败: %w", err)
	}
	req.Header.Set("X-Eatc-Service-Token", s.token)

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("tplimit: 规则请求失败: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	// 响应体上限：规则集来自控制面（可信来源），防御性限制仍要有。
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("tplimit: 读取规则响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("tplimit: 规则接口返回 %d: %s",
			resp.StatusCode, truncateLog(body))
	}

	var env policyEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("tplimit: 解析规则响应失败: %w", err)
	}
	if env.Code != 0 || env.Data == nil {
		return fmt.Errorf("tplimit: 规则接口业务码异常 code=%d", env.Code)
	}

	s.lim.ApplyRules(env.Data)
	s.log.Info("TPM 限流规则已从控制面热更新",
		"endpoint", s.endpoint,
		"revision", env.Data.Revision,
		"rules", len(env.Data.Rules))
	return nil
}

// truncateLog 截断响应体用于日志。
func truncateLog(b []byte) string {
	const max = 200
	if len(b) > max {
		return string(b[:max]) + "..."
	}
	return string(b)
}
