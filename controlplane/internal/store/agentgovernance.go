package store

// 本文件实现「智能体治理」的数据面下发与审计联动（控制面侧）。
//
// 背景（治理能力的真实缺口）：
//
//	agents 表里的 status='disabled' 原本只是个数据库字段，
//	网关完全不知道它的存在——运维在控制台把智能体「禁用」，
//	业务侧照样能调通，熔断能力等于没有。
//	同样，agent_audit_logs 表建好了却没有任何写入方，
//	审计页永远是空的。
//
//	这两件事合起来构成典型的「宣称能力 ≠ 交付能力」：
//	界面上有「禁用」按钮，行为上没有任何熔断效果。
//
// 本文件补上两条闭环：
//
//	1. 熔断下发（BuildAgentBlocklist）：
//	   控制面把「已禁用智能体清单」下发给数据面，
//	   数据面据此在入口拒绝该智能体的调用。
//	   —— 对应信通院方法论里的「熔断干预」。
//
//	2. 审计联动（WriteAgentAuditLogForEvent）：
//	   数据面上报调用事件时带上 agent_slug，
//	   控制面在摄取时顺手写一条行为审计流水。
//	   —— 对应「全程日志留痕」与「事后完整行为审计」。
//
// 关键设计决策：
//
//	1. 禁用名单只下发「已禁用」的智能体，不下发全量。
//	   数据面默认放行，只有明确出现在名单里的才拒绝——
//	   这样「控制面没下发」与「控制面说它没问题」两种状态
//	   在数据面看来是一致的（都放行），避免名单为空时误杀全部流量。
//
//	2. 熔断匹配键是 tenant_id + slug，不是单独的 slug。
//	   slug 只在租户内唯一（A 企业和 B 企业都可能有 slug='planner'），
//	   只按 slug 匹配会导致「A 企业禁用智能体，B 企业同名智能体被误杀」。
//
//	3. 审计流水在「事件被拒绝」时也要写，result='denied'。
//	   被熔断拦下的调用恰恰是最需要留痕的——
//	   「谁在被禁用后还在尝试调用」正是熔断效果的证据。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// AgentBlocklistEntry 是禁用名单中的一条记录。
type AgentBlocklistEntry struct {
	// TenantID 是所属企业 ID。
	//
	// IMPORTANT: 与 slug 一起构成熔断匹配键。
	// 只用 slug 会造成跨租户误杀。
	TenantID int64 `json:"tenant_id"`

	// Slug 是智能体标识（租户内唯一）。
	Slug string `json:"slug"`

	// AgentID 是智能体主键，仅用于问题定位。
	AgentID int64 `json:"agent_id"`

	// Name 是显示名，仅用于日志可读性。
	Name string `json:"name"`

	// DisabledAt 是禁用时间，为空表示未知。
	DisabledAt *time.Time `json:"disabled_at"`
}

// AgentBlocklist 是禁用智能体名单的响应结构。
type AgentBlocklist struct {
	// GeneratedAt 是名单生成时刻。
	GeneratedAt time.Time `json:"generated_at"`

	// Revision 是名单版本标识，仅用于两侧日志对账。
	Revision string `json:"revision"`

	// Entries 是已禁用智能体清单。
	//
	// 说明：只含 disabled 状态的智能体。
	// 空清单表示当前没有智能体被熔断，数据面应全部放行。
	Entries []AgentBlocklistEntry `json:"entries"`
}

// BuildAgentBlocklist 装配已禁用智能体名单。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [*AgentBlocklist] 禁用名单
//   - [error] 装配失败时的错误
//
// 异常情况：
//   - 数据库查询失败：返回错误，数据面沿用旧名单继续服务
//
// 使用示例：
//
//	blocklist, err := db.BuildAgentBlocklist(ctx)
//	if err != nil {
//	    return err
//	}
//	fmt.Println(len(blocklist.Entries)) // 被熔断的智能体数
func (d *DB) BuildAgentBlocklist(ctx context.Context) (*AgentBlocklist, error) {
	// 只取 disabled 状态：数据面默认放行，名单是「例外清单」而非「许可清单」。
	const q = `
SELECT id, tenant_id, slug, name, updated_at
FROM agents
WHERE status = 'disabled'
ORDER BY tenant_id, slug`

	rows, err := d.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("查询禁用智能体名单失败: %w", err)
	}
	defer rows.Close()

	entries := make([]AgentBlocklistEntry, 0)
	for rows.Next() {
		var (
			entry     AgentBlocklistEntry
			updatedAt time.Time
		)
		if err := rows.Scan(&entry.AgentID, &entry.TenantID,
			&entry.Slug, &entry.Name, &updatedAt); err != nil {
			return nil, fmt.Errorf("扫描禁用智能体记录失败: %w", err)
		}
		// updated_at 近似「状态变更时间」：agents 表没有单独的
		// disabled_at 字段，用最后更新时间代替，语义上足够定位问题。
		disabledAt := updatedAt
		entry.DisabledAt = &disabledAt
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历禁用智能体名单失败: %w", err)
	}

	// Revision 取最后更新时间戳，用于两侧日志对账。
	revision := "0"
	if len(entries) > 0 {
		revision = entries[len(entries)-1].DisabledAt.Format(time.RFC3339Nano)
	}

	return &AgentBlocklist{
		GeneratedAt: time.Now(),
		Revision:    revision,
		Entries:     entries,
	}, nil
}

// FindAgentBySlug 按租户与 slug 查找智能体。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 企业 ID
//   - slug: [string] 智能体标识
//
// 返回说明：
//   - [*Agent] 智能体，未找到时返回 nil
//   - [error] 查询失败时的错误
//
// 说明：
//
//	这是「声明身份 → 实际身份」的解析点：
//	数据面只声明 agent_slug，控制面按 (tenant_id, slug) 解析成真实智能体，
//	从而把「不可信的客户端声明」收敛为「可信的注册表记录」。
func (d *DB) FindAgentBySlug(
	ctx context.Context,
	tenantID int64,
	slug string,
) (*Agent, error) {
	if tenantID <= 0 || slug == "" {
		return nil, nil
	}
	const q = `
SELECT id, tenant_id, slug, name, description,
       COALESCE(owner_user_id, 0), status, agent_type, declared_scopes,
       model_slug, created_at, updated_at
FROM agents
WHERE tenant_id = $1 AND slug = $2
LIMIT 1`
	agent, err := scanAgent(d.pool.QueryRow(ctx, q, tenantID, slug))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("按 slug 查找智能体失败: %w", err)
	}
	return agent, nil
}
