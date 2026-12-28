// Package redisx 提供 Redis 客户端的窄接口封装与脚本执行能力。
//
// 设计目标：
//   1. 额度层的正确性依赖 Lua 脚本的原子性，因此脚本执行必须
//      走 EVALSHA（服务端缓存）而不是每次传全文 EVAL。
//   2. 脚本在 Redis 重启或 SCRIPT FLUSH 后会丢失，
//      必须能自愈（NOSCRIPT → 重新 LOAD → 重试）。
//   3. 客户端不缓存——每次用本次传入的 client 执行。
//      缓存客户端在重连/故障切换后会一直打到旧实例，
//      导致「新实例没有该脚本」每次都 NOSCRIPT，更糟的是
//      数据写到旧连接指向的实例。
package redisx

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// ErrUnavailable 表示 Redis 处于不可用状态。
//
// 语义边界：redis.Nil（key 不存在）不算不可用，
// 它是正常业务路径（额度桶惰性创建，未用过就不存在）。
var ErrUnavailable = errors.New("redisx: redis 不可用")

// Options 是 Redis 连接配置。
type Options struct {
	// Addrs 是 Redis 地址列表，单地址走单机模式，多地址走集群模式。
	Addrs []string
	// Username 是 ACL 用户名，空表示默认用户。
	Username string
	// Password 是认证密码。
	Password string
	// DB 是数据库编号，集群模式下必须为 0。
	DB int
	// PoolSize 是连接池大小。
	PoolSize int
	// DialTimeout 是建连超时。
	DialTimeout time.Duration
	// ReadTimeout 是读超时。
	ReadTimeout time.Duration
	// WriteTimeout 是写超时。
	WriteTimeout time.Duration
}

// Cmdable 是脚本执行所需的最小 Redis 能力集合。
type Cmdable interface {
	EvalSha(ctx context.Context, sha1 string, keys []string, args ...interface{}) *redis.Cmd
	ScriptLoad(ctx context.Context, script string) *redis.StringCmd
}

// Client 封装 Redis 客户端与脚本执行器。
type Client struct {
	redis.UniversalClient
}

// NewClient 创建 Redis 客户端并立即探活。
//
// 参数说明：
//   - opts: 连接配置，Addrs 为空时默认 127.0.0.1:6379
//
// 返回说明：
//   - *Client: 客户端实例
//   - error: 配置非法或探活失败（启动即报错，不静默降级）
//
// 异常情况：
//   - Redis 地址不可达：返回包装了 ErrUnavailable 的错误
func NewClient(opts Options) (*Client, error) {
	if len(opts.Addrs) == 0 {
		opts.Addrs = []string{"127.0.0.1:6379"}
	}
	if opts.PoolSize <= 0 {
		opts.PoolSize = 64
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = 3 * time.Second
	}
	if opts.ReadTimeout <= 0 {
		opts.ReadTimeout = 2 * time.Second
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = 2 * time.Second
	}

	universal := redis.NewUniversalClient(&redis.UniversalOptions{
		Addrs:        opts.Addrs,
		Username:     opts.Username,
		Password:     opts.Password,
		DB:           opts.DB,
		PoolSize:     opts.PoolSize,
		DialTimeout:  opts.DialTimeout,
		ReadTimeout:  opts.ReadTimeout,
		WriteTimeout: opts.WriteTimeout,
	})

	// 启动即探活：额度层是硬约束路径，
	// 连接不通时必须让调用方显式决定 fail-open 还是 fail-close，
	// 而不是悄悄降级成「不限制」。
	ctx, cancel := context.WithTimeout(context.Background(), opts.DialTimeout)
	defer cancel()
	if err := universal.Ping(ctx).Err(); err != nil {
		_ = universal.Close()
		return nil, fmt.Errorf("%w: 探活失败: %v", ErrUnavailable, err)
	}

	return &Client{UniversalClient: universal}, nil
}

// IsUnavailable 判断错误是否属于 Redis 不可用。
//
// 说明：既用 errors.Is 匹配哨兵，也检查原始错误消息。
// 因为代理层或测试替身可能以普通 error 返回，
// 只认哨兵会让降级判断失效。
//
// 参数说明：
//   - err: 待判断的错误
//
// 返回说明：
//   - bool: true 表示 Redis 不可用
func IsUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrUnavailable) {
		return true
	}
	if errors.Is(err, redis.Nil) {
		// key 不存在是正常业务路径，不是不可用。
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"connection refused",
		"i/o timeout",
		"cluster is down",
		"loading",
		"clusterdown",
		"eof",
		"broken pipe",
		"no such host",
		"connection reset",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}
