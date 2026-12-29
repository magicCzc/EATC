package proxy

import (
	"sync"
)

// inflightLimiter 按上游维度限制「同时在途」的请求数。
//
// 说明：
//
//	为什么需要它——限流管的是「一段时间内发多少」，
//	熔断管的是「上游挂了别打」，但两者之间还缺一层：
//	「上游此刻正在处理多少」。
//
//	生活化比喻：
//	  - RPM 限流 = 餐厅规定每小时接待几桌客人；
//	  - 熔断     = 厨房着火了就停止接单；
//	  - 并发上限 = 餐厅只有 10 张桌子，满座就得排队。
//
//	只有限流没有并发上限时会出现这种局面：
//	上游单请求要处理 60 秒，RPM 限流允许 600/分钟，
//	理论上会同时堆 600 个请求过去——
//	上游的连接池被瞬间打满，其余请求全在排队超时。
//
//	并发上限把这个「瞬时堆积」钉死，
//	让上游始终处在能正常响应的负载水位上。
//
// IMPORTANT: 计数在请求**进入转发前**加、**响应写完后**减，
//
//	而不是在收到响应头时减——
//	流式响应（SSE）收到响应头时上游还在持续产出，
//	提前减会让并发数失真，保护形同虚设。
type inflightLimiter struct {
	// mu 保护 counters。
	mu sync.Mutex
	// counters 是各上游的当前在途请求数。
	counters map[string]int
	// limits 是各上游的并发上限，0 表示不限制。
	limits map[string]int
}

// newInflightLimiter 创建并发限流器。
//
// 参数说明：
//   - limits: [map[string]int] 上游名到并发上限的映射，
//     值为 0 或负数表示该上游不限制并发
//
// 返回说明：
//   - [*inflightLimiter] 并发限流器实例
//
// 使用示例：
//
//	lim := newInflightLimiter(map[string]int{"up-main": 100})
//	if !lim.acquire("up-main") {
//	    // 超过并发上限，拒绝请求
//	}
//	defer lim.release("up-main")
func newInflightLimiter(limits map[string]int) *inflightLimiter {
	cp := make(map[string]int, len(limits))
	for name, limit := range limits {
		cp[name] = limit
	}
	return &inflightLimiter{
		counters: make(map[string]int),
		limits:   cp,
	}
}

// acquire 尝试占用一个并发名额。
//
// 参数说明：
//   - name: [string] 上游名称
//
// 返回说明：
//   - [bool] true 表示占用成功，调用方必须在请求结束后调用 release
//
// 说明：
//
//	未配置上限（0 或负数）时永远放行，
//	这样默认配置不会因为新增这个能力而改变行为。
func (l *inflightLimiter) acquire(name string) bool {
	limit, ok := l.limits[name]
	if !ok || limit <= 0 {
		// 未配置上限：不限并发，直接放行。
		return true
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.counters[name] >= limit {
		return false
	}
	l.counters[name]++
	return true
}

// release 释放一个并发名额。
//
// 参数说明：
//   - name: [string] 上游名称
//
// 说明：
//
//	即使 acquire 未占用名额也允许调用 release——
//	释放时对计数做下限保护，避免负计数把后续请求全部放行。
func (l *inflightLimiter) release(name string) {
	limit, ok := l.limits[name]
	if !ok || limit <= 0 {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.counters[name] > 0 {
		l.counters[name]--
	}
}

// current 返回指定上游当前的在途请求数。
//
// 参数说明：
//   - name: [string] 上游名称
//
// 返回说明：
//   - [int] 当前在途请求数
//
// 说明：
//
//	供健康检查与指标上报使用。
func (l *inflightLimiter) current(name string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counters[name]
}
