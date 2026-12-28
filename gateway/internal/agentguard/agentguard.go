// Package agentguard 实现网关入口的智能体熔断（PRD 缺口：禁用状态网关不知情）。
//
// 背景（治理能力的真实缺口）：
//
//	控制台的智能体注册表里有「禁用」按钮，
//	但网关此前完全不知道智能体这件事——
//	运维在界面上禁用了一个智能体，业务侧照样能调通。
//	界面上有「熔断」两个字，行为上没有任何熔断效果，
//	这是比「没有这个功能」更糟的状态：它会让治理者误以为已经生效。
//
// 本包补上这一环：入口先看熔断名单，再决定放不放行。
//
// 身份模型（重要）：
//
//	智能体身份是「声明式」的——调用方在 X-Eatc-Agent 头里声明自己的 slug。
//	这对应信通院《智能体治理研究报告(2026)》的「事中透明披露」要求：
//	智能体应当主动披露自己的身份，而不是靠平台猜。
//
//	但声明天然可伪造，所以匹配键必须是「租户 + slug」：
//	  - 租户归属来自凭证鉴权结果（可信，网关本地校验）；
//	  - slug 来自请求头（声明，需与名单核对）。
//	如果只按 slug 匹配，A 企业禁用 slug='planner' 会连带
//	把 B 企业同名智能体也熔断掉——跨租户误杀。
//
// 失败语义：
//
//	名单拉取失败时沿用旧快照继续服务（fail-safe），
//	与凭证目录、额度规则、路由规则保持一致。
//	但有一个例外：名单从未成功加载过时，
//	此时无法判断任何智能体是否被熔断——
//	放行等于把熔断能力洞开，因此这种情况按 fail-close 处理，
//	返回 503（而不是 401：这不是调用方凭证有问题）。
package agentguard

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// HeaderAgent 是智能体身份声明头。
//
// 说明：
//
//	调用方（通常是智能体运行时）主动声明自己的标识。
//	网关只做核对不做鉴权——真正的身份认定在控制面注册表。
const HeaderAgent = "X-Eatc-Agent"

// maxAgentSlugLength 是 slug 长度上限。
//
// 说明：slug 会进日志与指标标签，不限长会撑爆标签基数。
const maxAgentSlugLength = 128

// Entry 是禁用名单中的一条记录。
type Entry struct {
	// TenantID 是所属企业 ID。
	TenantID int64 `json:"tenant_id"`

	// Slug 是智能体标识（租户内唯一）。
	Slug string `json:"slug"`

	// AgentID 是智能体主键，仅用于问题定位。
	AgentID int64 `json:"agent_id"`

	// Name 是显示名，仅用于日志可读性。
	Name string `json:"name"`
}

// Blocklist 是控制面下发的禁用智能体名单。
type Blocklist struct {
	// GeneratedAt 是名单生成时刻。
	GeneratedAt time.Time `json:"generated_at"`

	// Revision 是名单版本标识，仅用于两侧日志对账。
	Revision string `json:"revision"`

	// Entries 是已禁用智能体清单。
	Entries []Entry `json:"entries"`
}

// key 构造熔断匹配键。
//
// 参数说明：
//   - tenantID: [int64] 企业 ID
//   - slug: [string] 智能体标识
//
// 返回说明：
//   - [string] 匹配键
//
// 说明：
//
//	用 "|" 分隔是因为 slug 里不允许出现该字符，
//	不会出现键歧义（"1|ab" 与 "12|b" 不会撞）。
func key(tenantID int64, slug string) string {
	return fmt.Sprintf("%d|%s", tenantID, slug)
}

// Table 是本地禁用名单表，支持热更新。
//
// 说明：
//
//	读多写少场景，用 RWMutex 保护 map。
//	熔断判定在请求关键路径上，必须是廉价读操作。
type Table struct {
	mu sync.RWMutex
	// blocked 是熔断匹配键到记录的映射。
	blocked map[string]Entry
	// revision 是当前快照版本。
	revision string
	// loaded 标记是否成功拉取过至少一次。
	//
	// IMPORTANT: 这个标记决定 fail-open 还是 fail-close。
	loaded bool
}

// NewTable 构造空的禁用名单表。
//
// 返回说明：
//   - [*Table] 禁用名单表
func NewTable() *Table {
	return &Table{
		blocked: make(map[string]Entry),
	}
}

// Apply 应用一份新的禁用名单快照。
//
// 参数说明：
//   - list: [*Blocklist] 禁用名单
//
// 说明：
//
//	整体替换而非增量合并——名单是「例外清单」，
//	智能体被重新启用后必须从名单里消失，
//	增量合并需要处理反向删除，比全量替换更容易出错。
func (t *Table) Apply(list *Blocklist) {
	t.mu.Lock()
	defer t.mu.Unlock()

	next := make(map[string]Entry, len(list.Entries))
	for _, e := range list.Entries {
		if e.Slug == "" {
			continue
		}
		next[key(e.TenantID, e.Slug)] = e
	}

	t.blocked = next
	t.revision = list.Revision
	t.loaded = true
}

// Loaded 返回是否成功拉取过至少一次名单。
//
// 返回说明：
//   - [bool] 是否已加载过
func (t *Table) Loaded() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.loaded
}

// Revision 返回当前快照版本。
//
// 返回说明：
//   - [string] 版本标识，未加载时为空串
func (t *Table) Revision() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.revision
}

// Size 返回被熔断的智能体数。
//
// 返回说明：
//   - [int] 熔断条目数
func (t *Table) Size() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.blocked)
}

// Lookup 查询某个 (租户, slug) 是否被熔断。
//
// 参数说明：
//   - tenantID: [int64] 企业 ID
//   - slug: [string] 智能体标识
//
// 返回说明：
//   - [Entry] 熔断记录，未命中时为零值
//   - [bool] 是否命中
func (t *Table) Lookup(tenantID int64, slug string) (Entry, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	e, ok := t.blocked[key(tenantID, slug)]
	return e, ok
}

// Source 是禁用名单的 HTTP 拉取源。
type Source struct {
	// endpoint 是控制面下发端点地址。
	endpoint string

	// token 是服务令牌。
	token string

	// table 是本地禁用名单表。
	table *Table

	// log 是日志器。
	log *slog.Logger

	// client 是 HTTP 客户端。
	client *http.Client
}

// NewSource 构造禁用名单拉取源。
//
// 参数说明：
//   - endpoint: [string] 控制面端点地址
//   - token: [string] 服务令牌
//   - table: [*Table] 本地禁用名单表
//   - log: [*slog.Logger] 日志器
//
// 返回说明：
//   - [*Source] 拉取源
func NewSource(
	endpoint string,
	token string,
	table *Table,
	log *slog.Logger,
) *Source {
	return &Source{
		endpoint: endpoint,
		token:    token,
		table:    table,
		log:      log,
		client: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

// Start 启动周期拉取。
//
// 参数说明：
//   - interval: [time.Duration] 轮询间隔，小于等于 0 时使用默认 5 秒
//
// 说明：
//
//	启动即先拉一次，避免网关刚起来的前 5 秒内「名单为空 → 全部放行」，
//	导致熔断出现窗口期漏洞。
func (s *Source) Start(interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}

	// 首次拉取在独立协程里做，不阻塞启动流程。
	go func() {
		if err := s.Fetch(context.Background()); err != nil {
			s.log.Warn("首次拉取禁用智能体名单失败",
				"endpoint", s.endpoint, "error", err)
		} else {
			s.log.Info("禁用智能体名单已加载",
				"revision", s.table.Revision(), "entries", s.table.Size())
		}
	}()

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			if err := s.Fetch(context.Background()); err != nil {
				// NOTE: 拉取失败保留旧快照继续服务，
				// 这与凭证目录、额度规则的 fail-safe 策略一致。
				s.log.Warn("刷新禁用智能体名单失败，沿用旧快照",
					"endpoint", s.endpoint, "error", err,
					"revision", s.table.Revision())
			}
		}
	}()
}

// Fetch 拉取一次禁用名单。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [error] 拉取或解析失败时的错误
//
// 异常情况：
//   - HTTP 非 200：返回错误
//   - 业务码非 0：返回错误
//   - 响应体超限或 JSON 非法：返回错误
func (s *Source) Fetch(ctx context.Context) error {
	req, err := http.NewRequestWithContext(
		ctx, http.MethodGet, s.endpoint, nil)
	if err != nil {
		return fmt.Errorf("构造禁用名单请求失败: %w", err)
	}
	req.Header.Set("X-Eatc-Service-Token", s.token)

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("请求禁用名单失败: %w", err)
	}
	defer resp.Body.Close()

	// 响应体上限 8MiB：控制面被劫持或配置错误时不会把网关内存吃光。
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("读取禁用名单响应失败: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("禁用名单响应状态异常: %d", resp.StatusCode)
	}

	var envelope struct {
		Code int             `json:"code"`
		Msg  string          `json:"message"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("解析禁用名单响应失败: %w", err)
	}
	if envelope.Code != 0 {
		return fmt.Errorf("禁用名单业务码异常: %d %s", envelope.Code, envelope.Msg)
	}

	var list Blocklist
	if err := json.Unmarshal(envelope.Data, &list); err != nil {
		return fmt.Errorf("解析禁用名单数据失败: %w", err)
	}

	s.table.Apply(&list)
	return nil
}

// Result 是熔断判定结果。
type Result struct {
	// Allowed 是否放行。
	Allowed bool

	// Reason 是拒绝原因，用于日志与响应错误码。
	//
	// 取值：
	//   - ""：通过
	//   - "agent_disabled"：该智能体已被熔断
	//   - "blocklist_unavailable"：名单不可用且策略为 fail-close
	Reason string

	// Entry 是命中的熔断记录，未命中时为零值。
	Entry Entry
}

// Verifier 判定智能体是否被熔断。
type Verifier struct {
	// table 是禁用名单表。
	table *Table

	// failOpen 为 true 时，名单不可用则放行（不做熔断）。
	//
	// 说明：
	//
	//	默认应为 false（fail-close）：无法判断时放行等于把熔断能力洞开。
	failOpen bool
}

// NewVerifier 构造熔断判定器。
//
// 参数说明：
//   - table: [*Table] 禁用名单表
//   - failOpen: [bool] 名单不可用时是否放行
//
// 返回说明：
//   - [*Verifier] 判定器
func NewVerifier(table *Table, failOpen bool) *Verifier {
	return &Verifier{table: table, failOpen: failOpen}
}

// Verify 判定请求携带的智能体是否被熔断。
//
// 参数说明：
//   - tenantID: [int64] 调用方所属企业 ID（来自凭证鉴权结果）
//   - slug: [string] 调用方声明的智能体标识
//
// 返回说明：
//   - [Result] 判定结果
//
// 判定顺序：
//
//  1. 未声明智能体身份 → 放行（不是所有调用都来自智能体）
//  2. 名单从未加载过 → 按 failOpen/failClose 决定
//  3. 名单已加载，命中熔断 → 拒绝（agent_disabled）
//  4. 名单已加载，未命中 → 放行
func (v *Verifier) Verify(tenantID int64, slug string) Result {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return Result{Allowed: true}
	}

	// 名单从未成功加载：无法判断任何智能体是否被熔断。
	if !v.table.Loaded() {
		if v.failOpen {
			return Result{Allowed: true}
		}
		return Result{Allowed: false, Reason: "blocklist_unavailable"}
	}

	// 租户未解析出来（凭证鉴权未开启或失败）时无法做跨租户精确匹配。
	//
	// NOTE: 此时放行而非拒绝——宁可漏熔断一次，
	// 也不能因为拿不到租户就把全部智能体流量打死。
	// 真正需要熔断的场景通常已开启凭证鉴权。
	if tenantID <= 0 {
		return Result{Allowed: true}
	}

	entry, ok := v.table.Lookup(tenantID, slug)
	if !ok {
		return Result{Allowed: true}
	}
	return Result{Allowed: false, Reason: "agent_disabled", Entry: entry}
}

// SanitizeSlug 清洗智能体标识。
//
// 参数说明：
//   - slug: [string] 原始标识
//
// 返回说明：
//   - [string] 清洗后的标识，超长时截断，空时返回空串
//
// 说明：
//
//	slug 会进日志与指标标签，需要限制长度与控制字符。
func SanitizeSlug(slug string) string {
	s := strings.TrimSpace(slug)
	if s == "" {
		return ""
	}
	if len(s) > maxAgentSlugLength {
		s = s[:maxAgentSlugLength]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '_'
		}
		return r
	}, s)
}
