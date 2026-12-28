// Package authn 实现网关入口的凭证强制校验（PRD 缺口：入口未强制鉴权）。
//
// 背景：
//
//	网关此前把 Authorization 头只当作「分桶标识」使用——
//	算了哈希做限流与额度隔离，却从不校验这个凭证是否真实存在、是否已吊销。
//	等价于公司大门装了工牌读取器，但从不核对工牌是不是在册，
//	外来人随便写个字符串也能进门。
//
// 本包补上这一环：入口先校验凭证，再决定放不放行。
//
// 校验方式：
//
//	控制面下发「生效凭证目录」（只含哈希，不含明文），
//	网关据此判断调用方凭证是否是我们签发过、且现在还有效。
//
// 为什么是「拉取目录」而不是「每次回查」：
//
//	每次回查控制面会给每个请求加一次网络往返与一次数据库查询，
//	在高并发下控制面会立刻成为瓶颈，且控制面宕机时全部流量不可用。
//	拉取目录把校验降级为一次本地哈希表查找，O(1)、无网络开销。
//
// 失败语义（重要）：
//
//	目录拉取失败时**沿用上一份快照继续服务**，而不是直接拒绝所有请求。
//	理由：控制面短暂不可用不应该让全部业务停摆，这与额度规则、
//	路由规则的 fail-safe 策略保持一致。
//
//	但有一个例外：目录**从未成功拉取过**且路由要求鉴权时，
//	此时无法判断任何凭证的有效性——放行等于把入口洞开，
//	因此这种情况按 fail-close 处理，返回 503 而不是 401。
package authn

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

// Entry 是凭证目录中的一条记录。
type Entry struct {
	// Consumer 是消费方脱敏标识，格式 "auth:" + key_hash。
	Consumer string `json:"consumer"`

	// TenantID 是所属企业 ID。
	TenantID int64 `json:"tenant_id"`

	// ApplicationID 是所属应用 ID。
	ApplicationID int64 `json:"application_id"`

	// CredentialID 是凭证主键，仅用于问题定位。
	CredentialID int64 `json:"credential_id"`

	// ExpiresAt 是过期时间，为空表示长期有效。
	ExpiresAt *time.Time `json:"expires_at"`
}

// Catalog 是控制面下发的凭证目录。
type Catalog struct {
	// GeneratedAt 是目录生成时刻。
	GeneratedAt time.Time `json:"generated_at"`

	// Revision 是目录版本标识，仅用于两侧日志对账。
	Revision string `json:"revision"`

	// Entries 是生效凭证清单。
	Entries []Entry `json:"entries"`
}

// Table 是本地凭证目录表，支持热更新。
//
// 说明：
//
//	读多写少场景，用 RWMutex 保护 map。
//	鉴权在每个请求的关键路径上，必须是廉价的读操作。
type Table struct {
	mu sync.RWMutex
	// consumers 是 consumer 标识到凭证记录的映射。
	consumers map[string]Entry
	// revision 是当前快照版本。
	revision string
	// loaded 标记是否成功拉取过至少一次。
	//
	// IMPORTANT: 这个标记决定 fail-open 还是 fail-close。
	// 「拉取过但清单为空」= 控制面确实没有生效凭证，拒绝全部是正确的；
	// 「从未拉取过」= 无法判断，行为由配置决定。
	loaded bool
	// lastUpdated 是最近一次成功更新的时刻。
	lastUpdated time.Time
}

// NewTable 构造空的凭证目录表。
//
// 返回说明：
//   - [*Table] 凭证目录表
func NewTable() *Table {
	return &Table{
		consumers: make(map[string]Entry),
	}
}

// Apply 应用一份新的凭证目录快照。
//
// 参数说明：
//   - catalog: [*Catalog] 凭证目录
//
// 说明：
//
//	整体替换而非增量合并——控制面下发的是全量生效清单，
//	增量合并需要处理「凭证被吊销后要从表里删掉」的反向操作，
//	比全量替换更容易出错。
func (t *Table) Apply(catalog *Catalog) {
	t.mu.Lock()
	defer t.mu.Unlock()

	next := make(map[string]Entry, len(catalog.Entries))
	for _, e := range catalog.Entries {
		if e.Consumer == "" {
			continue
		}
		next[e.Consumer] = e
	}

	t.consumers = next
	t.revision = catalog.Revision
	t.loaded = true
	t.lastUpdated = time.Now()
}

// Loaded 返回是否成功拉取过至少一次目录。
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

// Size 返回当前生效凭证数。
//
// 返回说明：
//   - [int] 凭证数
func (t *Table) Size() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.consumers)
}

// Lookup 查询一个消费方标识对应的凭证记录。
//
// 参数说明：
//   - consumer: [string] 消费方标识，格式 "auth:" + 哈希
//
// 返回说明：
//   - [Entry] 凭证记录，未命中时为零值
//   - [bool] 是否命中
func (t *Table) Lookup(consumer string) (Entry, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	e, ok := t.consumers[consumer]
	return e, ok
}

// Source 是凭证目录的 HTTP 拉取源。
type Source struct {
	// endpoint 是控制面下发端点地址。
	endpoint string

	// token 是服务令牌。
	token string

	// table 是本地凭证目录表。
	table *Table

	// log 是日志器。
	log *slog.Logger

	// client 是 HTTP 客户端。
	client *http.Client
}

// NewSource 构造凭证目录拉取源。
//
// 参数说明：
//   - endpoint: [string] 控制面端点地址
//   - token: [string] 服务令牌
//   - table: [*Table] 本地凭证目录表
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
//	启动即先拉一次，避免网关刚起来的前 5 秒内「目录为空 → 全量拒绝」。
//	后续按周期刷新；拉取失败保留旧快照，不清空。
func (s *Source) Start(interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}

	// 首次拉取在独立协程里做，不阻塞启动流程。
	go func() {
		if err := s.Fetch(context.Background()); err != nil {
			s.log.Warn("首次拉取凭证目录失败",
				"endpoint", s.endpoint, "error", err)
		} else {
			s.log.Info("凭证目录已加载",
				"revision", s.table.Revision(), "entries", s.table.Size())
		}
	}()

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			if err := s.Fetch(context.Background()); err != nil {
				// NOTE: 拉取失败保留旧快照继续服务，
				// 这与额度规则、路由规则的 fail-safe 策略一致。
				s.log.Warn("刷新凭证目录失败，沿用旧快照",
					"endpoint", s.endpoint, "error", err,
					"revision", s.table.Revision())
			}
		}
	}()
}

// Fetch 拉取一次凭证目录。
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
//
// 使用示例：
//
//	if err := src.Fetch(ctx); err != nil {
//	    log.Println("拉取失败", err)
//	}
func (s *Source) Fetch(ctx context.Context) error {
	req, err := http.NewRequestWithContext(
		ctx, http.MethodGet, s.endpoint, nil)
	if err != nil {
		return fmt.Errorf("构造凭证目录请求失败: %w", err)
	}
	req.Header.Set("X-Eatc-Service-Token", s.token)

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("请求凭证目录失败: %w", err)
	}
	defer resp.Body.Close()

	// 响应体上限 8MiB：控制面被劫持或配置错误时不会把网关内存吃光。
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("读取凭证目录响应失败: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("凭证目录响应状态异常: %d", resp.StatusCode)
	}

	var envelope struct {
		Code int             `json:"code"`
		Msg  string          `json:"message"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("解析凭证目录响应失败: %w", err)
	}
	if envelope.Code != 0 {
		return fmt.Errorf("凭证目录业务码异常: %d %s", envelope.Code, envelope.Msg)
	}

	var catalog Catalog
	if err := json.Unmarshal(envelope.Data, &catalog); err != nil {
		return fmt.Errorf("解析凭证目录数据失败: %w", err)
	}

	s.table.Apply(&catalog)
	return nil
}

// Result 是凭证校验结果。
type Result struct {
	// Allowed 是否放行。
	Allowed bool

	// Reason 是拒绝原因，用于日志与响应错误码。
	//
	// 取值：
	//   - ""：通过
	//   - "missing_credential"：未携带凭证
	//   - "invalid_credential"：凭证不在生效清单内
	//   - "catalog_unavailable"：目录不可用且策略为 fail-close
	Reason string

	// Entry 是命中的凭证记录，未命中时为零值。
	Entry Entry
}

// Verifier 校验请求携带的凭证。
type Verifier struct {
	// table 是凭证目录表。
	table *Table

	// failOpen 为 true 时，目录不可用则放行（不校验）。
	//
	// 说明：
	//
	//	默认应为 false（fail-close）：无法校验时放行等于把入口洞开。
	//	仅在「控制面不可用时仍要保流量」这类明确取舍下才设为 true。
	failOpen bool
}

// NewVerifier 构造凭证校验器。
//
// 参数说明：
//   - table: [*Table] 凭证目录表
//   - failOpen: [bool] 目录不可用时是否放行
//
// 返回说明：
//   - [*Verifier] 凭证校验器
func NewVerifier(table *Table, failOpen bool) *Verifier {
	return &Verifier{table: table, failOpen: failOpen}
}

// Verify 校验请求凭证。
//
// 参数说明：
//   - consumer: [string] 消费方标识（由 resolveConsumer 生成）
//   - hasCredential: [bool] 请求是否携带了凭证
//
// 返回说明：
//   - [Result] 校验结果
//
// 判定顺序：
//
//  1. 未携带凭证 → 拒绝（missing_credential）
//  2. 目录从未加载过 → 按 failOpen/failClose 决定
//  3. 目录已加载，凭证不在清单 → 拒绝（invalid_credential）
//  4. 目录已加载，凭证在清单 → 放行
func (v *Verifier) Verify(consumer string, hasCredential bool) Result {
	if !hasCredential {
		return Result{Allowed: false, Reason: "missing_credential"}
	}

	// 目录从未成功加载：无法判断任何凭证的有效性。
	if !v.table.Loaded() {
		if v.failOpen {
			return Result{Allowed: true}
		}
		return Result{Allowed: false, Reason: "catalog_unavailable"}
	}

	// 只认 auth: 前缀的凭证。
	//
	// NOTE: key: 前缀来自 X-Api-Key 头，与控制面签发口径不同
	//（控制面按 "Bearer " + 明文 计算哈希），因此不参与目录匹配。
	if !strings.HasPrefix(consumer, "auth:") {
		return Result{Allowed: false, Reason: "invalid_credential"}
	}

	entry, ok := v.table.Lookup(consumer)
	if !ok {
		return Result{Allowed: false, Reason: "invalid_credential"}
	}

	// 目录只含生效凭证，但过期时刻可能在拉取之后到来。
	// 这里再判一次，避免「拉到目录后、请求到达前」这一窗口内放过过期凭证。
	if entry.ExpiresAt != nil && time.Now().After(*entry.ExpiresAt) {
		return Result{Allowed: false, Reason: "invalid_credential"}
	}

	return Result{Allowed: true, Entry: entry}
}
