package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// 凭证相关的业务错误。
var (
	// ErrCredentialNotFound 表示凭证不存在。
	ErrCredentialNotFound = errors.New("凭证不存在")
	// ErrCredentialRevoked 表示凭证已吊销或已过期。
	ErrCredentialRevoked = errors.New("凭证已吊销或已过期")
)

// Credential 是应用 API 凭证的对外视图。
//
// 说明：
//
//	明文 Key 只在签发那一刻返回一次，
//	落库只保留 FNV-1a 哈希与前 8 位前缀（PRD 硬要求：密钥不得明文持久化）。
type Credential struct {
	// ID 是凭证主键。
	ID int64 `json:"id"`
	// TenantID 是所属企业 ID。
	TenantID int64 `json:"tenant_id"`
	// ApplicationID 是所属应用 ID。
	ApplicationID int64 `json:"application_id"`
	// Name 是凭证名称。
	Name string `json:"name"`
	// KeyPrefix 是明文 Key 前 8 位，仅用于界面识别。
	KeyPrefix string `json:"key_prefix"`
	// Status 是状态：active / revoked / expired。
	Status string `json:"status"`
	// ExpiresAt 是过期时间，为空表示长期有效。
	ExpiresAt *time.Time `json:"expires_at"`
	// LastUsedAt 是最后使用时间。
	LastUsedAt *time.Time `json:"last_used_at"`
	// CreatedAt 是创建时间。
	CreatedAt time.Time `json:"created_at"`
}

// credentialKeyPrefix 是明文 Key 的固定前缀，便于识别与吊销定位。
const credentialKeyPrefix = "sk-eatc-"

// credentialKeyBytes 是随机部分的字节数。
const credentialKeyBytes = 24

// credentialPrefixLen 是落库前缀的长度。
//
// 说明：
//
//	固定前缀本身没有区分度，必须带上随机部分的前几位，
//	界面上才能区分不同凭证。
const credentialPrefixLen = 12

// IssueCredential 为应用签发新的 API 凭证。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 所属企业 ID
//   - applicationID: [int64] 所属应用 ID
//   - name: [string] 凭证名称
//   - expiresAt: [*time.Time] 过期时间，nil 表示长期有效
//
// 返回说明：
//   - [Credential] 凭证元信息
//   - [string] 明文 Key，**只在本次返回**，不会落库
//   - [error] 执行失败时的错误
//
// 异常情况：
//   - 应用不存在或不属于该企业：返回错误（外键/查询失败）
//   - 随机数生成失败：返回错误
//
// 使用示例：
//
//	cred, plaintext, err := db.IssueCredential(ctx, 1, 1, "生产环境", nil)
//	if err != nil {
//	    return err
//	}
//	fmt.Println(plaintext) // 仅此一次可见
func (d *DB) IssueCredential(
	ctx context.Context,
	tenantID int64,
	applicationID int64,
	name string,
	expiresAt *time.Time,
) (*Credential, string, error) {
	// IMPORTANT: 明文 Key 生成后必须立刻做两件事：
	// 1) 落库只存哈希与前缀；2) 把明文返回给调用方。
	// 任何一处遗漏都可能导致凭证不可用或密钥泄漏。
	plaintext, err := generateCredentialPlaintext()
	if err != nil {
		return nil, "", err
	}

	// key_hash 必须与数据面 gateway 的 resolveConsumer 同源：
	// 输入是 Authorization 头的原始值（"Bearer <key>"），
	// 输出是 FNV-1a 64 位的十六进制（不带 auth: 前缀）。
	keyHash := consumerHash("Bearer " + plaintext)

	// 前缀用于界面识别，不足以还原密钥。
	// IMPORTANT: 取「固定前缀 + 4 位随机」共 12 位。
	// 只取固定前缀的话所有凭证前缀都一样，界面上无从区分。
	prefix := plaintext[:credentialPrefixLen]

	const insert = `
INSERT INTO api_credentials (tenant_id, application_id, name, key_prefix, key_hash, status, expires_at)
VALUES ($1, $2, $3, $4, $5, 'active', $6)
RETURNING id, tenant_id, application_id, name, key_prefix, status, expires_at,
          last_used_at, created_at`

	cred := &Credential{}
	err = d.pool.QueryRow(ctx, insert,
		tenantID, applicationID, strings.TrimSpace(name), prefix, keyHash, expiresAt,
	).Scan(
		&cred.ID, &cred.TenantID, &cred.ApplicationID, &cred.Name,
		&cred.KeyPrefix, &cred.Status, &cred.ExpiresAt,
		&cred.LastUsedAt, &cred.CreatedAt,
	)
	if err != nil {
		return nil, "", fmt.Errorf("签发凭证失败: %w", err)
	}
	return cred, plaintext, nil
}

// ListCredentials 列出企业下的应用凭证。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 企业 ID，0 表示跨企业（平台管理员）
//   - applicationID: [int64] 应用 ID，0 表示该企业全部应用
//   - limit: [int] 返回条数上限
//
// 返回说明：
//   - [[]Credential] 凭证列表
//   - [error] 查询失败时的错误
func (d *DB) ListCredentials(
	ctx context.Context,
	tenantID int64,
	applicationID int64,
	limit int,
) ([]Credential, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	const query = `
SELECT id, tenant_id, application_id, name, key_prefix, status,
       expires_at, last_used_at, created_at
FROM api_credentials
WHERE ($1 = 0 OR tenant_id = $1)
  AND ($2 = 0 OR application_id = $2)
ORDER BY created_at DESC
LIMIT $3`

	rows, err := d.pool.Query(ctx, query, tenantID, applicationID, limit)
	if err != nil {
		return nil, fmt.Errorf("查询凭证列表失败: %w", err)
	}
	defer rows.Close()

	result := make([]Credential, 0, 16)
	for rows.Next() {
		var c Credential
		if err := rows.Scan(
			&c.ID, &c.TenantID, &c.ApplicationID, &c.Name, &c.KeyPrefix,
			&c.Status, &c.ExpiresAt, &c.LastUsedAt, &c.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("扫描凭证记录失败: %w", err)
		}
		result = append(result, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历凭证记录失败: %w", err)
	}
	return result, nil
}

// RevokeCredential 吊销凭证。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 所属企业 ID
//   - credentialID: [int64] 凭证 ID
//
// 返回说明：
//   - [error] 执行失败时的错误
//
// 异常情况：
//   - 凭证不存在：返回 ErrCredentialNotFound
//   - 凭证不属于该企业：返回 ErrCredentialNotFound（不泄露其他租户的存在性）
func (d *DB) RevokeCredential(
	ctx context.Context,
	tenantID int64,
	credentialID int64,
) error {
	const query = `
UPDATE api_credentials
SET status = 'revoked'
WHERE id = $1 AND ($2 = 0 OR tenant_id = $2)
RETURNING id`

	var id int64
	err := d.pool.QueryRow(ctx, query, credentialID, tenantID).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCredentialNotFound
		}
		return fmt.Errorf("吊销凭证失败: %w", err)
	}
	return nil
}

// ResolveConsumerByHash 按 consumer 哈希反查凭证归属。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - consumerHash: [string] 数据面上报的 consumer 哈希（不带 "auth:" 前缀）
//
// 返回说明：
//   - [int64] 所属企业 ID
//   - [int64] 所属应用 ID
//   - [error] 查询失败时的错误
//
// 异常情况：
//   - 哈希无对应凭证：返回 ErrCredentialNotFound
//   - 凭证已吊销或已过期：返回 ErrCredentialRevoked
//
// 说明：
//
//	这是「数据面事件 → 控制面落库」链路里租户归属的唯一依据。
//	数据面只持有哈希不持有明文，控制面持有明文与哈希的映射关系，
//	因此归属解析必须回到控制面完成。
func (d *DB) ResolveConsumerByHash(
	ctx context.Context,
	consumerHash string,
) (int64, int64, error) {
	tenantID, applicationID, _, err := d.resolveCredentialByHash(ctx, consumerHash)
	return tenantID, applicationID, err
}

// resolveCredentialByHash 按哈希反查凭证归属与凭证 ID。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - consumerHash: [string] 数据面上报的 consumer 哈希
//
// 返回说明：
//   - [int64] 所属企业 ID
//   - [int64] 所属应用 ID
//   - [int64] 凭证 ID（0 表示未解析到）
//   - [error] 查询失败时的错误
//
// 说明：
//
//	带凭证 ID 是为了回写 last_used_at——
//	凭证页的「最近使用」列需要有真实数据支撑，
//	否则这一列永远是空值，无法证明链路跑通。
func (d *DB) resolveCredentialByHash(
	ctx context.Context,
	consumerHash string,
) (int64, int64, int64, error) {
	const query = `
SELECT tenant_id, application_id, id, status, expires_at
FROM api_credentials
WHERE key_hash = $1`

	var tenantID, applicationID, credentialID int64
	var status string
	var expiresAt *time.Time
	err := d.pool.QueryRow(ctx, query, consumerHash).Scan(
		&tenantID, &applicationID, &credentialID, &status, &expiresAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, 0, 0, ErrCredentialNotFound
		}
		return 0, 0, 0, fmt.Errorf("按哈希反查凭证失败: %w", err)
	}
	if status != "active" {
		return tenantID, applicationID, credentialID, ErrCredentialRevoked
	}
	if expiresAt != nil && expiresAt.Before(time.Now()) {
		return tenantID, applicationID, credentialID, ErrCredentialRevoked
	}
	return tenantID, applicationID, credentialID, nil
}

// TouchCredential 更新凭证最后使用时间。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - credentialID: [int64] 凭证 ID
//
// 返回说明：
//   - [error] 执行失败时的错误
func (d *DB) TouchCredential(ctx context.Context, credentialID int64) error {
	const query = `UPDATE api_credentials SET last_used_at = now() WHERE id = $1`
	if _, err := d.pool.Exec(ctx, query, credentialID); err != nil {
		return fmt.Errorf("更新凭证使用时间失败: %w", err)
	}
	return nil
}

// consumerHash 计算 consumer 标识的哈希部分。
//
// 参数说明：
//   - raw: [string] Authorization 头的原始值，如 "Bearer sk-eatc-xxx"
//
// 返回说明：
//   - [string] FNV-1a 64 位哈希的十六进制表示
//
// 说明：
//
//	IMPORTANT: 算法必须与数据面 gateway/internal/proxy/requestid.go 的
//	hashPrefix + fnv1a64 完全一致，否则同一凭证在两侧算出的哈希不同，
//	租户归属会解析失败。这是「凭证哈希同源」约定的唯一实现点。
func consumerHash(raw string) string {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := 0; i < len(raw); i++ {
		h ^= uint64(raw[i])
		h *= prime64
	}
	// 用 %x 格式化，与 Go 的 fmt %x 行为一致（不补零）。
	return fmt.Sprintf("%x", h)
}

// ConsumerHashForTest 计算消费方哈希，供跨包测试校验「哈希同源」约定。
//
// 参数说明：
//   - raw: [string] Authorization 头的原始值，如 "Bearer sk-eatc-xxx"
//
// 返回说明：
//   - [string] FNV-1a 64 位哈希的十六进制表示
//
// 说明：
//
//	IMPORTANT: 这是 consumerHash 的导出包装，仅供测试使用。
//	跨包测试（如 API 层）需要用它验证「控制面算出的哈希」
//	与「数据面网关算出的哈希」是同一个值——
//	这是凭证鉴权能工作的前提，改动任何一侧的算法都会让鉴权静默全失败。
func ConsumerHashForTest(raw string) string {
	return consumerHash(raw)
}

// generateCredentialPlaintext 生成一个新的凭证明文。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - [string] 形如 "sk-eatc-<48 位十六进制>" 的明文凭证
//   - [error] 随机数生成失败时的错误
//
// 说明：
//
//	IMPORTANT: 明文只在此处生成一次，调用方必须立刻把它交给最终用户，
//	系统内不留存明文（落库仅存哈希与前缀）。
//
// 熵来源说明：
//
//	24 字节 = 192 位熵，十六进制编码后 48 位字符。
//	这个量级下暴力枚举不可行，符合「凭证不可预测」的基本要求。
//
// 使用示例：
//
//	plaintext, err := generateCredentialPlaintext()
//	if err != nil {
//	    return err
//	}
//	fmt.Println(plaintext[:12]) // sk-eatc-a1b2
func generateCredentialPlaintext() (string, error) {
	raw := make([]byte, credentialKeyBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("生成凭证随机数失败: %w", err)
	}
	return credentialKeyPrefix + hex.EncodeToString(raw), nil
}

// EnsureApplication 确认应用存在且属于指定企业。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 企业 ID
//   - applicationID: [int64] 应用 ID
//
// 返回说明：
//   - [error] 应用不存在或不属于该企业时返回错误
func (d *DB) EnsureApplication(
	ctx context.Context,
	tenantID int64,
	applicationID int64,
) error {
	const query = `
SELECT id FROM applications
WHERE id = $1 AND ($2 = 0 OR tenant_id = $2)`

	var id int64
	err := d.pool.QueryRow(ctx, query, applicationID, tenantID).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidSubject
		}
		return fmt.Errorf("校验应用归属失败: %w", err)
	}
	return nil
}
