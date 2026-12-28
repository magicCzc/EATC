package store

// 本文件实现「控制面 → 数据面」的凭证目录下发装配层。
//
// 背景（PRD 缺口：入口未强制鉴权）：
//
//	网关此前把 Authorization 头只当作「分桶标识」使用——
//	算了哈希做限流/额度隔离，却从不校验这个凭证是否真实存在、是否已吊销。
//	等价于公司大门装了工牌读取器，但从不核对工牌是不是在册，
//	外来人随便写个字符串也能进门。
//
// 本文件提供校验所需的最小数据集：**生效凭证的哈希清单**。
// 数据面据此判断「这个凭证是不是我们签发过、且现在还有效」。
//
// 关键设计决策：
//
//	1. 只下发哈希，绝不下发明文。
//	   数据面拿到清单也无法反推原始 Key——PRD 硬约束「API Key 不得明文持久化」，
//	   且明文 Key 一旦流到数据面就等于把「谁能调用」这张表公开了。
//	2. 只下发 active 且未过期的凭证。
//	   吊销/过期的凭证不进清单，数据面自然判定为无效。
//	   这比下发全量再让数据面判断状态更简单，也少传数据。
//	3. 哈希口径与额度规则完全一致（consumerHash("Bearer " + 明文)），
//	   数据面用同一套算法算哈希，两侧才能对上。
//
// 吊销生效时延说明：
//
//	凭证吊销后，数据面最多要等一个轮询周期才知道。
//	这是「拉取式下发」的固有代价，与额度规则/路由规则的时延同源。
//	对「已吊销凭证仍可调用几秒」这一窗口，需要秒级生效的场景
//	应把轮询周期调小，而不是引入推送通道——推送会带来
//	「控制面宕机时数据面是否该继续信任旧清单」的额外决策复杂度。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// CredentialCatalogEntry 是凭证目录中的一条记录。
type CredentialCatalogEntry struct {
	// Consumer 是消费方脱敏标识，格式 "auth:" + key_hash。
	//
	// IMPORTANT: 与额度规则的 consumer 键同源同值——
	// 数据面算出的 "auth:"+哈希 能同时命中额度规则与凭证目录，
	// 不需要为鉴权再算第二套标识。
	Consumer string `json:"consumer"`

	// TenantID 是所属企业 ID。
	TenantID int64 `json:"tenant_id"`

	// ApplicationID 是所属应用 ID。
	ApplicationID int64 `json:"application_id"`

	// CredentialID 是凭证主键。
	//
	// 说明：数据面不消费这个字段，仅用于问题定位时对照控制面。
	CredentialID int64 `json:"credential_id"`

	// ExpiresAt 是过期时间，为空表示长期有效。
	ExpiresAt *time.Time `json:"expires_at"`
}

// CredentialCatalog 是凭证目录响应。
type CredentialCatalog struct {
	// GeneratedAt 是目录生成时刻。
	GeneratedAt time.Time `json:"generated_at"`

	// Revision 是目录版本标识。
	//
	// 说明：取凭证表的最大更新时间，无凭证时为 "0"。
	// 仅用于两侧日志对账，不参与逻辑判断。
	Revision string `json:"revision"`

	// Entries 是生效凭证清单。
	Entries []CredentialCatalogEntry `json:"entries"`
}

// BuildCredentialCatalog 装配生效凭证目录。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [*CredentialCatalog] 凭证目录
//   - [error] 装配失败时的错误
//
// 异常情况：
//   - 数据库查询失败：返回错误，数据面沿用旧目录继续服务
//
// 使用示例：
//
//	catalog, err := db.BuildCredentialCatalog(ctx)
//	if err != nil {
//	    return err
//	}
//	fmt.Println(len(catalog.Entries)) // 生效凭证数
func (d *DB) BuildCredentialCatalog(ctx context.Context) (*CredentialCatalog, error) {
	const q = `
SELECT id, tenant_id, application_id, key_hash, expires_at, updated_at
FROM api_credentials
WHERE status = 'active'
  AND (expires_at IS NULL OR expires_at > now())
ORDER BY id`

	rows, err := d.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("查询生效凭证失败: %w", err)
	}
	defer rows.Close()

	catalog := &CredentialCatalog{
		GeneratedAt: time.Now(),
		Revision:    "0",
		Entries:     make([]CredentialCatalogEntry, 0, 16),
	}

	// 版本号取凭证表最大更新时间；凭证被吊销时 updated_at 也会刷新，
	// 因此该值能反映「清单内容发生过变化」。
	var maxUpdated time.Time
	for rows.Next() {
		var (
			id       int64
			tenantID int64
			appID    int64
			keyHash  string
			expires  *time.Time
			updated  time.Time
		)
		if err := rows.Scan(
			&id, &tenantID, &appID, &keyHash, &expires, &updated,
		); err != nil {
			return nil, fmt.Errorf("扫描凭证记录失败: %w", err)
		}

		catalog.Entries = append(catalog.Entries, CredentialCatalogEntry{
			// IMPORTANT: consumer 键与额度规则、凭证清单三处同源，
			// 任何一处改哈希算法都会让鉴权静默失配（表现为「全部凭证无效」）。
			Consumer:      "auth:" + keyHash,
			TenantID:      tenantID,
			ApplicationID: appID,
			CredentialID:  id,
			ExpiresAt:     expires,
		})

		if updated.After(maxUpdated) {
			maxUpdated = updated
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历凭证记录失败: %w", err)
	}

	if !maxUpdated.IsZero() {
		// 纳秒精度：秒级精度下同一秒内的两次修改会撞车。
		catalog.Revision = maxUpdated.Format("2006-01-02T15:04:05.999999999Z07:00")
	}

	return catalog, nil
}

// RotateCredential 轮换凭证：吊销旧凭证并签发新凭证。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 所属企业 ID
//   - credentialID: [int64] 待轮换的凭证 ID
//   - name: [string] 新凭证名称，空则沿用旧凭证名称
//   - expiresAt: [*time.Time] 新凭证过期时间，nil 表示长期有效
//
// 返回说明：
//   - [*Credential] 新凭证元信息
//   - [string] 新凭证明文，**只在本次返回**，不会落库
//   - [error] 执行失败时的错误
//
// 异常情况：
//   - 凭证不存在或不属于该企业：返回 ErrCredentialNotFound
//   - 随机数生成失败：返回错误
//
// 说明：
//
//	两个动作在同一事务内完成——先吊销旧的、再签发新的。
//	如果分两步做，中途失败会留下「旧凭证已废、新凭证未发」的窗口，
//	调用方会短暂完全不可用；放进事务后要么全成功要么全回滚。
//
// 使用示例：
//
//	cred, plaintext, err := db.RotateCredential(ctx, 1, 7, "轮换-2026Q1", nil)
//	if err != nil {
//	    return err
//	}
//	fmt.Println(plaintext) // 仅此一次可见
func (d *DB) RotateCredential(
	ctx context.Context,
	tenantID int64,
	credentialID int64,
	name string,
	expiresAt *time.Time,
) (*Credential, string, error) {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("开启凭证轮换事务失败: %w", err)
	}
	defer func() {
		// 回滚在事务已提交时是空操作（pgx 返回 ErrTxClosed，已被忽略）。
		_ = tx.Rollback(ctx)
	}()

	// 1. 锁定并校验旧凭证。
	//
	// NOTE: FOR UPDATE 保证并发轮换同一凭证时串行执行，
	// 不会出现两个轮换请求各签发一个新凭证的情况。
	const lockQuery = `
SELECT id, tenant_id, application_id, name, status
FROM api_credentials
WHERE id = $1 AND ($2 = 0 OR tenant_id = $2)
FOR UPDATE`

	var (
		oldID       int64
		oldTenant   int64
		oldAppID    int64
		oldName     string
		oldStatus   string
	)
	err = tx.QueryRow(ctx, lockQuery, credentialID, tenantID).Scan(
		&oldID, &oldTenant, &oldAppID, &oldName, &oldStatus,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrCredentialNotFound
		}
		return nil, "", fmt.Errorf("锁定待轮换凭证失败: %w", err)
	}

	// 2. 吊销旧凭证。
	const revokeQuery = `
UPDATE api_credentials
SET status = 'revoked', updated_at = now()
WHERE id = $1`
	if _, err := tx.Exec(ctx, revokeQuery, oldID); err != nil {
		return nil, "", fmt.Errorf("吊销旧凭证失败: %w", err)
	}

	// 3. 签发新凭证。
	//
	// IMPORTANT: 明文 Key 生成后只出现在这一次返回里，
	// 落库仅保留哈希与前缀（见 IssueCredential 的同源说明）。
	plaintext, err := generateCredentialPlaintext()
	if err != nil {
		return nil, "", err
	}
	keyHash := consumerHash("Bearer " + plaintext)
	prefix := plaintext[:credentialPrefixLen]

	if strings.TrimSpace(name) == "" {
		name = oldName
	}

	const insertQuery = `
INSERT INTO api_credentials (tenant_id, application_id, name, key_prefix, key_hash, status, expires_at)
VALUES ($1, $2, $3, $4, $5, 'active', $6)
RETURNING id, tenant_id, application_id, name, key_prefix, status, expires_at,
          last_used_at, created_at`

	cred := &Credential{}
	if err := tx.QueryRow(ctx, insertQuery,
		oldTenant, oldAppID, strings.TrimSpace(name), prefix, keyHash, expiresAt,
	).Scan(
		&cred.ID, &cred.TenantID, &cred.ApplicationID, &cred.Name,
		&cred.KeyPrefix, &cred.Status, &cred.ExpiresAt,
		&cred.LastUsedAt, &cred.CreatedAt,
	); err != nil {
		return nil, "", fmt.Errorf("签发轮换后的新凭证失败: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, "", fmt.Errorf("提交凭证轮换事务失败: %w", err)
	}

	return cred, plaintext, nil
}

// TenantCredentialCount 统计某企业的生效凭证数。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 企业 ID
//
// 返回说明：
//   - [int64] 生效凭证数
//   - [error] 查询失败时的错误
func (d *DB) TenantCredentialCount(
	ctx context.Context,
	tenantID int64,
) (int64, error) {
	const q = `
SELECT count(*)
FROM api_credentials
WHERE tenant_id = $1 AND status = 'active'
  AND (expires_at IS NULL OR expires_at > now())`

	var n int64
	if err := d.pool.QueryRow(ctx, q, tenantID).Scan(&n); err != nil {
		return 0, fmt.Errorf("统计企业凭证数失败: %w", err)
	}
	return n, nil
}
