package quota

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// RemoteSource 从控制面拉取额度规则并热更新注册表。
//
// 这是「控制面 → 数据面下发链路」（PRD 缺口 #12）的数据面拉取端：
//   - 网关周期性 GET 控制面的额度规则接口（服务令牌鉴权）；
//   - 拉到的规则经 Registry.ApplyRules 整体替换快照；
//   - 拉取失败时保留旧快照继续服务（fail-safe），
//     并等待下一个周期重试。
//
// 为什么用拉取而不是控制面推送：
//   网关是无状态进程，拉取让网关重启、扩缩容都无需控制面感知；
//   5 秒级轮询延迟对预算热更新完全够用（预算不是毫秒级敏感操作）。
type RemoteSource struct {
	// endpoint 是规则接口完整 URL。
	endpoint string
	// token 是服务令牌（X-Eatc-Service-Token）。
	token string
	// client 是 HTTP 客户端。
	client *http.Client
	// reg 是规则注册表。
	reg *Registry
	// log 是结构化日志器。
	log *slog.Logger
}

// remoteBucket 是链桶的下发形态。
type remoteBucket struct {
	SubjectID string `json:"subject_id"`
	Limit     int64  `json:"limit"`
}

// remoteRule 是单条规则的下发形态。
//
// 说明：字段与 TenantRule 的 json 标签一致，
// 直接用 TenantRule 解码亦可，这里显式声明是为了
// 让「下发协议」有一个可读的文档锚点。
type remoteRule = TenantRule

// remoteRuleset 是规则集的下发形态。
type remoteRuleset struct {
	GeneratedAt time.Time    `json:"generated_at"`
	Revision    string       `json:"revision"`
	Rules       []*remoteRule `json:"rules"`
}

// remoteEnvelope 是控制面统一响应信封。
type remoteEnvelope struct {
	Code int            `json:"code"`
	Data *remoteRuleset `json:"data"`
}

// NewRemoteSource 创建 HTTP 规则源。
//
// 参数说明：
//   - endpoint: [string] 规则接口完整 URL
//     （如 http://127.0.0.1:8081/api/v1/dataplane/quota-rules）
//   - token: [string] 服务令牌，与控制面 ingest.service_token 一致
//   - reg: [*Registry] 规则注册表
//   - log: [*slog.Logger] 日志器
//
// 返回说明：
//   - [*RemoteSource] 规则源实例
func NewRemoteSource(endpoint, token string, reg *Registry, log *slog.Logger) *RemoteSource {
	return &RemoteSource{
		endpoint: endpoint,
		token:    token,
		client:   &http.Client{Timeout: 5 * time.Second},
		reg:      reg,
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
//	启动时立即拉取一次，之后按周期轮询。
//	拉取失败只告警不退出——控制面短暂不可用时网关
//	沿用旧规则继续服务，这正是 fail-safe 的意义。
func (s *RemoteSource) Start(interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	go func() {
		// 启动即拉取：让规则在首个请求到来前就绪。
		if err := s.Fetch(context.Background()); err != nil {
			s.log.Warn("额度规则首次拉取失败，沿用兜底规则",
				"endpoint", s.endpoint, "error", err)
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			if err := s.Fetch(context.Background()); err != nil {
				s.log.Warn("额度规则拉取失败，沿用旧规则",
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
func (s *RemoteSource) Fetch(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.endpoint, nil)
	if err != nil {
		return fmt.Errorf("quota: 构造规则请求失败: %w", err)
	}
	req.Header.Set("X-Eatc-Service-Token", s.token)

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("quota: 规则请求失败: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	// 响应体上限：规则集来自控制面（可信来源），
	// 但防御性限制仍要有，避免异常响应耗尽内存。
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("quota: 读取规则响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("quota: 规则接口返回 %d: %s", resp.StatusCode, truncateForLog(body))
	}

	var env remoteEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("quota: 解析规则响应失败: %w", err)
	}
	if env.Code != 0 || env.Data == nil {
		return fmt.Errorf("quota: 规则接口业务码异常 code=%d", env.Code)
	}

	// 转换为注册表规则并整体替换快照。
	rules := make([]*TenantRule, 0, len(env.Data.Rules))
	for _, r := range env.Data.Rules {
		if r == nil {
			continue
		}
		rules = append(rules, r)
	}
	s.reg.ApplyRules(rules, nil)
	s.log.Info("额度规则已从控制面热更新",
		"endpoint", s.endpoint,
		"revision", env.Data.Revision,
		"rules", len(rules))
	return nil
}

// truncateForLog 截断响应体用于日志。
func truncateForLog(b []byte) string {
	const max = 200
	if len(b) > max {
		return string(b[:max]) + "..."
	}
	return string(b)
}
