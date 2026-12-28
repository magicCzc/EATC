// Package respcache 实现数据面「精确键响应缓存」。
//
// 职责边界（对齐评审报告「语义缓存（成本优化向）」的第一期形态）：
//   - 对可缓存的 OpenAI 兼容请求生成确定性缓存键
//   - 从 Redis 读取/写入完整响应快照（含状态码、头、体）
//   - 提供 TTL 与响应体大小上限控制
//
// 设计要点：
//
//  1. 精确键而非语义键：键 = SHA-256(模型名 + 归一化请求体)，
//     语义相同但字面不同的请求不会命中——宁可少命中，不可答错题。
//  2. 租户隔离：键前缀带租户命名空间（hash tag），A 租户的答案
//     绝不会返回给 B 租户——模型输出可能包含租户私有上下文。
//  3. 绝不缓存流式与非确定性请求：stream=true 的响应无法整体回放；
//     temperature 只有显式声明为 0 才是确定性的——
//     缺省值是 1.0 而非 0，缺省请求被缓存住等于伪造模型调用。
//  4. 缓存层故障 = 直接回源：Redis 不可用只影响成本优化，
//     不影响业务正确性，因此所有 Redis 错误都静默降级为 MISS。
//
// 生活化比喻：缓存像餐厅的「今日例汤」——同一道菜（相同的模型+请求）
// 做一次，后续点单直接端出，省掉重做（模型推理）的成本与等待。
package respcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/redisx"
	"github.com/redis/go-redis/v9"
)

// 默认参数。
const (
	// DefaultTTL 是默认缓存有效期。
	DefaultTTL = time.Hour
	// DefaultMaxBodyBytes 是默认响应体缓存上限（字节）。
	// 超大响应不入缓存：缓存的价值在于省推理成本，
	// 为一条 50MB 响应占 50MB Redis 内存得不偿失。
	DefaultMaxBodyBytes = 1 << 20
	// KeyPrefix 是缓存键前缀，与额度键（eatc:q）、限流键（eatc:tl）分开。
	KeyPrefix = "eatc:rc"
)

// Entry 是一条缓存条目的存储形态。
//
// 说明：完整快照响应头与响应体，命中时按原样回放。
// 头里剔除逐请求可变的字段（Date / Content-Length 等回放时重算）。
type Entry struct {
	// Status 是上游返回的 HTTP 状态码。
	Status int `json:"status"`
	// ContentType 是响应的 Content-Type。
	ContentType string `json:"content_type"`
	// Body 是完整响应体（仅 2xx 且带真实 usage 的响应才入缓存）。
	Body []byte `json:"body"`
	// Model 是上游响应里返回的真实模型名。
	Model string `json:"model"`
	// Usage 是响应里的真实 Token 用量（命中时用于遥测与指标）。
	Usage UsageSnapshot `json:"usage"`
}

// UsageSnapshot 是缓存条目里保存的 Token 用量快照。
type UsageSnapshot struct {
	// InputTokens 是输入（提示词）Token 数。
	InputTokens int `json:"input_tokens"`
	// OutputTokens 是输出（补全）Token 数。
	OutputTokens int `json:"output_tokens"`
	// CachedTokens 是上游提示词缓存命中的 Token 数。
	CachedTokens int `json:"cached_tokens"`
}

// Cache 是响应缓存的 Redis 实现。
type Cache struct {
	// client 是 Redis 客户端。
	client *redisx.Client
	// keys 是缓存键构造器。
	keys *redisx.KeyBuilder
	// ttl 是缓存有效期。
	ttl time.Duration
	// maxBodyBytes 是响应体缓存上限。
	maxBodyBytes int
}

// Options 是缓存配置项。
type Options struct {
	// TTL 是缓存有效期，<= 0 时用 DefaultTTL。
	TTL time.Duration
	// MaxBodyBytes 是响应体缓存上限，<= 0 时用 DefaultMaxBodyBytes。
	MaxBodyBytes int
}

// New 创建响应缓存实例。
//
// 参数说明：
//   - client: [*redisx.Client] Redis 客户端
//   - opts: [Options] 配置项
//
// 返回说明：
//   - *Cache: 缓存实例
func New(client *redisx.Client, opts Options) *Cache {
	if opts.TTL <= 0 {
		opts.TTL = DefaultTTL
	}
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = DefaultMaxBodyBytes
	}
	return &Cache{
		client:       client,
		keys:         redisx.NewKeyBuilder(KeyPrefix),
		ttl:          opts.TTL,
		maxBodyBytes: opts.MaxBodyBytes,
	}
}

// CacheableRequest 判断请求是否满足「可缓存」的静态条件。
//
// 参数说明：
//   - method: [string] HTTP 方法
//   - path: [string] 请求路径
//   - body: [[]byte] 请求体（调用方已读出并还原）
//
// 返回说明：
//   - bool: true 表示值得为其查缓存
//
// 说明：
//
//	只缓存非流式的 chat/completions 类 JSON POST：
//	- 流式响应无法整体回放（客户端要的是逐字增量）；
//	- GET/DELETE 等方法不是推理请求；
//	- stream=false 显式声明时才稳妥（缺省也是非流式，一并接受）；
//	- n>1 的多候选请求每次生成 n 份，缓存单份会答非所问。
func CacheableRequest(method, path string, body []byte) bool {
	if method != "POST" {
		return false
	}
	// 只覆盖推理入口；embeddings 类结果本身极便宜，缓存收益小且键归一复杂。
	if !strings.Contains(path, "/chat/completions") {
		return false
	}

	var payload struct {
		Stream      *bool    `json:"stream"`
		N           int      `json:"n"`
		Temperature *float64 `json:"temperature"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		// 解析失败说明不是标准 JSON 请求体，不值得缓存。
		return false
	}
	// stream 显式 true：流式，不可缓存。
	if payload.Stream != nil && *payload.Stream {
		return false
	}
	// 多候选：缓存会丢失其余候选。
	if payload.N > 1 {
		return false
	}
	// temperature 判定：只有「显式声明为 0」才可缓存。
	//
	// IMPORTANT: 缺省不等于 0。
	// OpenAI 兼容接口的 temperature 缺省值是 1.0，不是 0——
	// 不传 temperature 就是「每次输出都可能不同」。
	// 旧实现把缺省当确定性处理，等于把随机输出缓存住并原样重放，
	// 业务方第二次问同样的问题拿到一模一样的答案，
	// 而上游模型本该给出一个不同的回答——这就是伪造模型调用。
	//
	// 判定口径（与 OpenAI 兼容接口的缺省语义对齐）：
	//   - 未声明（nil）→ 按缺省 1.0 处理 → 非确定性 → 不可缓存
	//   - 声明且 != 0  → 非确定性（含负数与超 1 的非法值）→ 不可缓存
	//   - 声明且 == 0  → 贪心解码，确定性 → 可缓存
	if payload.Temperature == nil || *payload.Temperature != 0 {
		return false
	}
	return true
}

// CacheKey 生成请求的缓存键。
//
// 参数说明：
//   - namespace: [string] 租户命名空间（缓存按租户隔离）
//   - model: [string] 请求的模型名
//   - body: [[]byte] 归一化后的请求体
//
// 返回说明：
//   - string: 完整缓存键，形如 eatc:rc:{tenant}:<64位十六进制>
//
// 说明：
//
//	键哈希覆盖「模型名 + 请求体全文」。请求体必须已经过
//	normalizeBody 归一化（剔除逐请求可变字段），
//	否则 metadata.request_id 的差异会让相同问题永远 MISS。
func (c *Cache) CacheKey(namespace, model string, body []byte) string {
	sum := sha256.Sum256(append([]byte(model+"\x00"), body...))
	return c.keys.Namespace(namespace) + hex.EncodeToString(sum[:])
}

// normalizeBody 返回剔除逐请求可变字段后的请求体副本。
//
// 参数说明：
//   - body: [[]byte] 原始请求体
//
// 返回说明：
//   - []byte: 归一化后的请求体；解析失败时返回原样副本
//
// 说明：
//
//	网关会在请求体 metadata 里注入 request_id（跨组件关联用），
//	它逐请求不同但与「问的是什么」无关。缓存键必须剔除这类字段，
//	否则同一问题永远打不出缓存。
//	JSON 对象键序不稳定的问题：Go 的 json.Marshal 对 map 按 key
//	排序输出，归一化天然稳定。
func normalizeBody(body []byte) []byte {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		// 非 JSON 或解析失败：返回原样副本（键里含原文，同样精确）。
		out := make([]byte, len(body))
		copy(out, body)
		return out
	}
	// 剔除逐请求可变字段。
	delete(payload, "metadata")
	out, err := json.Marshal(payload)
	if err != nil {
		out = body
	}
	return out
}

// BuildKey 归一化请求体并生成缓存键（外部接入用的组合入口）。
//
// 参数说明：
//   - namespace: [string] 租户命名空间
//   - model: [string] 模型名
//   - body: [[]byte] 原始请求体
//
// 返回说明：
//   - string: 缓存键
func (c *Cache) BuildKey(namespace, model string, body []byte) string {
	return c.CacheKey(namespace, model, normalizeBody(body))
}

// Get 读取缓存条目。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - key: [string] 缓存键
//
// 返回说明：
//   - *Entry: 命中的条目；未命中或 Redis 故障返回 nil
//   - error: 仅 Redis 基础设施错误（调用方一般应忽略并视为 MISS）
//
// 说明：
//
//	Redis 不可用时返回 nil + 错误。调用方把它当 MISS 回源即可——
//	缓存是成本优化层，故障绝不能变成业务失败。
func (c *Cache) Get(ctx context.Context, key string) (*Entry, error) {
	raw, err := c.client.Get(ctx, key).Bytes()
	if err != nil {
		// redis.Nil 是正常未命中，不算故障。
		if isRedisNil(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("respcache: 读取缓存失败: %w", err)
	}

	var entry Entry
	if err := json.Unmarshal(raw, &entry); err != nil {
		// 数据损坏：当作未命中处理，并返回错误供日志记录。
		return nil, fmt.Errorf("respcache: 缓存条目损坏: %w", err)
	}
	return &entry, nil
}

// Put 写入缓存条目。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - key: [string] 缓存键
//   - entry: [*Entry] 待缓存条目
//
// 返回说明：
//   - error: Redis 故障或响应体超限（超限直接不写，不算错误场景）
//
// 使用示例：
//
//	err := cache.Put(ctx, key, &respcache.Entry{
//	    Status: 200, ContentType: "application/json", Body: raw, ...
//	})
func (c *Cache) Put(ctx context.Context, key string, entry *Entry) error {
	if entry == nil || len(entry.Body) == 0 {
		return nil
	}
	if len(entry.Body) > c.maxBodyBytes {
		// 超大响应不入缓存：省推理成本的价值抵不过内存占用。
		return nil
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("respcache: 序列化缓存条目失败: %w", err)
	}
	if err := c.client.Set(ctx, key, raw, c.ttl).Err(); err != nil {
		return fmt.Errorf("respcache: 写入缓存失败: %w", err)
	}
	return nil
}

// TTLSeconds 返回缓存有效期（秒），供配置日志使用。
func (c *Cache) TTLSeconds() int {
	return int(c.ttl.Seconds())
}

// isRedisNil 判断错误是否为「键不存在」。
func isRedisNil(err error) bool {
	return errors.Is(err, redis.Nil)
}
