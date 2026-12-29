package quota

import (
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"
)

// TenantRule 描述一个消费方的额度规则。
//
// 多租户的核心数据结构：请求进来后按消费方标识（凭证哈希）查规则，
// 得到该消费方专属的命名空间、限额与计费权重。
// 不同租户的桶在 Redis 里天然隔离（hash tag），限额互不影响。
type TenantRule struct {
	// Consumer 是消费方的脱敏标识，格式 auth:<hash> / key:<hash> / ip:<addr>。
	//
	// IMPORTANT: 这里只允许存哈希，不允许存原始凭证。
	// PRD 硬约束「API Key 不得明文持久化」——
	// 配置文件与数据库同属持久化介质。
	Consumer string `yaml:"consumer" json:"consumer"`
	// Namespace 是租户命名空间，即 Redis hash tag，决定桶的隔离边界。
	Namespace string `yaml:"namespace" json:"namespace"`
	// SubjectID 是主体标识（应用 ID 等），空表示该规则不区分应用维度。
	SubjectID string `yaml:"subject_id" json:"subject_id"`
	// Limit 是默认预算上限，<= 0 表示不限额。
	Limit int64 `yaml:"limit" json:"limit"`
	// ClassLimits 是按请求类别的限额覆盖，存在时优先于 Limit。
	//
	// 说明：高频低价值的 embedding 请求与高价值的 chat 请求
	// 常需要不同的预算，逐类别设限避免互相蚕食。
	ClassLimits map[string]int64 `yaml:"class_limits" json:"class_limits,omitempty"`
	// ChainLimits 是按请求类别的预算桶链（控制面下发，多桶原子预占）。
	//
	// 说明：键是请求类别（chat/embedding/…），值是根→叶排列的桶列表。
	// 类别存在链条目时，预占走多桶原子脚本（四层聚合预算），
	// 单桶的 Limit/ClassLimits 对该类别被忽略；
	// 无条目的类别回退单桶语义。
	ChainLimits map[string][]ChainBucketDTO `yaml:"chain_limits" json:"chain_limits,omitempty"`
	// Weights 是该租户的 Token 计费权重，零值表示继承全局默认。
	Weights CostWeights `yaml:"weights" json:"weights"`
	// FailOpen 决定该租户在 Redis 故障时是否放行，未设置继承全局默认。
	//
	// 说明：指针类型是为了区分「显式设置」与「未设置」。
	FailOpen *bool `yaml:"fail_open" json:"fail_open,omitempty"`
	// ReserveCost 是固定预占额度，0 表示按输入 Token 估算。
	ReserveCost int64 `yaml:"reserve_cost" json:"reserve_cost"`
	// ReservationTTL 是预占有效期（秒），0 表示继承全局默认。
	ReservationTTL int64 `yaml:"reservation_ttl" json:"reservation_ttl"`
}

// ChainBucketDTO 是链桶的下发传输形态（控制面 JSON 与本地 YAML 共用）。
//
// 说明：控制面只下发主体维度（不含模型/类别），
// 类别由 ChainLimits 的键表达，模型维度恒为空
// （额度按「主体+类别」聚合，见 quotaGuard.scope）。
type ChainBucketDTO struct {
	// SubjectID 是桶主体维度，形如 "application:7" / "department:3"。
	SubjectID string `yaml:"subject_id" json:"subject_id"`
	// Limit 是该桶的加权 Token 上限，> 0。
	Limit int64 `yaml:"limit" json:"limit"`
}

// EffectiveLimit 返回指定请求类别下的生效限额。
//
// 参数说明：
//   - class: [string] 请求类别
//
// 返回说明：
//   - int64: 生效限额，<= 0 表示不限额
func (r *TenantRule) EffectiveLimit(class string) int64 {
	if r.ClassLimits != nil {
		if v, ok := r.ClassLimits[class]; ok {
			return v
		}
	}
	return r.Limit
}

// EffectiveWeights 返回生效的计费权重：规则零值字段继承 fallback。
//
// 参数说明：
//   - fallback: [CostWeights] 全局默认权重
//
// 返回说明：
//   - CostWeights: 合成后的权重
func (r *TenantRule) EffectiveWeights(fallback CostWeights) CostWeights {
	w := fallback
	if r.Weights.Input > 0 {
		w.Input = r.Weights.Input
	}
	if r.Weights.Output > 0 {
		w.Output = r.Weights.Output
	}
	if r.Weights.Cached > 0 {
		w.Cached = r.Weights.Cached
	}
	if r.Weights.CacheWrite > 0 {
		w.CacheWrite = r.Weights.CacheWrite
	}
	return w
}

// tenantFile 是租户规则文件的 YAML 形态。
type tenantFile struct {
	Default *TenantRule   `yaml:"default"`
	Tenants []*TenantRule `yaml:"tenants"`
}

// registrySnapshot 是注册表的一次不可变快照。
//
// 说明：热更新采用「整体快照替换」而非原地修改——
// 读方（请求路径）拿到的规则集永远自洽，
// 不会出现「一半新规则一半旧规则」的中间状态。
type registrySnapshot struct {
	// rules 是 consumer → 规则的精确匹配表。
	rules map[string]*TenantRule
	// defaultRule 是未注册消费方的兜底规则。
	defaultRule *TenantRule
}

// Registry 是租户额度规则的注册表，支持文件热更新。
//
// 线程安全模型：
//
//	写方（重载协程）：atomic.Pointer 整体替换快照
//	读方（请求路径）：Load 快照后纯内存查找，无锁
//
// 为什么用 mtime 轮询而不是 fsnotify：
//
//	本机形态避免引入新依赖；2 秒轮询延迟对额度热更新完全够用。
//	接入控制面后改为接口下发，Registry 只保留快照机制。
type Registry struct {
	// path 是规则文件路径。
	path string
	// log 是日志器。
	log *slog.Logger
	// fallback 是规则未命中且文件无 default 时的最终兜底
	// （来自网关主配置的静态额度参数）。
	fallback *TenantRule
	// snap 是当前生效的快照。
	snap atomic.Pointer[registrySnapshot]
	// stopCh 关闭后重载协程退出。
	stopCh chan struct{}
	// stopped 保证 stop 只被关闭一次。
	stopped sync.Once
}

// NewRegistry 创建注册表并完成首次加载。
//
// 参数说明：
//   - path: [string] 规则文件路径，为空时仅用 fallback
//   - fallback: [*TenantRule] 最终兜底规则（来自网关主配置）
//   - log: [*slog.Logger] 日志器
//
// 返回说明：
//   - *Registry: 注册表实例
//   - error: 首次加载失败（文件存在但解析失败必须启动即报错，
//     不能带着空规则上线——那会让所有请求落到兜底限额）
func NewRegistry(path string, fallback *TenantRule, log *slog.Logger) (*Registry, error) {
	r := &Registry{
		path:     path,
		log:      log,
		fallback: fallback,
		stopCh:   make(chan struct{}),
	}
	if err := r.Reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// Reload 重新加载规则文件并替换快照。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - error: 文件解析失败
//
// 异常情况：
//   - 文件不存在：视为合法（仅用 fallback），不报错
//   - 解析失败：返回错误且**保留旧快照**——
//     配置写坏了不能让线上规则清空，宁可继续用旧规则
func (r *Registry) Reload() error {
	if r.path == "" {
		r.snap.Store(&registrySnapshot{rules: map[string]*TenantRule{}, defaultRule: r.fallback})
		return nil
	}

	fi, err := os.Stat(r.path)
	if err != nil {
		if os.IsNotExist(err) {
			r.snap.Store(&registrySnapshot{rules: map[string]*TenantRule{}, defaultRule: r.fallback})
			return nil
		}
		return fmt.Errorf("quota: 读取规则文件状态失败: %w", err)
	}

	raw, err := os.ReadFile(r.path)
	if err != nil {
		return fmt.Errorf("quota: 读取规则文件失败: %w", err)
	}

	var file tenantFile
	if err := yaml.Unmarshal(raw, &file); err != nil {
		return fmt.Errorf("quota: 解析规则文件 %s 失败: %w", r.path, err)
	}

	snap := &registrySnapshot{rules: make(map[string]*TenantRule, len(file.Tenants))}
	for _, rule := range file.Tenants {
		if rule == nil || rule.Consumer == "" {
			continue
		}
		snap.rules[rule.Consumer] = rule
	}
	snap.defaultRule = file.Default
	if snap.defaultRule == nil {
		snap.defaultRule = r.fallback
	}

	_ = fi // mtime 判断由 reloader 负责，这里只做内容加载。
	r.snap.Store(snap)
	return nil
}

// ApplyRules 用外部下发的规则整体替换快照。
//
// 参数说明：
//   - tenants: [[]*TenantRule] 凭证级规则列表
//   - def: [*TenantRule] 未注册消费方的兜底规则，nil 时沿用构造时的 fallback
//
// 返回说明：
//   - 无
//
// 说明：
//
//	这是「控制面 → 数据面下发链路」的注入点：
//	HTTP 规则源拉取规则后调用本方法完成热更新，
//	Registry 的快照替换机制保持不变。
//	快照不可变，读方持有的旧规则指针在替换后依然安全。
func (r *Registry) ApplyRules(tenants []*TenantRule, def *TenantRule) {
	snap := &registrySnapshot{rules: make(map[string]*TenantRule, len(tenants))}
	for _, rule := range tenants {
		if rule == nil || rule.Consumer == "" {
			continue
		}
		snap.rules[rule.Consumer] = rule
	}
	if def != nil {
		snap.defaultRule = def
	} else {
		snap.defaultRule = r.fallback
	}
	r.snap.Store(snap)
}

// Resolve 按消费方标识解析规则。
//
// 参数说明：
//   - consumer: [string] 消费方脱敏标识（auth:<hash> / key:<hash> / ip:<addr>）
//
// 返回说明：
//   - *TenantRule: 精确匹配的规则；未注册消费方返回 default 兜底规则
//
// 说明：返回的指针指向当前快照内的规则对象。
// 快照不可变，因此读方持有该指针是安全的；
// 重载只替换快照，不会修改已返回的规则。
func (r *Registry) Resolve(consumer string) *TenantRule {
	snap := r.snap.Load()
	if snap == nil {
		return r.fallback
	}
	if rule, ok := snap.rules[consumer]; ok {
		return rule
	}
	return snap.defaultRule
}

// Namespaces 返回当前快照中出现的全部命名空间。
//
// 说明：供额度回收任务使用。
// 回收任务需要知道要扫哪些命名空间，
// 而命名空间来自租户规则——它随规则热更新而变化，
// 因此每次扫描时都重新取一次当前快照。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - []string: 去重后的命名空间列表；无规则时返回兜底规则的命名空间
func (r *Registry) Namespaces() []string {
	snap := r.snap.Load()
	if snap == nil {
		if r.fallback == nil || r.fallback.Namespace == "" {
			return nil
		}
		return []string{r.fallback.Namespace}
	}

	seen := make(map[string]struct{}, len(snap.rules)+1)
	out := make([]string, 0, len(snap.rules)+1)
	add := func(ns string) {
		if ns == "" {
			return
		}
		if _, ok := seen[ns]; ok {
			return
		}
		seen[ns] = struct{}{}
		out = append(out, ns)
	}

	for _, rule := range snap.rules {
		if rule != nil {
			add(rule.Namespace)
		}
	}
	if snap.defaultRule != nil {
		add(snap.defaultRule.Namespace)
	}
	return out
}

// StartReloader 启动 mtime 轮询热重载。
//
// 参数说明：
//   - interval: [time.Duration] 轮询间隔，<= 0 时取 2 秒
//
// 返回说明：
//   - 无
func (r *Registry) StartReloader(interval time.Duration) {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	go func() {
		var lastMod time.Time
		if fi, err := os.Stat(r.path); err == nil {
			lastMod = fi.ModTime()
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-r.stopCh:
				return
			case <-ticker.C:
				fi, err := os.Stat(r.path)
				if err != nil {
					continue
				}
				if !fi.ModTime().After(lastMod) {
					continue
				}
				if err := r.Reload(); err != nil {
					// 解析失败保留旧快照，只告警。
					// NOTE: 更新 lastMod 防止每个周期都重复报错。
					lastMod = fi.ModTime()
					r.log.Warn("租户规则热重载失败，沿用旧规则", "path", r.path, "error", err)
					continue
				}
				lastMod = fi.ModTime()
				r.log.Info("租户规则已热更新", "path", r.path)
			}
		}
	}()
}

// Close 停止重载协程。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - 无
func (r *Registry) Close() {
	r.stopped.Do(func() {
		close(r.stopCh)
	})
}

// ComputeConsumerHash 计算凭证的脱敏标识。
//
// 参数说明：
//   - prefix: [string] 标识前缀（auth / key）
//   - secret: [string] 原始凭证
//
// 返回说明：
//   - string: 形如 auth:<16位十六进制> 的脱敏标识
//
// 使用示例：
//
//	id := quota.ComputeConsumerHash("auth", "sk-xxx")
//	// 写入 tenants.yaml 的 consumer 字段
func ComputeConsumerHash(prefix, secret string) string {
	// 与入口代理 resolveConsumer 同源：FNV-1a 64 位 + %x 格式，
	// 保证「配置文件里的哈希」与「请求里算出的哈希」能对上。
	h := uint64(14695981039346656037)
	for i := 0; i < len(secret); i++ {
		h ^= uint64(secret[i])
		h *= 1099511628211
	}
	return fmt.Sprintf("%s:%x", prefix, h)
}
