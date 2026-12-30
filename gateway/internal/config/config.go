// Package config 提供网关配置的数据结构与加载逻辑。
//
// 配置采用「代码内置默认值 + YAML 覆盖」的方式：默认值保证零配置即可启动，
// YAML 用于本机调试与后续控制面下发前的过渡形态。
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/secretbox"
	"gopkg.in/yaml.v3"
)

// MinReplayBodyBytes 是降级重放所需的最小请求体上限（字节）。
//
// 说明：
//
//	降级重放要求把请求体完整缓存下来（供后续候选上游重放）。
//	入口硬上限若低于这个值，就会出现「能通过入口却拿不到快照」的
//	请求体——降级能力被静默削弱。
//
//	该常量是「入口上限」与「降级重放」两个能力的契约边界，
//	放在配置包是因为它同时约束配置校验与运行期行为。
const MinReplayBodyBytes = 10 << 20

// Config 是网关的完整配置。
type Config struct {
	Server         ServerConfig         `yaml:"server"`
	Upstreams      []UpstreamConfig     `yaml:"upstreams"`
	Routes         []RouteConfig        `yaml:"routes"`
	RateLimit      RateLimitConfig      `yaml:"ratelimit"`
	CircuitBreaker CircuitBreakerConfig `yaml:"circuit_breaker"`
	Metrics        MetricsConfig        `yaml:"metrics"`
	Quota          QuotaConfig          `yaml:"quota"`
	// PolicyRules 是 TPM/RPM 限流（策略下发）配置。
	//
	// 说明：策略规则（policy_rules 表）由控制面按 published 状态
	// 下发给网关执行。规则源与额度层相同（控制面 HTTP 接口），
	// 端点与令牌复用 telemetry 段。
	PolicyRules PolicyRulesConfig `yaml:"policy_rules"`
	// RouteRules 是多部署路由规则下发配置（Fallback 与权重）。
	//
	// 说明：路由规则（models → model_deployments → providers）由控制面
	// 装配成候选链下发，网关按「优先级分组 + 组内加权随机 + 失败降级」
	// 执行真正的模型路由。端点与令牌复用 telemetry 段。
	RouteRules RouteRulesConfig `yaml:"route_rules"`
	// Retry 是重试与退避配置。
	//
	// 说明：
	//
	//	重试（同一上游再试一次）与降级（换上游）是两个独立维度：
	//	降级不需要等（换的是另一套资源），重试必须等
	//	（故障上游需要时间恢复，立刻重试大概率还是失败）。
	//	默认关闭，行为与未引入本能力完全一致。
	Retry RetryConfig `yaml:"retry"`
	// CredentialAuth 是入口凭证强制校验配置（P4-2）。
	//
	// 说明：凭证目录（生效凭证的哈希清单）由控制面下发，
	// 网关据此判定调用方凭证是否真实有效。端点与令牌复用 telemetry 段。
	CredentialAuth CredentialAuthConfig `yaml:"credential_auth"`
	// InjectionGuard 是提示词注入检测配置（P4-4）。
	//
	// 说明：检测请求体中的注入痕迹并记录，默认不阻断。
	InjectionGuard InjectionGuardConfig `yaml:"injection_guard"`
	// AgentGovernance 是智能体治理（熔断）配置（P4-7）。
	AgentGovernance AgentGovernanceConfig `yaml:"agent_governance"`
	// Telemetry 是用量事件上报配置。
	Telemetry TelemetryConfig `yaml:"telemetry"`
	// ResponseCache 是精确键响应缓存配置（P2-2）。
	ResponseCache ResponseCacheConfig `yaml:"response_cache"`
	// RequestLimits 是入口请求体硬上限配置。
	//
	// 说明：
	//
	//	这是网关的「体重秤」——在请求体进入系统之前就拦住超重的，
	//	而不是等它读完了才发现太大。
	RequestLimits RequestLimitsConfig `yaml:"request_limits"`
	// OTLP 是 OTLP/HTTP JSON 链路追踪导出配置。
	//
	// 说明：
	//
	//	trace_id 让「一个请求经过的每一站」有了统一的快递单号，
	//	本配置决定把网关这一跳的 span 寄到哪个链路后端。
	OTLP OTLPConfig `yaml:"otlp"`

	// configDir 是配置文件所在目录（绝对路径），
	// 用于把配置里的相对路径解析成与进程 cwd 无关的绝对路径。
	// 由 Load 在读取文件时写入；使用内置默认配置时为空。
	configDir string
}

// ResolvePath 把配置文件中的相对路径解析为绝对路径。
//
// 参数说明：
//   - p: [string] 配置中的路径
//
// 返回说明：
//   - string: 绝对路径；p 本身是绝对路径或无配置文件时原样返回
//
// 说明：
//
//	相对路径一律以「配置文件所在目录」为基准解析，
//	与进程从哪里启动无关——网关既可能从项目根启动
//	（README 的用法），也可能从 runtime 目录启动（启动脚本用法）。
func (c *Config) ResolvePath(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	if c.configDir == "" {
		return p
	}
	return filepath.Join(c.configDir, p)
}

// ServerConfig 是监听与超时相关配置。
type ServerConfig struct {
	// Listen 是监听地址，如 "127.0.0.1:8080"。
	Listen string `yaml:"listen"`
	// ReadTimeout 是读请求体超时。SSE 长连接场景下只作用于读取请求头与请求体。
	ReadTimeout time.Duration `yaml:"read_timeout"`
	// WriteTimeout 是写响应超时。SSE 需要长连接，这里默认 0 表示不限制。
	WriteTimeout time.Duration `yaml:"write_timeout"`
	// IdleTimeout 是 keep-alive 空闲连接超时。
	IdleTimeout time.Duration `yaml:"idle_timeout"`
}

// UpstreamConfig 描述一个上游后端（Phase 0 即 New API）。
type UpstreamConfig struct {
	// Name 是上游的唯一名称，被 routes 引用。
	Name string `yaml:"name"`
	// Target 是上游基础地址，如 "http://127.0.0.1:3000"。
	Target string `yaml:"target"`
	// Timeout 是转发到该上游的请求超时。SSE 请求需足够大或设为 0 不超时。
	Timeout time.Duration `yaml:"timeout"`
	// ResponseIdleTimeout 是响应体两次数据到达之间的最大空闲时长。
	//
	// 说明：
	//
	//	Timeout 只覆盖到「响应头到达」为止（ResponseHeaderTimeout）。
	//	响应头到达后，上游可能长时间不吐数据——
	//	此时连接仍被占用，且网关侧毫无察觉。
	//	本项专门管这段「已开始响应但卡住」的窗口。
	//
	//	WHY 用「空闲间隔」而不是「总时长」：
	//	SSE 流式响应可能持续几分钟甚至更久，
	//	总时长超时会误杀正常的流式请求。
	//	空闲超时只在上游「本该吐数据却没吐」时才触发，
	//	流式请求只要持续有数据就不会被误杀。
	//
	//	生活化比喻：总时长是「整顿饭限时」，
	//	空闲超时是「厨师超过 N 分钟没上菜就撤单」——
	//	后者不会因为菜上得慢而赶走客人，但能发现厨房罢工。
	//
	//	0 表示不限制（沿用旧行为）。
	ResponseIdleTimeout time.Duration `yaml:"response_idle_timeout"`
	// DialTimeout 是与上游建立连接（TCP + TLS）的超时。
	//
	// 说明：
	//
	//	IMPORTANT: 这是补齐的关键缺口。
	//	Go 的 http.Transport 默认 DialContext 为 nil，
	//	走系统默认行为——建连可能挂死几十秒，
	//	期间连接槽一直被占着。
	//	上游若在网络层黑洞（丢包不回 RST），
	//	没有这个超时连接会一直挂着。
	//
	//	0 表示使用内置默认值（10 秒）。
	DialTimeout time.Duration `yaml:"dial_timeout"`
	// TLSHandshakeTimeout 是 TLS 握手超时。
	//
	// 说明：
	//
	//	与 DialTimeout 分开是因为它们的失败模式不同：
	//	DialTimeout 覆盖 TCP 建连（含 DNS 解析），
	//	TLSHandshakeTimeout 覆盖建连之后的握手协商。
	//	合并成一个会让其中一个阶段失去独立调节能力。
	//
	//	0 表示使用内置默认值（10 秒）。
	TLSHandshakeTimeout time.Duration `yaml:"tls_handshake_timeout"`
	// Credential 是转发到该上游时使用的凭证。
	//
	// 说明：
	//
	//	调用方带的是 EATC 自签的应用凭证（sk-eatc-xxx），
	//	New API 不认识它。New API 在本架构里只承担「渠道凭证层」职责，
	//	因此网关转发时要用渠道凭证替换调用方凭证。
	//
	//	留空表示原样透传调用方的 Authorization 头。
	Credential string `yaml:"credential"`
	// ProviderSlug 是该上游对应的供应商标识。
	//
	// 说明：控制面下发的路由规则按供应商标识关联上游，
	// 网关据此把「模型 → 候选部署链」翻译成具体转发目标。
	// 留空表示该上游不参与控制面路由（仅由静态 routes 规则使用）。
	ProviderSlug string `yaml:"provider_slug"`
	// MaxConcurrent 是该上游允许的同时在途请求数，0 表示不限制。
	//
	// 说明：
	//
	//	限流管的是「一段时间内发多少」，
	//	这个管的是「此刻同时压多少」——
	//	两者缺一不可。
	//
	//	生活化比喻：RPM 是「每小时接待几桌」，
	//	并发上限是「店里只有 10 张桌子」。
	//	只有限制接待速度而不限制同时占桌，
	//	客人照样会挤满门口、把后厨压垮。
	//
	//	典型取值：按上游实际并发能力设置，
	//	如上游单请求耗时 30 秒、期望并发不超过 20，
	//	则设 20 并配合 40 RPM 的限流。
	MaxConcurrent int `yaml:"max_concurrent"`
}

// RouteConfig 描述一条路径到上游的路由规则。
type RouteConfig struct {
	// PathPrefix 是路由前缀，命中规则为前缀匹配。
	PathPrefix string `yaml:"path_prefix"`
	// Upstream 指向 upstreams 中的某个 Name。
	Upstream string `yaml:"upstream"`
	// StripPrefix 为 true 时转发前剥离 PathPrefix。
	StripPrefix bool `yaml:"strip_prefix"`
	// AuthRequired 为 true 时校验客户端 API Key。
	AuthRequired bool `yaml:"auth_required"`
}

// RateLimitConfig 是限流配置。
type RateLimitConfig struct {
	// Enabled 为总开关。
	Enabled bool `yaml:"enabled"`
	// DefaultRPM 是未识别到调用方身份时的兜底 RPM。
	DefaultRPM int `yaml:"default_rpm"`
	// PerKeyRPM 是单个 API Key 的 RPM 上限，0 表示不单独限制。
	PerKeyRPM int `yaml:"per_key_rpm"`
	// Burst 是令牌桶的突发容量倍数。
	Burst int `yaml:"burst"`
}

// CircuitBreakerConfig 是熔断配置。
type CircuitBreakerConfig struct {
	// Enabled 为总开关。
	Enabled bool `yaml:"enabled"`
	// FailureThreshold 是连续失败多少次后打开熔断。
	FailureThreshold int `yaml:"failure_threshold"`
	// Cooldown 是熔断打开后的冷却时间，冷却结束进入半开状态试探。
	Cooldown time.Duration `yaml:"cooldown"`
	// HalfOpenMaxProbes 是半开状态下最多同时放行的探测请求数。
	//
	// 说明：
	//
	//	冷却结束并不代表上游已经恢复，只是「可以试着打一下」。
	//	半开期只放行这么多个探测请求，其余请求继续拒绝，
	//	避免用一个还没恢复的上游去承接全量流量——那会把刚要恢复的上游再打死。
	//	0 表示用默认 1 个（最保守，只放一个探测）。
	HalfOpenMaxProbes int `yaml:"half_open_max_probes"`
	// Shared 决定熔断状态是否跨副本共享。
	//
	// 说明：
	//
	//	本地熔断器的状态在进程内存里，多副本部署时每个副本各数各的失败，
	//	实际阈值被放大成「副本数 × 配置阈值」。
	//	启用后状态存进 Redis（Lua 脚本原子执行），所有副本数同一本账。
	//	Redis 不可用时运行期按 fail-open 放行（保护失效但业务不受影响）。
	Shared bool `yaml:"shared"`
	// RedisAddr 是共享熔断状态的 Redis 地址，多个用逗号分隔。
	RedisAddr string `yaml:"redis_addr"`
	// RedisPassword 是 Redis 认证密码。
	RedisPassword string `yaml:"redis_password"`
	// RedisDB 是 Redis 数据库编号。
	RedisDB int `yaml:"redis_db"`
	// KeyPrefix 是状态 key 前缀，与其他系统隔离。
	KeyPrefix string `yaml:"key_prefix"`
}

// MetricsConfig 是指标暴露配置。
type MetricsConfig struct {
	// Enabled 为总开关。
	Enabled bool `yaml:"enabled"`
	// Path 是指标暴露路径。
	Path string `yaml:"path"`
}

// QuotaConfig 是额度层配置。
type QuotaConfig struct {
	// Enabled 为总开关。关闭时不做任何额度检查。
	Enabled bool `yaml:"enabled"`
	// RedisAddr 是 Redis 地址，多个用逗号分隔。
	RedisAddr string `yaml:"redis_addr"`
	// RedisPassword 是 Redis 认证密码。
	RedisPassword string `yaml:"redis_password"`
	// RedisDB 是 Redis 数据库编号。
	RedisDB int `yaml:"redis_db"`
	// KeyPrefix 是额度 key 前缀，用于与其他系统隔离。
	KeyPrefix string `yaml:"key_prefix"`
	// TenantsFile 是多租户规则文件路径，空表示单租户静态模式。
	//
	// 说明：文件支持热更新（mtime 轮询），规则按凭证哈希匹配租户。
	// rules_source 为 file 时生效；api 模式下退化为兜底文件。
	TenantsFile string `yaml:"tenants_file"`
	// RulesSource 是规则来源：file（本地 YAML 文件）或 api（控制面下发）。
	//
	// 说明：api 模式下网关周期拉取控制面的额度规则接口并热更新，
	// 端点与令牌复用 telemetry 段的 control_plane_url / service_token。
	// 空值视为 file。
	RulesSource string `yaml:"rules_source"`
	// RulesPollInterval 是 api 模式的拉取间隔（秒），0 表示用默认 5 秒。
	RulesPollInterval int `yaml:"rules_poll_interval"`
	// Namespace 是租户命名空间。
	Namespace string `yaml:"namespace"`
	// SubjectID 是主体标识（应用 ID 等），空表示不区分主体维度。
	SubjectID string `yaml:"subject_id"`
	// Class 是请求类别，如 chat / embedding。
	Class string `yaml:"class"`
	// Limit 是预算上限（加权 Token 数），<= 0 表示不限额。
	Limit int64 `yaml:"limit"`
	// ReserveCost 是预占额度。0 表示按输入 Token 估算。
	ReserveCost int64 `yaml:"reserve_cost"`
	// ReservationTTL 是预占有效期（秒）。
	ReservationTTL int64 `yaml:"reservation_ttl"`
	// FailOpen 决定 Redis 不可用时是否放行。
	//
	// 说明：true 表示放行（可用性优先，预算上限在故障期间失效），
	// false 表示拒绝（预算硬约束优先）。生产环境应为 false。
	FailOpen bool `yaml:"fail_open"`
	// ReclaimEnabled 是悬挂预占回收任务的开关。
	//
	// 说明：上游返回异常或网关进程崩溃时，预占了额度却从未结算，
	// 这部分额度会被永久冻结，租户的可用预算被凭空占用。
	// 开启后由后台任务按截止时间扫描并归还。
	//
	// IMPORTANT: 关闭它等于接受额度缓慢泄漏，
	// 仅在明确不需要预算硬上限时才可关闭。
	ReclaimEnabled bool `yaml:"reclaim_enabled"`
	// ReclaimIntervalSec 是回收任务的扫描间隔（秒），0 表示用默认 60。
	ReclaimIntervalSec int `yaml:"reclaim_interval_sec"`
	// ReclaimBatchSize 是单次扫描处理的最大条数，0 表示用默认 200。
	ReclaimBatchSize int `yaml:"reclaim_batch_size"`
	// InputWeight 是输入 Token 的额度权重。
	InputWeight float64 `yaml:"input_weight"`
	// OutputWeight 是输出 Token 的额度权重。
	OutputWeight float64 `yaml:"output_weight"`
	// CachedWeight 是缓存命中（读缓存）Token 的额度权重。
	//
	// 说明：默认 0，缓存命中不应重复计费。
	CachedWeight float64 `yaml:"cached_weight"`
	// CacheWriteWeight 是缓存写入 Token 的额度权重。
	//
	// 说明：默认 0。写缓存有真实上游成本（约为输入价的 1.25 倍），
	// 但额度管的是「用了多少模型能力」，不是「花了多少钱」，
	// 两者由不同机制负责。需要精细计费的场景可按租户覆盖本权重。
	CacheWriteWeight float64 `yaml:"cache_write_weight"`
}

// PolicyRulesConfig 是策略规则（TPM/RPM 限流）下发配置。
type PolicyRulesConfig struct {
	// Enabled 为总开关。关闭时网关不做任何策略限流。
	Enabled bool `yaml:"enabled"`
	// RedisAddr 是 Redis 地址，与额度层可共用实例。
	RedisAddr string `yaml:"redis_addr"`
	// RedisPassword 是 Redis 认证密码。
	RedisPassword string `yaml:"redis_password"`
	// RedisDB 是 Redis 数据库编号。
	RedisDB int `yaml:"redis_db"`
	// KeyPrefix 是限流键前缀，与额度键前缀分开。
	KeyPrefix string `yaml:"key_prefix"`
	// WindowSec 是滑动窗口长度（秒），默认 60（每分钟窗口）。
	WindowSec int `yaml:"window_sec"`
	// RulesPollInterval 是规则拉取间隔（秒），0 表示用默认 5 秒。
	RulesPollInterval int `yaml:"rules_poll_interval"`
	// FailOpen 决定 Redis 不可用时是否放行。
	//
	// 说明：限流是可用性保护而非预算硬约束，
	// 默认 true（放行）；生产若要求严格限流可设 false。
	FailOpen *bool `yaml:"fail_open"`
}

// RouteRulesConfig 是多部署路由规则下发配置。
//
// 说明：
//
//	路由规则由控制面按「逻辑模型 → 候选部署链」装配下发，
//	网关按「优先级分组 + 组内加权随机 + 失败降级」执行。
//	关闭时网关退化为静态路由（routes 段配置的单上游转发），
//	行为与本配置引入前完全一致。
type RouteRulesConfig struct {
	// Enabled 为总开关。关闭时网关不做控制面路由决策。
	Enabled bool `yaml:"enabled"`
	// RulesPollInterval 是规则拉取间隔（秒），0 表示用默认 5 秒。
	RulesPollInterval int `yaml:"rules_poll_interval"`
	// FallbackEnabled 为是否在上游失败时降级到候选链的下一个部署。
	//
	// IMPORTANT: 降级会产生额外上游调用，
	// 因此必须保证额度幂等键按「尝试」维度区分（attempt_id），
	// 否则降级重试会被幂等检查吞掉，造成超卖。
	FallbackEnabled bool `yaml:"fallback_enabled"`
}

// RequestLimitsConfig 是入口请求体硬上限配置。
//
// 说明：
//
//	此前只有「降级重放上限」（10MB）——
//	它的语义是「超过就不做快照、降级不可用」，
//	但请求体照样会被读完并转发给上游，
//	也就是说超大的请求体依然会占满内存与带宽。
//
//	本配置提供真正的入口硬上限：
//	超过上限的请求在入口就被拒绝（413），
//	不会读到内存里、不会转发给上游、不消耗额度。
type RequestLimitsConfig struct {
	// MaxBodyBytes 是允许的请求体最大字节数。
	//
	// 说明：
	//
	//	取值必须 >= 降级重放上限（10MB），
	//	否则会出现「小于入口上限但大于重放上限」的请求体，
	//	它们能通过入口却拿不到快照，降级能力被静默削弱。
	//
	//	0 表示不限制（不推荐：失去了入口防护的意义）。
	MaxBodyBytes int64 `yaml:"max_body_bytes"`
}

// RetryConfig 是重试与退避配置。
//
// 说明：
//
//	「重试」= 同一个上游再试一次；
//	「降级」= 换到候选链的下一个上游（由 route_rules.fallback_enabled 控制）。
//	两者独立：重试解决瞬时故障（连接重置、502/503），
//	降级解决上游不可用（配额耗尽、区域故障）。
type RetryConfig struct {
	// Enabled 为总开关。关闭时网关不做任何重试。
	//
	// 说明：默认关闭。开启前应确认上游能承受重试带来的额外调用，
	// 且业务侧的超时预算留有余量。
	Enabled bool `yaml:"enabled"`
	// MaxAttempts 是单个上游的最大尝试次数（含首次）。
	//
	// 说明：1 表示只试一次不重试；3 表示首次 + 最多 2 次重试。
	// 每次重试都会产生一次真实的上游调用与真实的上游消耗。
	MaxAttempts int `yaml:"max_attempts"`
	// InitialBackoff 是第一次重试前的等待时长。
	//
	// 说明：典型取值 100ms~500ms。太短等于没退避，
	// 太长会明显拉高请求总时长。
	InitialBackoff time.Duration `yaml:"initial_backoff"`
	// MaxBackoff 是单次退避的时长上限。
	//
	// 说明：指数退避必须封顶，否则重试次数一多，
	// 单次等待就能到分钟级。
	MaxBackoff time.Duration `yaml:"max_backoff"`
	// Multiplier 是退避的指数倍数。
	//
	// 说明：2 表示 100ms → 200ms → 400ms。
	// 1 表示固定间隔（不做指数增长）。
	Multiplier float64 `yaml:"multiplier"`
	// JitterRatio 是抖动比例，取值范围 [0,1]。
	//
	// 说明：抖动把同一波并发请求的重试时刻散开，
	// 避免上游刚恢复就被集体重试再次打挂（惊群效应）。
	// 0 表示不抖动，0.5 表示在基准值的 ±50% 区间内随机。
	JitterRatio float64 `yaml:"jitter_ratio"`
	// TotalBudget 是单次请求所有退避的总时长上限。
	//
	// 说明：「候选数 × 重试次数 × 退避时长」是乘法关系，
	// 不封顶时能把一个请求拖到几十秒。0 表示不限制。
	TotalBudget time.Duration `yaml:"total_budget"`
	// RetryableStatus 是可重试的 HTTP 状态码列表。
	//
	// 说明：只重试「瞬时故障」，不重试「确定性错误」。
	// 4xx 是调用方的问题（换上游重试也一样错），501 是上游不支持该能力，
	// 重试一万次也没用。默认只含 502/503/504。
	RetryableStatus []int `yaml:"retryable_status"`
}

// CredentialAuthConfig 是入口凭证强制校验配置。
type CredentialAuthConfig struct {
	// Enabled 为总开关。关闭时网关只按身份分桶，不校验凭证真伪。
	Enabled bool `yaml:"enabled"`
	// CatalogPollInterval 是凭证目录拉取间隔（秒），0 表示用默认 5 秒。
	CatalogPollInterval int `yaml:"catalog_poll_interval"`
	// FailOpen 为 true 时，凭证目录不可用则放行请求。
	//
	// IMPORTANT: 默认应为 false（fail-close）。
	// 目录不可用时放行等于把入口洞开——任何人都能带着任意字符串进来。
	// 仅在「控制面不可用时必须保流量」这类明确取舍下才设为 true，
	// 且此时应清楚这意味着鉴权形同虚设。
	FailOpen bool `yaml:"fail_open"`
}

// InjectionGuardConfig 是提示词注入检测配置（P4-4）。
//
// 说明：
//
//	默认只「检测并记录」，不阻断请求——
//	检测器对正常技术对话存在误伤可能（哪怕已做了大量收敛），
//	直接阻断会让业务方无法接受。
//
//	BlockThreshold 大于 0 时，达到该风险分的请求会被拒绝。
//	建议只在确认误伤率可接受后再开启。
type InjectionGuardConfig struct {
	// Enabled 为总开关。关闭时网关不做任何注入检测。
	Enabled bool `yaml:"enabled"`

	// BlockThreshold 是阻断阈值（0-1），0 表示只检测不阻断。
	//
	// 说明：
	//
	//	取值参考：0.8 是检测器内部的高风险阈值，
	//	一般与它保持一致——低于这个值的命中属于「可疑但可能是正常」。
	BlockThreshold float64 `yaml:"block_threshold"`

	// MaxScanBytes 是单次请求参与检测的最大字节数，0 表示用默认 64KiB。
	//
	// 说明：
	//
	//	超长请求（长文档、批量数据）扫描成本高且命中概率低，
	//	截断可避免检测拖慢主链路。
	MaxScanBytes int `yaml:"max_scan_bytes"`
}

// AgentGovernanceConfig 是智能体治理（熔断）配置（P4-7）。
//
// 说明：
//
//	智能体身份是「声明式」的：调用方在 X-Eatc-Agent 头里声明自己的标识，
//	网关把声明与控制面下发的禁用名单核对，命中即拒绝。
//
//	注意：身份声明与熔断是两个开关控制的独立行为——
//	关掉熔断（Enabled=false）不影响身份被上报到控制面落审计流水，
//	因为「全程日志留痕」是治理的底线要求，不该随熔断开关一起消失。
type AgentGovernanceConfig struct {
	// Enabled 为熔断总开关。关闭时网关不做熔断判定。
	//
	// 说明：
	//
	//	即使关闭，X-Eatc-Agent 头声明的身份仍会随用量事件上报，
	//	用于控制面的行为审计流水。
	Enabled bool `yaml:"enabled"`

	// BlocklistPollInterval 是禁用名单拉取间隔（秒），0 表示用默认 5 秒。
	BlocklistPollInterval int `yaml:"blocklist_poll_interval"`

	// FailOpen 为 true 时，禁用名单不可用则放行请求。
	//
	// IMPORTANT: 默认应为 false（fail-close）。
	// 名单不可用时放行等于把熔断能力洞开——
	// 被禁用的智能体会在控制面故障期间畅通无阻。
	// 仅在「控制面不可用时必须保流量」这类明确取舍下才设为 true。
	FailOpen bool `yaml:"fail_open"`
}

// TelemetryConfig 是用量事件上报配置。
//
// 说明：
//
//	网关不直连数据库，用量事件通过控制面摄取接口落库。
//	上报走独立的服务令牌，与用户 JWT 分开。
type TelemetryConfig struct {
	// Enabled 为总开关。关闭时网关不上报任何用量事件。
	Enabled bool `yaml:"enabled"`
	// ControlPlaneURL 是控制面基地址，如 "http://127.0.0.1:8081"。
	ControlPlaneURL string `yaml:"control_plane_url"`
	// ServiceToken 是数据面上报用的服务令牌。
	//
	// 说明：与控制面 ingest.service_token 必须一致。
	ServiceToken string `yaml:"service_token"`
	// QueueSize 是内存事件队列长度，0 表示用默认值。
	QueueSize int `yaml:"queue_size"`
	// BatchSize 是单次上报的最大条数，0 表示用默认值。
	BatchSize int `yaml:"batch_size"`
	// FlushInterval 是刷新间隔（秒），0 表示用默认值。
	FlushInterval int `yaml:"flush_interval"`
	// RequestTimeout 是单次上报超时（秒），0 表示用默认值。
	RequestTimeout int `yaml:"request_timeout"`
	// SpoolDir 是本地兜底目录，为空表示不落盘。
	SpoolDir string `yaml:"spool_dir"`
}

// ResponseCacheConfig 是精确键响应缓存配置（P2-2）。
//
// 说明：
//
//	对非流式、确定性参数的 chat/completions 请求，
//	用「SHA-256(模型+归一化请求体)」做键缓存完整响应快照。
//	命中直接回放，跳过上游推理与额度结算（成本优化层）。
//	缓存按消费方哈希隔离——跨租户绝不共享。
type ResponseCacheConfig struct {
	// Enabled 为总开关。关闭时网关不做任何响应缓存。
	Enabled bool `yaml:"enabled"`
	// RedisAddr 是 Redis 地址，与额度/限流层可共用实例。
	RedisAddr string `yaml:"redis_addr"`
	// RedisPassword 是 Redis 认证密码。
	RedisPassword string `yaml:"redis_password"`
	// RedisDB 是 Redis 数据库编号。
	RedisDB int `yaml:"redis_db"`
	// TTLSeconds 是缓存有效期（秒），0 表示用默认 3600。
	TTLSeconds int `yaml:"ttl_seconds"`
	// MaxBodyBytes 是响应体缓存上限（字节），0 表示用默认 1MiB。
	MaxBodyBytes int `yaml:"max_body_bytes"`
}

// OTLPConfig 是 OTLP/HTTP JSON 链路追踪导出配置。
//
// 说明：
//
//	链路追踪像快递单号：trace_id 是整条调用链的运单号，
//	一个请求经过的每一站（业务应用 → 网关 → 上游模型）都挂着
//	同一个单号，出问题时按单号一查，哪一站慢了、哪一站丢了件
//	一目了然。
//
//	导出走 OTLP/HTTP JSON 协议（POST {endpoint}/v1/traces，
//	Content-Type: application/json），是 OpenTelemetry 官方规范，
//	端点一般指向 OpenTelemetry Collector 的 4318 端口。
type OTLPConfig struct {
	// Enabled 为总开关。关闭时网关不导出任何 span。
	Enabled bool `yaml:"enabled"`
	// Endpoint 是 OTLP/HTTP 后端基地址，如 "http://127.0.0.1:4318"。
	Endpoint string `yaml:"endpoint"`
	// ServiceName 是 resource 属性 service.name 的取值，
	// 链路后端按它区分数据来源。
	ServiceName string `yaml:"service_name"`
	// SampleRatio 是采样率，取值 [0,1]。
	//
	// 说明：1.0 全量采集；0.1 表示每 10 条留 1 条。
	// 这是网关自己的采样决策，与调用方 traceparent 里的
	// 采样标志无关（那是调用方链路的决策）。
	SampleRatio float64 `yaml:"sample_ratio"`
	// BatchSize 是单次导出的最大 span 数，0 表示用默认值。
	BatchSize int `yaml:"batch_size"`
	// FlushInterval 是刷新间隔（秒），凑不满一批也按这个间隔发走。
	// 0 表示用默认值。
	FlushInterval int `yaml:"flush_interval"`
	// QueueSize 是内存队列长度，满时丢弃 span 并记 Warn，
	// 绝不阻塞请求路径。0 表示用默认值。
	QueueSize int `yaml:"queue_size"`
	// Timeout 是单次导出超时（秒），0 表示用默认值。
	Timeout int `yaml:"timeout"`
}

// Default 返回内置默认配置。
//
// 默认值面向 Phase 0 本机验证场景：入口监听 8080，透传到本机 New API 的 3000 端口。
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			Listen:       "127.0.0.1:8080",
			ReadTimeout:  30 * time.Second,
			WriteTimeout: 0,
			IdleTimeout:  120 * time.Second,
		},
		Upstreams: []UpstreamConfig{
			{Name: "newapi", Target: "http://127.0.0.1:3000", Timeout: 300 * time.Second},
		},
		Routes: []RouteConfig{
			{PathPrefix: "/v1/", Upstream: "newapi", AuthRequired: false},
			{PathPrefix: "/api/", Upstream: "newapi", AuthRequired: false},
		},
		RateLimit: RateLimitConfig{
			Enabled:    true,
			DefaultRPM: 600,
			PerKeyRPM:  120,
			Burst:      2,
		},
		CircuitBreaker: CircuitBreakerConfig{
			Enabled:           true,
			FailureThreshold:  5,
			Cooldown:          30 * time.Second,
			HalfOpenMaxProbes: 1,
			Shared:            false,
			RedisAddr:         "127.0.0.1:6379",
			KeyPrefix:         "eatc:cb",
		},
		Metrics: MetricsConfig{
			Enabled: true,
			Path:    "/metrics",
		},
		Quota: QuotaConfig{
			Enabled:            false,
			RedisAddr:          "127.0.0.1:6379",
			RedisDB:            0,
			KeyPrefix:          "eatc:q",
			Namespace:          "default",
			Class:              "chat",
			Limit:              0,
			ReservationTTL:     300,
			FailOpen:           false,
			ReclaimEnabled:     true,
			ReclaimIntervalSec: 60,
			ReclaimBatchSize:   200,
			InputWeight:        1,
			OutputWeight:       1,
			CachedWeight:       0,
			CacheWriteWeight:   0,
		},
		PolicyRules: PolicyRulesConfig{
			Enabled:   false,
			RedisAddr: "127.0.0.1:6379",
			RedisDB:   0,
			KeyPrefix: "eatc:tl",
			WindowSec: 60,
			FailOpen:  boolPtr(true),
		},
		RouteRules: RouteRulesConfig{
			Enabled:           false,
			RulesPollInterval: 5,
			FallbackEnabled:   true,
		},
		Retry: RetryConfig{
			Enabled:         false,
			MaxAttempts:     2,
			InitialBackoff:  100 * time.Millisecond,
			MaxBackoff:      2 * time.Second,
			Multiplier:      2,
			JitterRatio:     0.5,
			TotalBudget:     5 * time.Second,
			RetryableStatus: []int{502, 503, 504},
		},
		RequestLimits: RequestLimitsConfig{
			// 32MB 覆盖绝大多数推理请求（含图片 base64 的多模态请求），
			// 同时给单进程内存留出余量。
			MaxBodyBytes: 32 << 20,
		},
		CredentialAuth: CredentialAuthConfig{
			Enabled:             false,
			CatalogPollInterval: 5,
			// NOTE: 默认 fail-close。目录拉不到就拒绝，
			// 而不是放行——放行等于把入口洞开。
			FailOpen: false,
		},
		InjectionGuard: InjectionGuardConfig{
			Enabled: false,
			// NOTE: 默认只检测不阻断。检测器对正常技术对话
			// 存在误伤可能，直接阻断会让业务方无法接受。
			BlockThreshold: 0,
			MaxScanBytes:   64 * 1024,
		},
		AgentGovernance: AgentGovernanceConfig{
			Enabled: false,
			// NOTE: 默认 fail-close。名单不可用时放行等于把熔断能力洞开。
			FailOpen: false,
		},
		Telemetry: TelemetryConfig{
			Enabled:         false,
			ControlPlaneURL: "http://127.0.0.1:8081",
			QueueSize:       4096,
			BatchSize:       50,
			FlushInterval:   2,
			RequestTimeout:  5,
		},
		ResponseCache: ResponseCacheConfig{
			Enabled:   false,
			RedisAddr: "127.0.0.1:6379",
			RedisDB:   0,
		},
		OTLP: OTLPConfig{
			Enabled:       false,
			Endpoint:      "http://127.0.0.1:4318",
			ServiceName:   "eatc-gateway",
			SampleRatio:   1.0,
			BatchSize:     100,
			FlushInterval: 5,
			QueueSize:     1024,
			Timeout:       5,
		},
	}
}

// Load 从 YAML 文件加载配置，并与默认值合并。
//
// 参数说明：
// - path: [string] 配置文件路径。为空时直接返回默认配置。
//
// 返回说明：
// - [*Config] 合并后的有效配置
// - [error] 文件读取或解析失败时的错误
//
// 使用示例：
// >>> cfg, err := config.Load("gateway/configs/gateway.yaml")
// >>> if err != nil { panic(err) }
// >>> fmt.Println(cfg.Server.Listen)
func Load(path string) (*Config, error) {
	cfg := Default()
	if path == "" {
		return cfg, nil
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置文件 %s 失败: %w", path, err)
	}

	// 记录配置文件所在目录：配置里的相对路径以此为基准解析。
	if abs, absErr := filepath.Abs(path); absErr == nil {
		cfg.configDir = filepath.Dir(abs)
	}

	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
	}

	// 展开 YAML 里的 ${VAR} / ${VAR:-default} 环境变量占位符。
	// 逐个敏感字段处理，避免把占位符写进日志或错误信息。
	cfg.Telemetry.ServiceToken = expandEnv(cfg.Telemetry.ServiceToken)
	for i := range cfg.Upstreams {
		cfg.Upstreams[i].Credential = expandEnv(cfg.Upstreams[i].Credential)
	}

	// 环境变量优先级高于 YAML，用于生产环境注入真实凭据。
	applyEnvOverrides(cfg)

	// 信封加密密钥环：主密钥从环境变量注入，绝不进配置文件。
	//
	// 说明：
	//
	//	EATC_MASTER_KEY 为空（未设置）时返回 nil 密钥环——
	//	存量明文凭据照常工作；带密文前缀的凭据会在下方解密时
	//	显式报错（fail-closed）。
	keyring, err := secretbox.ParseKeyring(os.Getenv("EATC_MASTER_KEY"))
	if err != nil {
		return nil, fmt.Errorf("解析主密钥环 EATC_MASTER_KEY 失败: %w", err)
	}

	// 上游凭据解密：落盘值允许是 enc:v1: 信封密文（静态数据加密），
	// 加载时还原成明文，转发链路无需感知加密层。
	//
	// WHY 在这里统一处理：YAML 内嵌值与 EATC_UPSTREAM_CREDENTIAL
	// 环境变量注入两条路径都在此汇合，解密只写一处不会漏。
	//
	// FAIL-CLOSED：带密文前缀却解不开（缺钥匙 / 钥匙不对 / 被篡改）时
	// 终止启动——宁可起不来，也不带错凭据转发，
	// 错凭据会让每个请求都吃到上游的 401/403，比网关短暂不可用更糟。
	for i := range cfg.Upstreams {
		plain, decErr := keyring.Decrypt(cfg.Upstreams[i].Credential)
		if decErr != nil {
			return nil, fmt.Errorf("解密上游 %s 的凭据失败: %w",
				cfg.Upstreams[i].Name, decErr)
		}
		cfg.Upstreams[i].Credential = plain
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate 校验配置的必填项与引用一致性。
//
// 返回说明：
// - [error] 校验不通过时的错误描述
func (c *Config) Validate() error {
	if c.Server.Listen == "" {
		return fmt.Errorf("server.listen 不能为空")
	}

	upstreamNames := make(map[string]bool, len(c.Upstreams))
	for _, up := range c.Upstreams {
		if up.Name == "" || up.Target == "" {
			return fmt.Errorf("upstreams 中 name 与 target 均不能为空")
		}
		// 超时配置的合法性校验。
		//
		// 说明：
		//   - dial_timeout / tls_handshake_timeout：
		//     0 表示用默认值，正数为自定义值，
		//     负数非法（建连阶段没有「不超时」的合理场景——
		//     真要放开也该由 dial_timeout=0 的默认值兜着）；
		//   - response_idle_timeout：
		//     负数表示显式关闭保护，是合法用法。
		if up.DialTimeout < 0 {
			return fmt.Errorf("上游 %s 的 dial_timeout 不能为负数", up.Name)
		}
		if up.TLSHandshakeTimeout < 0 {
			return fmt.Errorf("上游 %s 的 tls_handshake_timeout 不能为负数", up.Name)
		}
		upstreamNames[up.Name] = true
	}

	for _, rt := range c.Routes {
		if rt.PathPrefix == "" {
			return fmt.Errorf("routes 中 path_prefix 不能为空")
		}
		if rt.Upstream == "" {
			return fmt.Errorf("routes 中 upstream 不能为空")
		}
		if !upstreamNames[rt.Upstream] {
			return fmt.Errorf("路由 %s 引用了不存在的上游 %s", rt.PathPrefix, rt.Upstream)
		}
	}

	// 上报配置校验：启用就必须给出完整的信息，
	// 否则上报器会静默禁用，让人以为数据已经上报了。
	if c.Telemetry.Enabled {
		if c.Telemetry.ControlPlaneURL == "" {
			return fmt.Errorf("telemetry.enabled 为 true 时 control_plane_url 不能为空")
		}
		if c.Telemetry.ServiceToken == "" {
			return fmt.Errorf("telemetry.enabled 为 true 时 service_token 不能为空")
		}
	}

	// OTLP 链路追踪导出校验：启用就必须给出端点，
	// 否则导出器会静默禁用，让人以为链路数据已经上报了。
	//
	// 采样率越界直接报配置错误而不是静默收敛：
	// 用户配了 2.0（或负数）多半是笔误，静默收敛会掩盖笔误。
	// 其余取值非法（batch_size 等）由导出器构造时收敛为默认值，
	// 与 telemetry 段的宽容口径一致。
	if c.OTLP.Enabled {
		if c.OTLP.Endpoint == "" {
			return fmt.Errorf("otlp.enabled 为 true 时 endpoint 不能为空")
		}
		if c.OTLP.SampleRatio < 0 || c.OTLP.SampleRatio > 1 {
			return fmt.Errorf(
				"otlp.sample_ratio 取值必须在 [0,1] 区间, got=%v",
				c.OTLP.SampleRatio)
		}
	}

	// 额度规则来源校验：api 模式依赖控制面端点与令牌（复用 telemetry 段）。
	if c.Quota.Enabled {
		switch c.Quota.RulesSource {
		case "", "file":
		case "api":
			if c.Telemetry.ControlPlaneURL == "" {
				return fmt.Errorf("quota.rules_source 为 api 时 telemetry.control_plane_url 不能为空")
			}
			if c.Telemetry.ServiceToken == "" {
				return fmt.Errorf("quota.rules_source 为 api 时 telemetry.service_token 不能为空")
			}
		default:
			return fmt.Errorf("quota.rules_source 只支持 file 或 api, got=%s", c.Quota.RulesSource)
		}
	}

	// 策略规则校验：启用即依赖控制面端点与令牌（复用 telemetry 段）。
	if c.PolicyRules.Enabled {
		if c.PolicyRules.RedisAddr == "" {
			return fmt.Errorf("policy_rules.enabled 为 true 时 redis_addr 不能为空")
		}
		if c.Telemetry.ControlPlaneURL == "" {
			return fmt.Errorf("policy_rules.enabled 为 true 时 telemetry.control_plane_url 不能为空")
		}
		if c.Telemetry.ServiceToken == "" {
			return fmt.Errorf("policy_rules.enabled 为 true 时 telemetry.service_token 不能为空")
		}
	}

	// 响应缓存校验：启用即必须给出 Redis 地址。
	if c.ResponseCache.Enabled {
		if c.ResponseCache.RedisAddr == "" {
			return fmt.Errorf("response_cache.enabled 为 true 时 redis_addr 不能为空")
		}
	}

	// 共享熔断器校验：启用共享必须给出 Redis 地址。
	if c.CircuitBreaker.Shared {
		if c.CircuitBreaker.RedisAddr == "" {
			return fmt.Errorf("circuit_breaker.shared 为 true 时 redis_addr 不能为空")
		}
	}

	// 重试配置校验：启用后必须有可重试的状态码，否则重试永远不触发。
	//
	// WHY 报配置错误而不是静默忽略：
	//	用户配了重试却发现行为没变，会以为是代码有 bug，
	//	实际是配置项写错了（比如把 503 写成了 5030）。
	if c.Retry.Enabled {
		if len(c.Retry.RetryableStatus) == 0 {
			return fmt.Errorf("retry.enabled 为 true 时 retryable_status 不能为空")
		}
		if c.Retry.MaxAttempts < 2 {
			return fmt.Errorf("retry.enabled 为 true 时 max_attempts 至少为 2")
		}
	}

	// 入口请求体上限校验：不得低于降级重放上限。
	//
	// WHY 报配置错误而不是静默接受：
	//	入口上限低于重放上限时，会出现「小于入口上限但大于重放上限」
	//	的请求体——它们能通过入口，却拿不到请求体快照，
	//	降级能力被静默削弱（用户以为配了降级，实际某些请求用不上）。
	//	这类问题从行为上极难察觉，只能在配置期拦住。
	if c.RequestLimits.MaxBodyBytes > 0 &&
		c.RequestLimits.MaxBodyBytes < MinReplayBodyBytes {
		return fmt.Errorf(
			"request_limits.max_body_bytes (%d) 不得小于降级重放上限 (%d)",
			c.RequestLimits.MaxBodyBytes, MinReplayBodyBytes,
		)
	}
	return nil
}

// boolPtr 返回布尔值的指针（默认值构造用）。
func boolPtr(v bool) *bool {
	return &v
}

// FindRoute 返回与请求路径命中的路由规则。
//
// 匹配规则：按配置顺序做前缀匹配，命中即返回；未命中返回 nil。
//
// 参数说明：
// - path: [string] 请求的 URL 路径
//
// 返回说明：
// - [*RouteConfig] 命中的路由，未命中时为 nil
func (c *Config) FindRoute(path string) *RouteConfig {
	for i := range c.Routes {
		if len(path) >= len(c.Routes[i].PathPrefix) && path[:len(c.Routes[i].PathPrefix)] == c.Routes[i].PathPrefix {
			return &c.Routes[i]
		}
	}
	return nil
}

// FindUpstream 返回指定名称的上游配置。
//
// 参数说明：
// - name: [string] 上游名称
//
// 返回说明：
// - [*UpstreamConfig] 上游配置，未找到时为 nil
func (c *Config) FindUpstream(name string) *UpstreamConfig {
	for i := range c.Upstreams {
		if c.Upstreams[i].Name == name {
			return &c.Upstreams[i]
		}
	}
	return nil
}
