package routing

// 本文件实现路由规则的 HTTP 拉取源（控制面 → 数据面下发链路）。
//
// 与 tplimit/source.go、quota/httpsource.go 同构：周期 GET 控制面的
// 路由规则接口，失败沿用旧快照（fail-safe）。
// 规则来自可信来源（服务令牌鉴权的控制面），
// 解析时只做形态校验，不做语义裁决——语义决策在控制面装配阶段完成。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// Source 周期拉取路由规则并热更新路由表。
type Source struct {
	// endpoint 是规则接口完整 URL。
	endpoint string
	// token 是服务令牌（X-Eatc-Service-Token）。
	token string
	// client 是 HTTP 客户端。
	client *http.Client
	// table 是路由规则表。
	table *Table
	// log 是结构化日志器。
	log *slog.Logger
}

// envelope 是控制面统一响应信封。
type envelope struct {
	// Code 是业务码，0 表示成功。
	Code int `json:"code"`
	// Data 是规则集载荷。
	Data *Ruleset `json:"data"`
}

// NewSource 创建路由规则拉取源。
//
// 参数说明：
//   - endpoint: [string] 规则接口完整 URL
//     （如 http://127.0.0.1:8081/api/v1/dataplane/route-rules）
//   - token: [string] 服务令牌
//   - table: [*Table] 路由规则表
//   - log: [*slog.Logger] 日志器
//
// 返回说明：
//   - [*Source] 拉取源实例
func NewSource(endpoint, token string, table *Table, log *slog.Logger) *Source {
	return &Source{
		endpoint: endpoint,
		token:    token,
		client:   &http.Client{Timeout: 5 * time.Second},
		table:    table,
		log:      log,
	}
}

// Start 启动周期拉取。
//
// 参数说明：
//   - interval: [time.Duration] 轮询间隔，<= 0 时取 5 秒
//
// 说明：
//
//	启动即拉取一次 + 周期轮询；失败只告警不退出，
//	沿用旧快照继续服务（与其他规则源一致的 fail-safe）。
func (s *Source) Start(interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	go func() {
		if err := s.Fetch(context.Background()); err != nil {
			s.log.Warn("路由规则首次拉取失败，沿用空规则（按静态路由执行）",
				"endpoint", s.endpoint, "error", err)
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			if err := s.Fetch(context.Background()); err != nil {
				s.log.Warn("路由规则拉取失败，沿用旧规则",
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
func (s *Source) Fetch(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.endpoint, nil)
	if err != nil {
		return fmt.Errorf("routing: 构造规则请求失败: %w", err)
	}
	req.Header.Set("X-Eatc-Service-Token", s.token)

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("routing: 规则请求失败: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	// 响应体上限：规则集来自控制面（可信来源），防御性限制仍要有。
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("routing: 读取规则响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("routing: 规则接口返回 %d: %s",
			resp.StatusCode, truncateLog(body))
	}

	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("routing: 解析规则响应失败: %w", err)
	}
	if env.Code != 0 || env.Data == nil {
		return fmt.Errorf("routing: 规则接口业务码异常 code=%d", env.Code)
	}

	s.table.Apply(env.Data)
	s.log.Info("路由规则已从控制面热更新",
		"endpoint", s.endpoint,
		"revision", env.Data.Revision,
		"routes", len(env.Data.Routes))
	return nil
}

// truncateLog 截断响应体用于日志。
//
// 参数说明：
//   - b: []byte 响应体
//
// 返回说明：
//   - [string] 截断后的字符串
func truncateLog(b []byte) string {
	const max = 200
	if len(b) > max {
		return string(b[:max]) + "..."
	}
	return string(b)
}
