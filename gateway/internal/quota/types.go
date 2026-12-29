// Package quota 实现 EATC 的预算硬上限额度层。
//
// 核心范式：预占—结算（Reserve → Settle）。
//
// 为什么必须预占而不是事后扣费：
//
//	PRD 硬约束是「预算硬上限必须在请求路径中做可靠的额度预留或原子检查，
//	不能只依赖异步统计结果」。事后扣费天然有窗口期：
//	在「请求已发出、账本还没更新」的这段空档里，
//	并发请求可以无限穿透上限——超卖已经发生，事后统计只能告诉你超了多少。
//
//	预占把检查点前移到请求发出之前：额度不够就直接拒绝，
//	不可能发出超出预算的请求。
//
// 三层 ID 体系与幂等键：
//
//	request_id  逻辑请求级，跨重试稳定，仅用于观测串联
//	attempt_id  单次尝试级，作为额度幂等键的一部分
//	consumer    消费方（凭证哈希），参与幂等键构造
//
//	幂等键必须绑定 consumer。客户端可以任意设置 x-request-id，
//	若直接把它当幂等键，重复提交同一个 id 就能反复获得免费额度——
//	这不是重试保护，而是额度泄漏漏洞。
package quota

import (
	"errors"
	"fmt"
)

// 错误哨兵。
var (
	// ErrQuotaExceeded 表示额度不足（业务性拒绝，不是系统故障）。
	ErrQuotaExceeded = errors.New("quota: 额度不足")
	// ErrReservationNotFound 表示预占记录不存在。
	ErrReservationNotFound = errors.New("quota: 预占记录不存在")
	// ErrInvalidCost 表示传入的额度参数非法。
	ErrInvalidCost = errors.New("quota: 额度参数非法")
	// ErrInvalidState 表示预占状态不允许当前操作。
	ErrInvalidState = errors.New("quota: 预占状态不允许该操作")
	// ErrRedisUnavailable 表示 Redis 不可用。
	ErrRedisUnavailable = errors.New("quota: redis 不可用")
)

// Scope 描述一次额度检查的作用范围。
//
// 维度是四元组：租户、主体、模型、请求类别。
// 不同维度独立设限，互不干扰——
// 高频 embedding 请求不该吃掉 chat 的预算。
type Scope struct {
	// Namespace 是命名空间，通常是租户 ID。
	Namespace string
	// SubjectID 是主体标识，如应用 ID 或用户 ID，空表示不区分。
	SubjectID string
	// Model 是模型名，空表示不限模型维度。
	Model string
	// Class 是请求类别，如 chat / embedding / rerank。
	Class string
}

// BucketID 生成该作用域对应的桶标识。
//
// 说明：把四元组拼成一个字符串，作为桶 key 的组成部分。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - string: 桶标识，形如 subject|model|class
func (s Scope) BucketID() string {
	return fmt.Sprintf("%s|%s|%s", s.SubjectID, s.Model, s.Class)
}

// Reservation 是预占记录的状态。
type Reservation struct {
	// IdempotencyKey 是幂等键，格式 consumer|attempt_id。
	IdempotencyKey string
	// Scope 是预占的作用范围。
	Scope Scope
	// Reserved 是预占时冻结的额度。
	Reserved int64
	// Actual 是结算时的真实用量，未结算时为 0。
	Actual int64
	// State 是状态机取值。
	State string
}

// 状态机取值。
const (
	// StateReserved 表示已预占，等待结算。
	StateReserved = "reserved"
	// StateSettled 表示已结算。
	StateSettled = "settled"
	// StateReleased 表示已全额释放。
	StateReleased = "released"
	// StateReclaimed 表示已被回收任务归还。
	StateReclaimed = "reclaimed"
)

// ReserveResult 是预占的结果。
type ReserveResult struct {
	// OK 表示预占是否成功。
	OK bool
	// Idempotent 表示命中了已有预占（重复调用同一幂等键）。
	Idempotent bool
	// Reserved 是实际冻结的额度。
	Reserved int64
	// Available 是当前剩余额度，-1 表示该维度不限额。
	Available int64
	// RetryAfter 是建议等待毫秒数。
	RetryAfter int64
}

// SettleResult 是结算的结果。
type SettleResult struct {
	// OK 表示结算是否成功。
	OK bool
	// Idempotent 表示已结算过，未重复退差额。
	Idempotent bool
	// Refund 是退还的额度（实际用量小于预占时为正）。
	Refund int64
	// Delta 是净变化量，正数表示多消耗被记账。
	Delta int64
}

// TokenUsage 是一次调用的真实 Token 用量。
//
// IMPORTANT: 四个维度互不重叠，加起来才是本次请求的总 Token 量。
//
//	Input      —— 未命中缓存、未写缓存的普通输入
//	Cached     —— 命中上游缓存（读缓存）
//	CacheWrite —— 写入上游缓存
//	Output     —— 输出（含推理 Token）
//
//	生活化比喻：把一次请求想象成去图书馆办卡借书——
//	自己带书（Input）、从书架借的（Cached）、
//	现场复印入库（CacheWrite）、抄笔记带走的（Output）。
//	四件事各算各的账，绝不能把「借来的书」再按自带书计一次。
//
// NOTE: 调用方必须按互斥口径传值。
//
//	把「含缓存的总输入」塞进 Input 再把缓存量塞进 Cached，
//	等于把同一批 Token 计费两次。
type TokenUsage struct {
	// Input 是普通输入 Token 数（不含缓存读写部分）。
	Input int
	// Output 是输出 Token 数。
	Output int
	// Cached 是命中缓存（读缓存）的输入 Token 数。
	Cached int
	// CacheWrite 是写入缓存的输入 Token 数。
	CacheWrite int
}

// CostWeights 是五类 Token 的计费权重。
type CostWeights struct {
	// Input 是输入 Token 权重，默认 1。
	Input float64 `json:"input" yaml:"input"`
	// Output 是输出 Token 权重，默认 1。
	Output float64 `json:"output" yaml:"output"`
	// Cached 是缓存命中 Token 权重，默认 0（缓存命中不应重复计费）。
	Cached float64 `json:"cached" yaml:"cached"`
	// CacheWrite 是缓存写入 Token 权重，默认 0。
	//
	// NOTE: 写缓存有真实成本（上游按 1.25x 输入价收费），
	//	但额度侧默认不额外计——额度管的是「用了多少模型能力」，
	//	不是「花了多少钱」，两者由不同的机制负责。
	//	需要精细计费的场景通过租户规则覆盖本权重。
	CacheWrite float64 `json:"cache_write" yaml:"cache_write"`
}

// ChainBucket 是链路预占中的单个预算桶。
//
// 说明：控制面把一条凭证的组织链（企业→部门…→应用）上
// 命中预算的每一层折算成一个桶，链路预占脚本一次性原子冻结全部桶。
// 这是「四层聚合预算」的数据面执行单元。
type ChainBucket struct {
	// BucketID 是完整桶维度（主体|模型|类别），与 Scope.BucketID 同构。
	// 例：应用 ID 为 7、类别 chat 的桶维度是 "application:7||chat"。
	BucketID string
	// Limit 是该桶的预算上限，<= 0 表示不限额。
	Limit int64
}

// DefaultCostWeights 返回默认权重配置。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - CostWeights: 输入输出各计 1，缓存读写不计费
func DefaultCostWeights() CostWeights {
	return CostWeights{Input: 1, Output: 1, Cached: 0, CacheWrite: 0}
}

// Cost 按权重计算额度消耗。
//
// 说明：结果四舍五入取整，用整数计量。
// 浮点累积误差会让额度随请求数漂移，长期看预算对不上账。
//
// IMPORTANT: usage 的四个维度必须互不重叠，
//
//	调用方需保证 Input 不含 Cached 与 CacheWrite，
//	否则缓存 Token 会被按输入价计一次、按缓存权重再计一次——重复扣额度。
//
// 参数说明：
//   - usage: Token 用量
//
// 返回说明：
//   - int64: 加权后的额度消耗
//
// 使用示例：
//
//	w := DefaultCostWeights()
//	cost := w.Cost(TokenUsage{Input: 200, Output: 50, Cached: 800})
//	// 200*1 + 50*1 + 800*0 = 250
func (w CostWeights) Cost(usage TokenUsage) int64 {
	total := float64(usage.Input)*w.Input +
		float64(usage.Output)*w.Output +
		float64(usage.Cached)*w.Cached +
		float64(usage.CacheWrite)*w.CacheWrite
	return int64(total + 0.5)
}
