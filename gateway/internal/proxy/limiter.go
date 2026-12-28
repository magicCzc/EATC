package proxy

import (
	"sync"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
)

// bucket 是一个基于令牌桶的单维度限流器。
type bucket struct {
	// tokens 是当前剩余令牌数。
	tokens float64
	// lastRefill 是上次补充令牌的时间。
	lastRefill time.Time
}

// keyedLimiter 按调用方标识维护令牌桶集合。
type keyedLimiter struct {
	// mu 保护 buckets 映射。
	mu sync.Mutex
	// buckets 存储各标识对应的令牌桶。
	buckets map[string]*bucket
	// lastSweep 是上次清理空闲桶的时间。
	lastSweep time.Time
}

// newKeyedLimiter 创建限流器集合。
//
// 返回说明：
// - [*keyedLimiter] 限流器实例
func newKeyedLimiter() *keyedLimiter {
	return &keyedLimiter{
		buckets:   make(map[string]*bucket),
		lastSweep: time.Now(),
	}
}

// allow 判断本次请求是否放行，并在放行时扣减令牌。
//
// 参数说明：
// - identity: [string] 调用方标识（API Key 或客户端 IP）
// - cfg: [config.RateLimitConfig] 限流配置
//
// 返回说明：
// - [bool] 是否放行
// - [int] 建议重试等待秒数，被拒时有效
func (l *keyedLimiter) allow(identity string, cfg config.RateLimitConfig) (bool, int) {
	rpm := cfg.DefaultRPM
	if cfg.PerKeyRPM > 0 {
		rpm = cfg.PerKeyRPM
	}
	if rpm <= 0 {
		return true, 0
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	b, ok := l.buckets[identity]
	if !ok {
		b = &bucket{tokens: float64(rpm), lastRefill: now}
		l.buckets[identity] = b
	}

	// 按经过时间补充令牌，补充上限为每分钟速率乘以突发倍数。
	elapsed := now.Sub(b.lastRefill).Minutes()
	capacity := float64(rpm * maxInt(cfg.Burst, 1))
	b.tokens += elapsed * float64(rpm)
	if b.tokens > capacity {
		b.tokens = capacity
	}
	b.lastRefill = now

	if b.tokens < 1 {
		// 计算还需等待多久能积累 1 个令牌。
		deficit := 1 - b.tokens
		waitSeconds := int(deficit / float64(rpm) * 60)
		if waitSeconds < 1 {
			waitSeconds = 1
		}
		return false, waitSeconds
	}

	b.tokens--
	l.sweep(now)
	return true, 0
}

// sweep 清理长时间未使用的令牌桶，防止内存无限增长。
//
// 参数说明：
// - now: [time.Time] 当前时间
func (l *keyedLimiter) sweep(now time.Time) {
	// 空闲超过 10 分钟的桶视为失效。
	if now.Sub(l.lastSweep) < 10*time.Minute {
		return
	}
	l.lastSweep = now
	for k, b := range l.buckets {
		if now.Sub(b.lastRefill) > 10*time.Minute {
			delete(l.buckets, k)
		}
	}
}

// maxInt 返回两数中的较大值。
//
// 参数说明：
// - a: [int] 数值一
// - b: [int] 数值二
//
// 返回说明：
// - [int] 较大值
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
