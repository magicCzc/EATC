// Package store 的配置中心数据访问。
//
// 说明：
//   - config_revisions 存配置内容的不可变版本快照（同一配置项版本号自增）；
//   - config_deployments 存每次下发的目标与结果，
//     支撑 PRD 8.2「失败配置不覆盖最后有效配置」的可追溯要求；
//   - config_change_logs 存配置变更的操作者与前后版本差异。
//
// 静态数据加密：
//
//	config_revisions.content 支持信封加密落库（enc:v1: 形式）：
//	挂载密钥环（WithSecretKeyring，主密钥来自环境变量 EATC_MASTER_KEY）
//	后写入自动加密、读取路径统一解密；存量明文行自动兼容；
//	内容哈希始终按明文计算，幂等去重语义不变（理由见 CreateConfigRevision）。
//
// 租户边界：
//
//	config_revisions 与 config_change_logs 带 tenant_id，
//	config_deployments 没有 tenant_id，只能通过关联 config_revisions
//	反查租户归属。所有列表接口都支持 tenantID=0 表示「不限租户」。
package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrInvalidConfig 表示配置中心的入参不合法。
//
// 说明：
//
//	例如配置内容不是合法 JSON、下发状态取值非法。
//	这是调用方的问题，应映射成 422 而不是 500。
var ErrInvalidConfig = errors.New("配置内容或参数不合法")

// 配置中心列表接口的默认与最大返回条数。
const (
	// defaultConfigListLimit 是列表接口的默认返回条数。
	defaultConfigListLimit = 50
	// maxConfigListLimit 是列表接口的最大返回条数。
	maxConfigListLimit = 200
)

// 配置版本状态取值（与 0005_components_config.sql 的 CHECK 约束一致）。
const (
	// ConfigRevisionStatusDraft 表示草稿，尚未发布。
	ConfigRevisionStatusDraft = "draft"
	// ConfigRevisionStatusPublished 表示已发布。
	ConfigRevisionStatusPublished = "published"
	// ConfigRevisionStatusRolledBack 表示已回滚。
	ConfigRevisionStatusRolledBack = "rolled_back"
)

// 配置下发状态取值（与 0005_components_config.sql 的 CHECK 约束一致）。
const (
	// ConfigDeploymentStatusPending 表示已提交、等待下发结果。
	ConfigDeploymentStatusPending = "pending"
	// ConfigDeploymentStatusSucceeded 表示下发成功。
	ConfigDeploymentStatusSucceeded = "succeeded"
	// ConfigDeploymentStatusFailed 表示下发失败。
	ConfigDeploymentStatusFailed = "failed"
)

// ConfigRevision 是配置版本快照的数据模型。
type ConfigRevision struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// TenantID 是所属租户。
	TenantID int64 `json:"tenant_id"`
	// ConfigKey 是配置项路径，如 quota.tenants / policy.default。
	ConfigKey string `json:"config_key"`
	// Version 是同一配置项下的版本号，自增。
	Version int `json:"version"`
	// Content 是配置内容的 JSONB 快照，写入后不可修改。
	Content json.RawMessage `json:"content"`
	// ContentHash 是内容哈希，用于幂等下发与去重。
	ContentHash string `json:"content_hash"`
	// Status 是状态：draft/published/rolled_back。
	Status string `json:"status"`
	// CreatedBy 是创建者用户 ID，未记录时为 nil。
	CreatedBy *int64 `json:"created_by"`
	// CreatedAt 是创建时间。
	CreatedAt time.Time `json:"created_at"`
	// PublishedAt 是发布时间，未发布时为 nil。
	PublishedAt *time.Time `json:"published_at"`
}

// ConfigDeployment 是配置下发记录的数据模型。
type ConfigDeployment struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// RevisionID 是被下发的配置版本 ID。
	RevisionID int64 `json:"revision_id"`
	// TenantID 是所属租户，由关联配置版本反查得到。
	TenantID int64 `json:"tenant_id"`
	// ConfigKey 是配置项路径，仅列表查询时由关联查询填充。
	ConfigKey string `json:"config_key"`
	// RevisionVersion 是配置版本号，仅列表查询时由关联查询填充。
	RevisionVersion int `json:"revision_version"`
	// Target 是下发目标标识，如网关实例 ID 或 "all"。
	Target string `json:"target"`
	// Status 是状态：pending/succeeded/failed。
	Status string `json:"status"`
	// ErrorDetail 是失败原因，成功时为空串。
	ErrorDetail string `json:"error_detail"`
	// CreatedAt 是创建时间。
	CreatedAt time.Time `json:"created_at"`
	// FinishedAt 是下发结束时间，未结束时为 nil。
	FinishedAt *time.Time `json:"finished_at"`
}

// ConfigChangeLog 是配置变更日志的数据模型。
type ConfigChangeLog struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// TenantID 是所属租户。
	TenantID int64 `json:"tenant_id"`
	// ConfigKey 是配置项路径。
	ConfigKey string `json:"config_key"`
	// FromVersion 是变更前版本号，首次发布为 0。
	FromVersion int `json:"from_version"`
	// ToVersion 是变更后版本号。
	ToVersion int `json:"to_version"`
	// Operator 是操作者用户 ID，未记录时为 nil。
	Operator *int64 `json:"operator"`
	// Diff 是变更差异 JSON。
	Diff json.RawMessage `json:"diff"`
	// RequestID 是触发变更的请求 ID，用于串联调用链日志。
	RequestID string `json:"request_id"`
	// CreatedAt 是创建时间。
	CreatedAt time.Time `json:"created_at"`
}

// normalizeConfigLimit 规整列表接口的行数上限。
//
// 参数说明：
//   - limit: [int] 调用方期望的行数上限
//
// 返回说明：
//   - [int] 落在 [1, maxConfigListLimit] 内的行数上限
//
// 说明：
//
//	非正数或超出上限时回落到默认值，
//	避免调用方一次拉走全表把控制面拖垮。
func normalizeConfigLimit(limit int) int {
	if limit <= 0 || limit > maxConfigListLimit {
		return defaultConfigListLimit
	}
	return limit
}

// hashConfigContent 计算配置内容的哈希。
//
// 参数说明：
//   - content: [json.RawMessage] 配置内容
//
// 返回说明：
//   - [string] 内容的 SHA-256 十六进制摘要
//
// 说明：
//
//	同一份内容在任何机器上算出的哈希都一致，
//	因此可以作为「幂等下发与去重」的判据。
//
//	IMPORTANT: 哈希始终按「明文」计算（调用方在加密前调用本函数），
//	与落库的密文形态解耦——理由见 CreateConfigRevision 的注释。
func hashConfigContent(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// encryptConfigContent 把配置内容加密成落库形式（信封密文）。
//
// 参数说明：
//   - content: [[]byte] 明文配置内容
//
// 返回说明：
//   - [[]byte] 落库内容：未启用加密时原样返回明文，
//     启用后为 enc:v1: 信封密文
//   - [error] 加密失败时的错误
//
// 说明：
//
//	信封加密是「静态数据加密」：数据库里躺着的值是密文，
//	进程内存与 TLS 传输仍走明文（传输层安全由 TLS 负责）。
//	密钥环未挂载时保持明文落库，与加密能力引入前完全一致。
func (d *DB) encryptConfigContent(content []byte) ([]byte, error) {
	if d.keys == nil {
		return content, nil
	}
	sealed, err := d.keys.Encrypt(string(content))
	if err != nil {
		return nil, fmt.Errorf("加密配置内容失败: %w", err)
	}
	return []byte(sealed), nil
}

// decryptConfigContent 把落库的配置内容还原成明文。
//
// 参数说明：
//   - content: [[]byte] 落库内容，可能是信封密文或存量明文
//
// 返回说明：
//   - [[]byte] 明文内容
//   - [error] 解密失败时的错误
//
// 说明：
//
//	存量明文行（升级前落库、不带 enc:v1: 前缀）原样透传，
//	升级不需要一次性迁移数据。
//
//	FAIL-CLOSED：密文解不开（钥匙缺失 / 被篡改）时返回错误，
//	绝不把密文当明文交出去，也不静默降级。
func (d *DB) decryptConfigContent(content []byte) ([]byte, error) {
	plain, err := d.keys.Decrypt(string(content))
	if err != nil {
		return nil, fmt.Errorf("解密配置内容失败: %w", err)
	}
	return []byte(plain), nil
}

// ListConfigRevisions 列出配置版本快照。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示不限
//   - configKey: [string] 配置项路径过滤，空字符串表示不限
//   - limit: [int] 返回行数上限，<=0 或超限时按默认值处理
//
// 返回说明：
//   - [[]ConfigRevision] 配置版本列表，按创建时间倒序
//   - [error] 执行失败时的错误
//
// 异常情况：
//   - 数据库不可用：返回包装后的错误，调用方应转 500。
func (d *DB) ListConfigRevisions(
	ctx context.Context,
	tenantID int64,
	configKey string,
	limit int,
) ([]ConfigRevision, error) {
	const q = `
SELECT id, tenant_id, config_key, version, content, content_hash, status,
       created_by, created_at, published_at
FROM config_revisions
WHERE ($1 = 0 OR tenant_id = $1)
  AND ($2 = '' OR config_key = $2)
ORDER BY created_at DESC, id DESC
LIMIT $3`
	rows, err := d.pool.Query(ctx, q, tenantID, configKey,
		normalizeConfigLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("查询配置版本列表失败: %w", err)
	}
	defer rows.Close()

	out := make([]ConfigRevision, 0, 16)
	for rows.Next() {
		var rev ConfigRevision
		if err := rows.Scan(&rev.ID, &rev.TenantID, &rev.ConfigKey,
			&rev.Version, &rev.Content, &rev.ContentHash, &rev.Status,
			&rev.CreatedBy, &rev.CreatedAt, &rev.PublishedAt); err != nil {
			return nil, fmt.Errorf("扫描配置版本记录失败: %w", err)
		}
		// 落库内容可能是信封密文，返回调用方前统一还原成明文。
		plain, decErr := d.decryptConfigContent(rev.Content)
		if decErr != nil {
			return nil, fmt.Errorf("解密配置版本 %d 的内容失败: %w",
				rev.ID, decErr)
		}
		rev.Content = plain
		out = append(out, rev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历配置版本记录失败: %w", err)
	}
	return out, nil
}

// GetConfigRevision 按 ID 读取配置版本快照。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 配置版本 ID
//
// 返回说明：
//   - [*ConfigRevision] 配置版本快照
//   - [error] 不存在返回 ErrNotFound
//
// 异常情况：
//   - 版本不存在：返回 ErrNotFound，调用方应转 404。
func (d *DB) GetConfigRevision(
	ctx context.Context,
	id int64,
) (*ConfigRevision, error) {
	const q = `
SELECT id, tenant_id, config_key, version, content, content_hash, status,
       created_by, created_at, published_at
FROM config_revisions
WHERE id = $1`
	rev := &ConfigRevision{}
	err := d.pool.QueryRow(ctx, q, id).Scan(&rev.ID, &rev.TenantID,
		&rev.ConfigKey, &rev.Version, &rev.Content, &rev.ContentHash,
		&rev.Status, &rev.CreatedBy, &rev.CreatedAt, &rev.PublishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询配置版本失败: %w", err)
	}
	// 落库内容可能是信封密文，返回调用方前还原成明文。
	plain, err := d.decryptConfigContent(rev.Content)
	if err != nil {
		return nil, fmt.Errorf("解密配置版本 %d 的内容失败: %w", id, err)
	}
	rev.Content = plain
	return rev, nil
}

// CreateConfigRevision 创建配置版本快照。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID
//   - configKey: [string] 配置项路径
//   - content: [json.RawMessage] 配置内容，必须是合法 JSON
//   - createdBy: [*int64] 创建者用户 ID，可为 nil
//
// 返回说明：
//   - [*ConfigRevision] 新建的（或命中的去重）配置版本
//   - [error] 内容非法返回 ErrInvalidConfig，冲突返回 ErrConflict
//
// 说明：
//
//	版本号由「同一租户同一配置项的现有最大版本 + 1」推导，
//	插入前会锁住该配置项的最新一行，避免并发写导致版本号撞车。
//
//	IMPORTANT: 内容哈希与最新版本一致时直接返回该版本（幂等去重），
//	不会新建一行。这样重复提交同一份配置不会把版本号刷高，
//	也保证「幂等下发」时能命中同一份快照。
//
// 异常情况：
//   - content 不是合法 JSON：返回 ErrInvalidConfig，调用方应转 422。
//   - 并发写入导致版本号冲突：返回 ErrConflict，调用方应转 409。
func (d *DB) CreateConfigRevision(
	ctx context.Context,
	tenantID int64,
	configKey string,
	content json.RawMessage,
	createdBy *int64,
) (*ConfigRevision, error) {
	if !json.Valid(content) {
		return nil, fmt.Errorf("%w: 配置内容不是合法 JSON",
			ErrInvalidConfig)
	}

	// 内容哈希是去重与幂等下发的判据。
	//
	// IMPORTANT: 哈希必须按「明文」计算而不是落库密文：
	// 信封加密每条记录的 DEK 与 nonce 都是随机的，
	// 同一明文两次加密得到的密文不同——若按密文哈希，
	// 「重复提交同一份配置」会被误判为新版本，
	// 幂等去重（lastHash == contentHash）永远失配；主密钥轮换同理。
	// 哈希与加密形态解耦后，去重语义不随轮换改变。
	contentHash := hashConfigContent(content)

	// 信封加密落库：密钥环未挂载时原样写入明文（存量行为）。
	sealedContent, err := d.encryptConfigContent(content)
	if err != nil {
		return nil, err
	}

	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("开启配置版本事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 锁住该配置项的最新版本：既拿到版本号基线，
	// 也保证同一配置项的并发写入被串行化。
	const latest = `
SELECT id, version, content_hash
FROM config_revisions
WHERE tenant_id = $1 AND config_key = $2
ORDER BY version DESC
LIMIT 1
FOR UPDATE`
	var lastID int64
	var lastVersion int
	var lastHash string
	err = tx.QueryRow(ctx, latest, tenantID, configKey).Scan(
		&lastID, &lastVersion, &lastHash)
	hasLast := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("查询最新配置版本失败: %w", err)
	}

	// 内容与最新版本一致 → 幂等返回，不新建版本。
	if hasLast && lastHash == contentHash {
		return d.getConfigRevisionInTx(ctx, tx, lastID)
	}

	// 版本号 = 现有最大版本 + 1。
	nextVersion := 1
	if hasLast {
		nextVersion = lastVersion + 1
	}

	const insert = `
INSERT INTO config_revisions (
    tenant_id, config_key, version, content, content_hash, status, created_by
) VALUES ($1, $2, $3, $4::jsonb, $5, $6, $7)
RETURNING id, tenant_id, config_key, version, content, content_hash, status,
          created_by, created_at, published_at`
	rev := &ConfigRevision{}
	err = tx.QueryRow(ctx, insert, tenantID, configKey, nextVersion,
		sealedContent, contentHash, ConfigRevisionStatusDraft,
		nullableInt64(createdBy)).Scan(
		&rev.ID, &rev.TenantID, &rev.ConfigKey, &rev.Version, &rev.Content,
		&rev.ContentHash, &rev.Status, &rev.CreatedBy, &rev.CreatedAt,
		&rev.PublishedAt)
	if err != nil {
		return nil, wrapWriteError(err, "创建配置版本失败")
	}

	// RETURNING 带回的是落库密文，返回调用方前还原成明文。
	plain, decErr := d.decryptConfigContent(rev.Content)
	if decErr != nil {
		return nil, fmt.Errorf("解密新建配置版本 %d 的内容失败: %w",
			rev.ID, decErr)
	}
	rev.Content = plain

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("提交配置版本事务失败: %w", err)
	}
	return rev, nil
}

// getConfigRevisionInTx 在事务内读取配置版本快照。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tx: [pgx.Tx] 当前事务
//   - id: [int64] 配置版本 ID
//
// 返回说明：
//   - [*ConfigRevision] 配置版本快照
//   - [error] 不存在返回 ErrNotFound
//
// 说明：
//
//	幂等去重命中时复用这条读取路径，
//	避免为同一份数据写两套扫描逻辑。
func (d *DB) getConfigRevisionInTx(
	ctx context.Context,
	tx pgx.Tx,
	id int64,
) (*ConfigRevision, error) {
	const q = `
SELECT id, tenant_id, config_key, version, content, content_hash, status,
       created_by, created_at, published_at
FROM config_revisions
WHERE id = $1`
	rev := &ConfigRevision{}
	err := tx.QueryRow(ctx, q, id).Scan(&rev.ID, &rev.TenantID,
		&rev.ConfigKey, &rev.Version, &rev.Content, &rev.ContentHash,
		&rev.Status, &rev.CreatedBy, &rev.CreatedAt, &rev.PublishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询配置版本失败: %w", err)
	}
	// 落库内容可能是信封密文，返回调用方前还原成明文。
	plain, err := d.decryptConfigContent(rev.Content)
	if err != nil {
		return nil, fmt.Errorf("解密配置版本 %d 的内容失败: %w", id, err)
	}
	rev.Content = plain
	return rev, nil
}

// ListConfigDeployments 列出配置下发记录。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示不限
//   - revisionID: [int64] 配置版本 ID 过滤，0 表示不限
//   - limit: [int] 返回行数上限，<=0 或超限时按默认值处理
//
// 返回说明：
//   - [[]ConfigDeployment] 下发记录列表，按创建时间倒序
//   - [error] 执行失败时的错误
//
// 说明：
//
//	config_deployments 自身没有 tenant_id，
//	这里关联 config_revisions 反查租户归属，保证租户隔离。
func (d *DB) ListConfigDeployments(
	ctx context.Context,
	tenantID int64,
	revisionID int64,
	limit int,
) ([]ConfigDeployment, error) {
	const q = `
SELECT dp.id, dp.revision_id, r.tenant_id, r.config_key, r.version, dp.target,
       dp.status, dp.error_detail, dp.created_at, dp.finished_at
FROM config_deployments dp
JOIN config_revisions r ON r.id = dp.revision_id
WHERE ($1 = 0 OR r.tenant_id = $1)
  AND ($2 = 0 OR dp.revision_id = $2)
ORDER BY dp.created_at DESC, dp.id DESC
LIMIT $3`
	rows, err := d.pool.Query(ctx, q, tenantID, revisionID,
		normalizeConfigLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("查询配置下发记录失败: %w", err)
	}
	defer rows.Close()

	out := make([]ConfigDeployment, 0, 16)
	for rows.Next() {
		var dp ConfigDeployment
		if err := rows.Scan(&dp.ID, &dp.RevisionID, &dp.TenantID,
			&dp.ConfigKey, &dp.RevisionVersion, &dp.Target, &dp.Status,
			&dp.ErrorDetail, &dp.CreatedAt, &dp.FinishedAt); err != nil {
			return nil, fmt.Errorf("扫描配置下发记录失败: %w", err)
		}
		out = append(out, dp)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历配置下发记录失败: %w", err)
	}
	return out, nil
}

// GetConfigDeployment 按 ID 读取配置下发记录。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 配置下发记录 ID
//
// 返回说明：
//   - [*ConfigDeployment] 配置下发记录
//   - [error] 不存在返回 ErrNotFound
//
// 说明：
//
//	关联 config_revisions 取出租户归属与配置项路径，
//	便于调用方在回写结果前先做租户边界校验。
func (d *DB) GetConfigDeployment(
	ctx context.Context,
	id int64,
) (*ConfigDeployment, error) {
	const q = `
SELECT dp.id, dp.revision_id, r.tenant_id, r.config_key, r.version, dp.target,
       dp.status, dp.error_detail, dp.created_at, dp.finished_at
FROM config_deployments dp
JOIN config_revisions r ON r.id = dp.revision_id
WHERE dp.id = $1`
	dp := &ConfigDeployment{}
	err := d.pool.QueryRow(ctx, q, id).Scan(&dp.ID, &dp.RevisionID,
		&dp.TenantID, &dp.ConfigKey, &dp.RevisionVersion, &dp.Target,
		&dp.Status, &dp.ErrorDetail, &dp.CreatedAt, &dp.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询配置下发记录失败: %w", err)
	}
	return dp, nil
}

// PublishConfigRevision 发布配置版本。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - revisionID: [int64] 配置版本 ID
//   - target: [string] 下发目标标识，空串按 "all" 处理
//   - operator: [*int64] 操作者用户 ID，可为 nil
//   - requestID: [string] 请求 ID，用于串联调用链日志
//
// 返回说明：
//   - [*ConfigDeployment] 新建的下发记录
//   - [*ConfigChangeLog] 新建的变更日志
//   - [error] 版本不存在返回 ErrNotFound
//
// 说明：
//
//	整个发布动作在一个事务内完成，三件事要么全成要么全不成：
//	  1. 写 config_deployments 下发记录；
//	  2. 把 config_revisions 的状态改为 published 并写入发布时间；
//	  3. 写 config_change_logs 变更日志（含前后版本与差异）。
//
//	IMPORTANT: 下发记录初始状态是 pending。
//	控制面此刻只登记「要把这个版本推给谁」，
//	并不假装已经推给了网关——真正下发成功与否由下发方回写，
//	这样「失败配置不覆盖最后有效配置」才有据可查。
//
// 异常情况：
//   - 版本不存在：返回 ErrNotFound，调用方应转 404。
func (d *DB) PublishConfigRevision(
	ctx context.Context,
	revisionID int64,
	target string,
	operator *int64,
	requestID string,
) (*ConfigDeployment, *ConfigChangeLog, error) {
	if target == "" {
		target = "all"
	}

	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("开启配置发布事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 锁住待发布的版本，避免与并发发布互相覆盖。
	const lockRev = `
SELECT id, tenant_id, config_key, version
FROM config_revisions
WHERE id = $1
FOR UPDATE`
	var rev ConfigRevision
	err = tx.QueryRow(ctx, lockRev, revisionID).Scan(&rev.ID, &rev.TenantID,
		&rev.ConfigKey, &rev.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("锁定待发布配置版本失败: %w", err)
	}

	// 找出上一个已发布版本，用于计算版本跃迁与差异。
	const prevPublished = `
SELECT version, content
FROM config_revisions
WHERE tenant_id = $1 AND config_key = $2 AND id <> $3
  AND status = 'published'
ORDER BY version DESC
LIMIT 1`
	var prevVersion int
	var prevContent json.RawMessage
	hasPrev := false
	err = tx.QueryRow(ctx, prevPublished, rev.TenantID, rev.ConfigKey,
		rev.ID).Scan(&prevVersion, &prevContent)
	if err == nil {
		hasPrev = true
		// 落库内容可能是密文，差异计算必须基于明文——
		// 否则「同明文不同密文」（DEK/nonce 随机）会把所有键误判为 changed。
		var plain []byte
		plain, err = d.decryptConfigContent(prevContent)
		if err != nil {
			return nil, nil, fmt.Errorf("解密上一个已发布版本内容失败: %w", err)
		}
		prevContent = plain
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, fmt.Errorf("查询上一个已发布版本失败: %w", err)
	}

	// 读取当前版本内容，计算差异。
	current, err := d.getConfigRevisionInTx(ctx, tx, rev.ID)
	if err != nil {
		return nil, nil, err
	}
	var oldContent []byte
	if hasPrev {
		oldContent = prevContent
	}
	diff := diffConfigContent(oldContent, current.Content)

	// 写下发记录：初始状态 pending，等待下发方回写结果。
	const insertDeployment = `
INSERT INTO config_deployments (revision_id, target, status)
VALUES ($1, $2, $3)
RETURNING id, revision_id, target, status, error_detail, created_at,
          finished_at`
	dep := &ConfigDeployment{}
	err = tx.QueryRow(ctx, insertDeployment, rev.ID, target,
		ConfigDeploymentStatusPending).Scan(&dep.ID, &dep.RevisionID,
		&dep.Target, &dep.Status, &dep.ErrorDetail, &dep.CreatedAt,
		&dep.FinishedAt)
	if err != nil {
		return nil, nil, wrapWriteError(err, "写入配置下发记录失败")
	}
	// 补齐关联信息：下发记录自身不带租户与配置项路径，
	// 这里用已锁定的版本信息补上，调用方不必再查一次。
	dep.TenantID = rev.TenantID
	dep.ConfigKey = rev.ConfigKey
	dep.RevisionVersion = rev.Version

	// 版本状态推进为 published，并记录发布时间。
	const publishRev = `
UPDATE config_revisions
SET status = 'published', published_at = now()
WHERE id = $1`
	if _, err := tx.Exec(ctx, publishRev, rev.ID); err != nil {
		return nil, nil, fmt.Errorf("更新配置版本状态失败: %w", err)
	}

	// 写变更日志：记录操作者与前后版本跃迁。
	const insertLog = `
INSERT INTO config_change_logs (
    tenant_id, config_key, from_version, to_version, operator, diff, request_id
) VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7)
RETURNING id, tenant_id, config_key, from_version, to_version, operator, diff,
          request_id, created_at`
	fromVersion := 0
	if hasPrev {
		fromVersion = prevVersion
	}
	clog := &ConfigChangeLog{}
	err = tx.QueryRow(ctx, insertLog, rev.TenantID, rev.ConfigKey,
		fromVersion, rev.Version, nullableInt64(operator), []byte(diff),
		requestID).Scan(&clog.ID, &clog.TenantID, &clog.ConfigKey,
		&clog.FromVersion, &clog.ToVersion, &clog.Operator, &clog.Diff,
		&clog.RequestID, &clog.CreatedAt)
	if err != nil {
		return nil, nil, wrapWriteError(err, "写入配置变更日志失败")
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("提交配置发布事务失败: %w", err)
	}
	return dep, clog, nil
}

// FinishConfigDeployment 回写配置下发结果。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 配置下发记录 ID
//   - status: [string] 下发结果：succeeded/failed
//   - errorDetail: [string] 失败原因，成功时传空串
//
// 返回说明：
//   - [*ConfigDeployment] 回写后的下发记录
//   - [error] 记录不存在返回 ErrNotFound，状态非法返回 ErrInvalidConfig
//
// 异常情况：
//   - status 不是 succeeded/failed：返回 ErrInvalidConfig，调用方应转 422。
//   - 记录不存在：返回 ErrNotFound，调用方应转 404。
func (d *DB) FinishConfigDeployment(
	ctx context.Context,
	id int64,
	status, errorDetail string,
) (*ConfigDeployment, error) {
	if status != ConfigDeploymentStatusSucceeded &&
		status != ConfigDeploymentStatusFailed {
		return nil, fmt.Errorf("%w: 下发状态只能是 succeeded 或 failed",
			ErrInvalidConfig)
	}

	// 用 CTE 把「更新 + 关联查询」合成一条语句，
	// 顺带把租户归属与配置项路径带回来。
	const q = `
WITH updated AS (
    UPDATE config_deployments
    SET status = $2, error_detail = $3, finished_at = now()
    WHERE id = $1
    RETURNING id, revision_id, target, status, error_detail, created_at,
              finished_at
)
SELECT u.id, u.revision_id, r.tenant_id, r.config_key, r.version, u.target,
       u.status, u.error_detail, u.created_at, u.finished_at
FROM updated u
JOIN config_revisions r ON r.id = u.revision_id`
	dep := &ConfigDeployment{}
	err := d.pool.QueryRow(ctx, q, id, status, errorDetail).Scan(
		&dep.ID, &dep.RevisionID, &dep.TenantID, &dep.ConfigKey,
		&dep.RevisionVersion, &dep.Target, &dep.Status, &dep.ErrorDetail,
		&dep.CreatedAt, &dep.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("回写配置下发结果失败: %w", err)
	}
	return dep, nil
}

// ListConfigChangeLogs 列出配置变更日志。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示不限
//   - configKey: [string] 配置项路径过滤，空字符串表示不限
//   - limit: [int] 返回行数上限，<=0 或超限时按默认值处理
//
// 返回说明：
//   - [[]ConfigChangeLog] 变更日志列表，按创建时间倒序
//   - [error] 执行失败时的错误
func (d *DB) ListConfigChangeLogs(
	ctx context.Context,
	tenantID int64,
	configKey string,
	limit int,
) ([]ConfigChangeLog, error) {
	const q = `
SELECT id, tenant_id, config_key, from_version, to_version, operator, diff,
       request_id, created_at
FROM config_change_logs
WHERE ($1 = 0 OR tenant_id = $1)
  AND ($2 = '' OR config_key = $2)
ORDER BY created_at DESC, id DESC
LIMIT $3`
	rows, err := d.pool.Query(ctx, q, tenantID, configKey,
		normalizeConfigLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("查询配置变更日志失败: %w", err)
	}
	defer rows.Close()

	out := make([]ConfigChangeLog, 0, 16)
	for rows.Next() {
		var clog ConfigChangeLog
		if err := rows.Scan(&clog.ID, &clog.TenantID, &clog.ConfigKey,
			&clog.FromVersion, &clog.ToVersion, &clog.Operator, &clog.Diff,
			&clog.RequestID, &clog.CreatedAt); err != nil {
			return nil, fmt.Errorf("扫描配置变更日志失败: %w", err)
		}
		out = append(out, clog)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历配置变更日志失败: %w", err)
	}
	return out, nil
}

// diffConfigContent 计算两个配置快照的差异。
//
// 参数说明：
//   - oldContent: [json.RawMessage] 变更前的内容，空表示首次发布
//   - newContent: [json.RawMessage] 变更后的内容
//
// 返回说明：
//   - [json.RawMessage] 形如
//     {"added":["a"],"removed":["b"],"changed":["c"]} 的差异 JSON
//
// 说明：
//
//	只比较顶层键的增删改，不做深比较。
//	配置快照一般是扁平的键值结构，顶层差异已经足够定位「改了什么」；
//	真要看具体值，对比两个版本的内容快照即可。
func diffConfigContent(
	oldContent, newContent []byte,
) json.RawMessage {
	oldMap := decodeJSONObject(oldContent)
	newMap := decodeJSONObject(newContent)

	added := make([]string, 0, 4)
	removed := make([]string, 0, 4)
	changed := make([]string, 0, 4)

	// 新增键：旧版本没有、新版本有。
	for key, newValue := range newMap {
		oldValue, exists := oldMap[key]
		if !exists {
			added = append(added, key)
			continue
		}
		if !sameJSONValue(oldValue, newValue) {
			changed = append(changed, key)
		}
	}
	// 移除键：旧版本有、新版本没有。
	for key := range oldMap {
		if _, exists := newMap[key]; !exists {
			removed = append(removed, key)
		}
	}

	// 排序后输出，保证同一份内容每次算出的差异都是稳定的。
	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(changed)

	result := map[string]any{
		"added":   added,
		"removed": removed,
		"changed": changed,
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return json.RawMessage(`{"added":[],"removed":[],"changed":[]}`)
	}
	return encoded
}

// decodeJSONObject 把 JSON 文本解析成顶层键值表。
//
// 参数说明：
//   - content: [json.RawMessage] JSON 文本，空或非法时返回空表
//
// 返回说明：
//   - [map[string]any] 顶层键值表
//
// 说明：
//
//	配置内容不一定是对象（也可能是数组或标量），
//	解析不出来时统一返回空表，差异结果退化为「全部新增」。
func decodeJSONObject(content []byte) map[string]any {
	result := make(map[string]any)
	if len(content) == 0 {
		return result
	}
	if err := json.Unmarshal(content, &result); err != nil {
		return make(map[string]any)
	}
	return result
}

// sameJSONValue 判断两个 JSON 值是否相等。
//
// 参数说明：
//   - oldValue: [any] 变更前的值
//   - newValue: [any] 变更后的值
//
// 返回说明：
//   - [bool] 是否相等
//
// 说明：
//
//	比较的是序列化之后的结果：数字 1 与 1.0 视为不同，
//	这与「配置内容哈希按原始字节计算」的口径保持一致。
func sameJSONValue(oldValue, newValue any) bool {
	oldBytes, err := json.Marshal(oldValue)
	if err != nil {
		return false
	}
	newBytes, err := json.Marshal(newValue)
	if err != nil {
		return false
	}
	return string(oldBytes) == string(newBytes)
}

// nullableInt64 把可空整型指针转成可直接传给驱动的参数。
//
// 参数说明：
//   - value: [*int64] 可空整型指针
//
// 返回说明：
//   - [any] 非空时为 int64，空时为 nil（写入数据库即 NULL）
//
// 说明：
//
//	pgx 对无类型 nil 的处理是「SQL NULL」，
//	显式转换可以避免把 nil 指针当成结构体去编码。
func nullableInt64(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}
