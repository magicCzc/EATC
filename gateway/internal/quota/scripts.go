package quota

import (
	_ "embed"

	"github.com/magicCzc/EATC/gateway/internal/redisx"
)

// Lua 脚本源码（编译进二进制，不依赖运行时外部文件）。
//
//go:embed scripts/reserve.lua
var reserveSrc string

//go:embed scripts/settle.lua
var settleSrc string

//go:embed scripts/release.lua
var releaseSrc string

//go:embed scripts/reclaim.lua
var reclaimSrc string

//go:embed scripts/reclaim_ns.lua
var reclaimNamespaceSrc string

//go:embed scripts/reserve_chain.lua
var reserveChainSrc string

//go:embed scripts/settle_chain.lua
var settleChainSrc string

//go:embed scripts/release_chain.lua
var releaseChainSrc string

// 脚本实例。全局复用，避免重复解析。
var (
	reserveScript = redisx.NewScript(reserveSrc)
	settleScript  = redisx.NewScript(settleSrc)
	releaseScript = redisx.NewScript(releaseSrc)
	reclaimScript = redisx.NewScript(reclaimSrc)
	// 命名空间级回收脚本，一次覆盖该租户的全部桶。
	reclaimNamespaceScript = redisx.NewScript(reclaimNamespaceSrc)

	reserveChainScript = redisx.NewScript(reserveChainSrc)
	settleChainScript  = redisx.NewScript(settleChainSrc)
	releaseChainScript = redisx.NewScript(releaseChainSrc)
)

// 脚本返回码。
//
// 说明：返回码按脚本分别定义，不共用一套全局枚举。
// 各脚本的码位含义并不一致（例如 reserve 的 1 是「额度不足」，
// 而 settle 的 1 是「预占记录不存在」），
// 共用枚举会导致语义错配——把「状态不允许结算」误报成「预占不存在」，
// 调用方无从察觉，静默走到错误分支。
//
// 通用返回码（reserve / settle / release 语义一致）。
const (
	// ScriptOK 表示脚本正常执行。
	ScriptOK = 0
	// ScriptIdempotent 表示命中已有记录，未重复扣减或退还。
	ScriptIdempotent = 2
	// ScriptInvalid 表示参数非法。
	ScriptInvalid = 3
)

// reserve.lua 专属返回码。
const (
	// ScriptReserveExceeded 表示额度不足，预占被拒绝。
	ScriptReserveExceeded = 1
)

// settle.lua / release.lua 专属返回码。
const (
	// ScriptRecordNotFound 表示预占记录不存在。
	ScriptRecordNotFound = 1
)

// settle.lua 专属返回码。
const (
	// ScriptSettleBadState 表示预占已处于终态，不允许结算。
	ScriptSettleBadState = 4
)

// 链路脚本（reserve_chain / settle_chain / release_chain）专属返回码。
//
// 说明：链路脚本在单桶语义之上多了一个「桶列表为空」的参数类错误，
// 复用 4 号位（单桶 settle 的「状态不允许」）表达，
// 调用方在 reserve 阶段把 4 视为参数错误。
const (
	// ScriptChainEmpty 表示链路脚本收到空桶列表。
	ScriptChainEmpty = 4
)
