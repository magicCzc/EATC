// Package store 封装控制面对 PostgreSQL 的访问与迁移执行。
//
// 职责边界：
//   - 连接池管理（pgxpool）
//   - 迁移脚本的执行与版本追踪
//   - 组织层级等业务表的读写（见同包其他文件）
//
// 说明：控制面数据库是本系统的「主数据库」（PRD 原则 3、4），
// 绝不把 New API 的 SQLite 当作主库。
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/magicCzc/EATC/controlplane/internal/secretbox"
)

// DB 是对 pgx 连接池的薄封装。
type DB struct {
	// pool 是底层连接池。
	pool *pgxpool.Pool
	// keys 是配置中心信封加密的密钥环；nil 表示未启用加密
	// （配置内容按明文落库，与加密能力引入前行为一致）。
	keys *secretbox.Keyring
}

// Open 建立数据库连接池并做一次连通性探测。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - dsn: [string] PostgreSQL 连接串
//   - maxConns: [int32] 连接池上限
//   - minConns: [int32] 常驻连接数
//   - connectTimeout: [time.Duration] 建连超时
//
// 返回说明：
//   - [*DB] 数据库句柄
//   - [error] 连接或探测失败时的错误
//
// 异常情况：
//   - 数据库未启动或 DSN 错误：返回错误，调用方应终止启动，
//     不允许降级为「无数据库运行」——那会让配置写入静默丢失。
func Open(
	ctx context.Context,
	dsn string,
	maxConns int32,
	minConns int32,
	connectTimeout time.Duration,
) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("解析数据库连接串失败: %w", err)
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	if minConns >= 0 {
		cfg.MinConns = minConns
	}
	if connectTimeout > 0 {
		cfg.ConnConfig.ConnectTimeout = connectTimeout
	}

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("创建数据库连接池失败: %w", err)
	}

	// 启动即探活：连不上就直接失败，不让服务「假活」。
	pingCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("数据库连通性探测失败: %w", err)
	}

	return &DB{pool: pool}, nil
}

// Pool 暴露底层连接池，供业务查询使用。
//
// 返回说明：
//   - [*pgxpool.Pool] 连接池实例
func (d *DB) Pool() *pgxpool.Pool {
	return d.pool
}

// WithSecretKeyring 挂载配置中心信封加密的密钥环。
//
// 参数说明：
//   - keys: [*secretbox.Keyring] 密钥环；nil 表示不启用加密，
//     配置内容按明文落库（存量行为）
//
// 返回说明：
//   - [*DB] 自身，便于链式装配
//
// 说明：
//
//	主密钥不进配置文件也不进数据库，由运维通过环境变量
//	EATC_MASTER_KEY 注入（与网关侧上游凭据解密共用同一把钥匙）。
//	未挂载时写入明文、读取时透传明文，行为与加密能力引入前完全一致。
func (d *DB) WithSecretKeyring(keys *secretbox.Keyring) *DB {
	d.keys = keys
	return d
}

// Ping 检查数据库连通性。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [error] 不通时返回底层错误
func (d *DB) Ping(ctx context.Context) error {
	return d.pool.Ping(ctx)
}

// Close 关闭连接池。
func (d *DB) Close() {
	d.pool.Close()
}
