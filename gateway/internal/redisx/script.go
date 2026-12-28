package redisx

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/redis/go-redis/v9"
)

// Script 是一个可自愈执行的 Lua 脚本。
type Script struct {
	source string
	sha1   string

	mu     sync.Mutex
	loaded bool
}

// NewScript 创建脚本实例并计算本地 SHA1。
//
// 参数说明：
//   - source: Lua 脚本源码
//
// 返回说明：
//   - *Script: 脚本实例
func NewScript(source string) *Script {
	sum := sha1.Sum([]byte(source))
	return &Script{
		source: source,
		sha1:   hex.EncodeToString(sum[:]),
	}
}

// SHA1 返回脚本的本地 SHA1 摘要。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - string: 40 位十六进制摘要
func (s *Script) SHA1() string {
	return s.sha1
}

// Source 返回脚本源码。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - string: Lua 脚本源码
func (s *Script) Source() string {
	return s.source
}

// ensureLoaded 确保脚本已在服务端缓存。
//
// 参数说明：
//   - ctx: 上下文
//   - c: 执行客户端
//
// 返回说明：
//   - error: LOAD 失败或 SHA1 不一致
//
// 异常情况：
//   - SHA1 不一致：说明服务端算出的摘要与本地不同，
//     继续执行会永远 EVALSHA 失败，直接报错暴露问题
func (s *Script) ensureLoaded(ctx context.Context, c Cmdable) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loaded {
		return nil
	}

	got, err := c.ScriptLoad(ctx, s.source).Result()
	if err != nil {
		return fmt.Errorf("redisx: SCRIPT LOAD 失败: %w", err)
	}
	if got != s.sha1 {
		return fmt.Errorf("redisx: 脚本 SHA1 不一致 本地=%s 服务端=%s", s.sha1, got)
	}
	s.loaded = true
	return nil
}

// Run 执行脚本，自动处理 NOSCRIPT 自愈。
//
// 参数说明：
//   - ctx: 上下文
//   - c: 执行客户端（每次用本次传入的，不缓存客户端）
//   - keys: 键列表
//   - args: 参数列表
//
// 返回说明：
//   - interface{}: 脚本返回值（Redis 数组形态）
//   - error: 执行失败
//
// 异常情况：
//   - NOSCRIPT: 重新 LOAD 后重试一次，仍失败则返回错误
func (s *Script) Run(ctx context.Context, c Cmdable, keys []string, args ...interface{}) (interface{}, error) {
	if err := s.ensureLoaded(ctx, c); err != nil {
		return nil, err
	}

	res, err := c.EvalSha(ctx, s.sha1, keys, args...).Result()
	if err == nil {
		return res, nil
	}

	// NOSCRIPT 自愈：脚本在 Redis 重启或 SCRIPT FLUSH 后会丢失。
	if !isNoScriptError(err) {
		return nil, err
	}

	s.mu.Lock()
	s.loaded = false
	s.mu.Unlock()

	if loadErr := s.ensureLoaded(ctx, c); loadErr != nil {
		return nil, loadErr
	}
	return c.EvalSha(ctx, s.sha1, keys, args...).Result()
}

// isNoScriptError 判断错误是否为 NOSCRIPT。
//
// 说明：既检查 redis.Error 的消息内容，也检查原始消息前缀。
// 因为测试替身或代理层可能以普通 error 返回。
//
// 参数说明：
//   - err: 待判断的错误
//
// 返回说明：
//   - bool: true 表示是 NOSCRIPT
func isNoScriptError(err error) bool {
	if err == nil {
		return false
	}
	var redisErr redis.Error
	if errors.As(err, &redisErr) {
		if strings.HasPrefix(redisErr.Error(), "NOSCRIPT") {
			return true
		}
	}
	return strings.HasPrefix(err.Error(), "NOSCRIPT")
}
