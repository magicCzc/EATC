package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
)

// migrationTable 是记录已执行迁移的表名。
const migrationTable = "schema_migrations"

// Migration 是一条迁移脚本。
type Migration struct {
	// Version 是迁移序号，从 1 开始连续递增。
	Version int
	// Name 是迁移描述，取自文件名。
	Name string
	// SQL 是脚本内容。
	SQL string
	// Checksum 是脚本内容的 SHA-256 十六进制，用于检测历史脚本被改动。
	Checksum string
}

// Migrator 负责执行迁移脚本。
type Migrator struct {
	// db 是数据库句柄。
	db *DB
	// migrations 是按序号升序排列的待执行脚本。
	migrations []Migration
}

// NewMigrator 创建迁移执行器。
//
// 参数说明：
//   - db: [*DB] 数据库句柄
//   - fsys: [fs.FS] 迁移脚本来源，通常是 migrations.FS
//
// 返回说明：
//   - [*Migrator] 迁移执行器
//   - [error] 脚本解析失败时的错误
//
// 异常情况：
//   - 文件名序号非法或重复：返回错误，避免执行顺序不确定。
func NewMigrator(db *DB, fsys fs.FS) (*Migrator, error) {
	entries, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return nil, fmt.Errorf("扫描迁移脚本失败: %w", err)
	}
	sort.Strings(entries)

	migrations := make([]Migration, 0, len(entries))
	seen := make(map[int]string, len(entries))

	for _, name := range entries {
		version, migName, err := parseMigrationName(name)
		if err != nil {
			return nil, err
		}
		if prev, dup := seen[version]; dup {
			return nil, fmt.Errorf(
				"迁移序号 %d 重复: %s 与 %s", version, prev, name)
		}
		seen[version] = name

		content, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, fmt.Errorf("读取迁移脚本 %s 失败: %w", name, err)
		}
		migrations = append(migrations, Migration{
			Version:  version,
			Name:     migName,
			SQL:      string(content),
			Checksum: checksum(content),
		})
	}

	return &Migrator{db: db, migrations: migrations}, nil
}

// parseMigrationName 解析迁移文件名。
//
// 参数说明：
//   - name: [string] 文件名，如 "0001_org_core.sql"
//
// 返回说明：
//   - [int] 迁移序号
//   - [string] 迁移描述
//   - [error] 格式非法时的错误
func parseMigrationName(name string) (int, string, error) {
	base := strings.TrimSuffix(name, ".sql")
	idx := strings.Index(base, "_")
	if idx <= 0 || idx == len(base)-1 {
		return 0, "", fmt.Errorf("迁移文件名 %s 格式非法, 应为 <序号>_<描述>.sql", name)
	}
	version, err := strconv.Atoi(base[:idx])
	if err != nil {
		return 0, "", fmt.Errorf("迁移文件名 %s 的序号不是数字: %w", name, err)
	}
	if version <= 0 {
		return 0, "", fmt.Errorf("迁移文件名 %s 的序号必须大于 0", name)
	}
	return version, base[idx+1:], nil
}

// checksum 计算脚本内容的 SHA-256 十六进制摘要。
//
// 参数说明：
//   - content: [[]byte] 脚本内容
//
// 返回说明：
//   - [string] 十六进制摘要
func checksum(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// Migrations 返回已加载的迁移列表（按序号升序）。
//
// 返回说明：
//   - [[]Migration] 迁移列表副本
func (m *Migrator) Migrations() []Migration {
	out := make([]Migration, len(m.migrations))
	copy(out, m.migrations)
	return out
}

// EnsureTable 创建迁移记录表。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [error] 执行失败时的错误
func (m *Migrator) EnsureTable(ctx context.Context) error {
	// 说明：表名用常量拼进 DDL，避免「常量与硬编码字符串各写一份」导致漂移。
	ddl := fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS %s (
    version     INTEGER PRIMARY KEY,
    name        TEXT        NOT NULL,
    checksum    TEXT        NOT NULL,
    applied_at  TIMESTAMPTZ NOT NULL DEFAULT now()
)`, migrationTable)
	if _, err := m.db.pool.Exec(ctx, ddl); err != nil {
		return fmt.Errorf("创建迁移记录表失败: %w", err)
	}
	return nil
}

// appliedVersions 返回已执行的迁移序号集合。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [map[int]string] 序号到校验和的映射
//   - [error] 查询失败时的错误
func (m *Migrator) appliedVersions(ctx context.Context) (map[int]string, error) {
	rows, err := m.db.pool.Query(ctx,
		"SELECT version, checksum FROM "+migrationTable)
	if err != nil {
		return nil, fmt.Errorf("查询已执行迁移失败: %w", err)
	}
	defer rows.Close()

	result := make(map[int]string)
	for rows.Next() {
		var version int
		var sum string
		if err := rows.Scan(&version, &sum); err != nil {
			return nil, fmt.Errorf("扫描迁移记录失败: %w", err)
		}
		result[version] = sum
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历迁移记录失败: %w", err)
	}
	return result, nil
}

// Up 执行所有尚未执行的迁移。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [int] 本次实际执行的迁移数量
//   - [error] 任一迁移失败时的错误（已在事务内回滚该条）
//
// 异常情况：
//   - 历史脚本内容被改动（校验和不匹配）：返回错误并拒绝执行，
//     防止已上线的表结构被悄悄改写。
//   - 序号不连续：返回错误，提示补齐缺失的迁移。
func (m *Migrator) Up(ctx context.Context) (int, error) {
	if err := m.EnsureTable(ctx); err != nil {
		return 0, err
	}
	applied, err := m.appliedVersions(ctx)
	if err != nil {
		return 0, err
	}

	// 校验已执行脚本的校验和，防止历史迁移被篡改。
	for _, mig := range m.migrations {
		sum, ok := applied[mig.Version]
		if !ok {
			continue
		}
		if sum != mig.Checksum {
			return 0, fmt.Errorf(
				"迁移 %04d_%s 的内容已被改动 (记录 %s, 当前 %s), 拒绝继续执行",
				mig.Version, mig.Name, sum[:12], mig.Checksum[:12])
		}
	}

	// 校验序号连续性：缺号会让执行顺序失去确定性。
	for i, mig := range m.migrations {
		if mig.Version != i+1 {
			return 0, fmt.Errorf(
				"迁移序号不连续: 期望 %d, 实际 %d (%s)", i+1, mig.Version, mig.Name)
		}
	}

	executed := 0
	for _, mig := range m.migrations {
		if _, ok := applied[mig.Version]; ok {
			continue
		}
		if err := m.applyOne(ctx, mig); err != nil {
			return executed, err
		}
		executed++
	}
	return executed, nil
}

// applyOne 在单个事务内执行一条迁移并登记版本。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - mig: [Migration] 待执行的迁移
//
// 返回说明：
//   - [error] 执行失败时的错误
func (m *Migrator) applyOne(ctx context.Context, mig Migration) error {
	// NOTE: 迁移脚本含 DO $$ ... $$ 匿名代码块，
	// pgx 的简单协议会把整段当作一个 multi-statement 执行，语义正确。
	tx, err := m.db.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("开启迁移事务失败 (迁移 %d): %w", mig.Version, err)
	}
	// 回滚兜底：任何错误都要把事务收干净，否则连接池会残留脏事务。
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	if _, err := tx.Exec(ctx, mig.SQL); err != nil {
		return fmt.Errorf("执行迁移 %04d_%s 失败: %w", mig.Version, mig.Name, err)
	}

	insert := fmt.Sprintf(`
INSERT INTO %s (version, name, checksum)
VALUES ($1, $2, $3)`, migrationTable)
	if _, err := tx.Exec(ctx, insert, mig.Version, mig.Name, mig.Checksum); err != nil {
		return fmt.Errorf(
			"登记迁移 %04d_%s 失败: %w", mig.Version, mig.Name, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("提交迁移 %04d_%s 失败: %w", mig.Version, mig.Name, err)
	}
	return nil
}

// Status 描述迁移执行状态。
type Status struct {
	// Version 是迁移序号。
	Version int
	// Name 是迁移描述。
	Name string
	// Applied 为 true 表示已执行。
	Applied bool
	// Checksum 是脚本内容摘要。
	Checksum string
	// AppliedAt 是执行时间，未执行时为空。
	AppliedAt *string
}

// Status 查询所有迁移的执行状态。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [[]Status] 状态列表，按序号升序
//   - [error] 查询失败时的错误
func (m *Migrator) Status(ctx context.Context) ([]Status, error) {
	if err := m.EnsureTable(ctx); err != nil {
		return nil, err
	}

	// 先取已执行记录，再在内存里与脚本清单合并，
	// 避免拼 SQL 数组参数的方言差异。
	applied, err := m.appliedVersions(ctx)
	if err != nil {
		return nil, err
	}
	appliedAt, err := m.appliedTimes(ctx)
	if err != nil {
		return nil, err
	}

	result := make([]Status, 0, len(m.migrations))
	for _, mig := range m.migrations {
		st := Status{
			Version:  mig.Version,
			Name:     mig.Name,
			Checksum: mig.Checksum,
		}
		if _, ok := applied[mig.Version]; ok {
			st.Applied = true
			st.AppliedAt = appliedAt[mig.Version]
		}
		result = append(result, st)
	}
	return result, nil
}

// appliedTimes 返回已执行迁移的执行时间。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [map[int]*string] 序号到执行时间的映射
//   - [error] 查询失败时的错误
func (m *Migrator) appliedTimes(ctx context.Context) (map[int]*string, error) {
	rows, err := m.db.pool.Query(ctx,
		"SELECT version, applied_at::text FROM "+migrationTable)
	if err != nil {
		return nil, fmt.Errorf("查询迁移执行时间失败: %w", err)
	}
	defer rows.Close()

	result := make(map[int]*string)
	for rows.Next() {
		var version int
		var at *string
		if err := rows.Scan(&version, &at); err != nil {
			return nil, fmt.Errorf("扫描迁移执行时间失败: %w", err)
		}
		result[version] = at
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历迁移执行时间失败: %w", err)
	}
	return result, nil
}
