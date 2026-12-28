// Package tplimit 实现 TPM/RPM 滑动窗口限流器（PRD 缺口 #9）。
//
// 与额度层（quota 包）的分工：
//   - quota：预算硬上限，预占—结算，窗口只增不减；
//   - tplimit：速率上限，滑动窗口内累计真实 usage，出窗即释放。
//
// 红线约束：限流统计基于真实 usage 结算（extractUsage 的产物），
// 不做任何估算填充——估算值进窗口等于伪造计量数据（PRD 明令禁止）。
// 请求到达时用「窗口内已累计的真实用量 + 本次预估」做准入检查，
// 响应后用真实 usage 结算覆盖差额。
package tplimit

import (
	_ "embed"

	"github.com/magicCzc/EATC/gateway/internal/redisx"
)

// Lua 脚本源码（编译进二进制，不依赖运行时外部文件）。
//
//go:embed scripts/tpm_window.lua
var windowSrc string

// windowScript 是滑动窗口脚本实例，全局复用。
var windowScript = redisx.NewScript(windowSrc)

// 脚本返回码。
//
// 说明：与额度层同理，返回码按脚本语义独立定义。
const (
	// ScriptOK 表示放行 / 结算成功。
	ScriptOK = 0
	// ScriptRejected 表示准入被拒绝（仅 check 模式），
	// 此时返回值为数组 {ScriptRejected, retry_hint_ms}。
	ScriptRejected = 1
)
