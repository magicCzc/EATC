package redisx

import (
	"fmt"
	"strings"
)

// KeyBuilder 负责生成额度层的 Redis key。
//
// 格式：<prefix>:{<namespace>}:<component>[:<component>...]
//
// 为什么用 hash tag（{}）：
//
//	集群模式下，同一个 Lua 脚本涉及的所有 key 必须落在同一 slot，
//	否则 Redis 直接报 CROSSSLOT。namespace 作为 hash tag，
//	保证同一租户的所有桶与预占记录同 slot，
//	多租户之间可以分散到不同节点。
//
// 为什么 namespace 不能含特殊字符：
//
//	hash tag 内不允许出现 {}，否则 slot 计算会被截断。
//	构造函数会做转义。
type KeyBuilder struct {
	prefix string
}

// NewKeyBuilder 创建 key 构造器。
//
// 参数说明：
//   - prefix: 键前缀，用于与其他系统隔离
//
// 返回说明：
//   - *KeyBuilder: 构造器实例
func NewKeyBuilder(prefix string) *KeyBuilder {
	return &KeyBuilder{prefix: prefix}
}

// Prefix 返回当前前缀。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - string: 键前缀
func (b *KeyBuilder) Prefix() string {
	return b.prefix
}

// Namespace 返回指定租户下的全部 key 的公共前缀。
//
// 参数说明：
//   - namespace: 命名空间，通常是租户 ID
//
// 返回说明：
//   - string: 带 hash tag 的前缀，形如 eatc:q:{tenant-a}:
func (b *KeyBuilder) Namespace(namespace string) string {
	return fmt.Sprintf("%s:{%s}:", b.prefix, escapeSegment(namespace))
}

// BucketKey 返回预算桶的 key。
//
// 参数说明：
//   - namespace: 命名空间，通常是租户 ID
//   - bucketID: 桶标识，通常是「主体|模型|类别」维度组合
//
// 返回说明：
//   - string: 桶 key
func (b *KeyBuilder) BucketKey(namespace, bucketID string) string {
	return fmt.Sprintf("%sbucket:%s",
		b.Namespace(namespace), escapeSegment(bucketID))
}

// UsedCounterKey 返回累计已用计数器的 key。
//
// 参数说明：
//   - namespace: 命名空间，通常是租户 ID
//   - bucketID: 桶标识
//
// 返回说明：
//   - string: 计数器 key
func (b *KeyBuilder) UsedCounterKey(namespace, bucketID string) string {
	return fmt.Sprintf("%sused:%s",
		b.Namespace(namespace), escapeSegment(bucketID))
}

// ReservationKey 返回预占记录的 key。
//
// 参数说明：
//   - namespace: 命名空间，通常是租户 ID
//   - bucketTag: 已转义的桶维度标识（见 EscapeSegment）
//   - idemKey: 幂等键（consumer + attempt_id），内部会转义
//
// 返回说明：
//   - string: 预占记录 key
func (b *KeyBuilder) ReservationKey(namespace, bucketTag, idemKey string) string {
	return fmt.Sprintf("%sresv:%s:%s",
		b.Namespace(namespace), bucketTag, escapeSegment(idemKey))
}

// ReservationPrefix 返回预占记录 key 的前缀（不含幂等键部分）。
//
// 说明：回收脚本需要用它拼出完整 key。
// 注意：idemKey 拼接时也必须用转义后的形式，
// 否则拼出的 key 与实际记录 key 不一致，表现为「回收不到已过期预占」。
//
// 参数说明：
//   - namespace: 命名空间，通常是租户 ID
//   - bucketTag: 已转义的桶维度标识
//
// 返回说明：
//   - string: 前缀
func (b *KeyBuilder) ReservationPrefix(namespace, bucketTag string) string {
	return fmt.Sprintf("%sresv:%s:", b.Namespace(namespace), bucketTag)
}

// ReservationRoot 返回预占记录 key 的根前缀（不含桶标识部分）。
//
// 说明：命名空间级回收脚本用。
// 它从索引成员里现场切出桶标识，再拼成完整 key，
// 因此需要一个不含桶标识的根前缀。
//
// 参数说明：
//   - namespace: 命名空间，通常是租户 ID
//
// 返回说明：
//   - string: 前缀，形如 eatc:q:{tenant-a}:resv:
func (b *KeyBuilder) ReservationRoot(namespace string) string {
	return fmt.Sprintf("%sresv:", b.Namespace(namespace))
}

// BucketPrefix 返回预算桶 key 的前缀（不含桶标识部分）。
//
// 说明：命名空间级回收脚本用。
// 桶标识与桶 key 后缀是同一份转义形式，可直接拼接。
//
// 参数说明：
//   - namespace: 命名空间，通常是租户 ID
//
// 返回说明：
//   - string: 前缀，形如 eatc:q:{tenant-a}:bucket:
func (b *KeyBuilder) BucketPrefix(namespace string) string {
	return fmt.Sprintf("%sbucket:", b.Namespace(namespace))
}

// ExpiryKey 返回悬挂预占索引的 key。
//
// 说明：索引是租户级共享的，成员自带桶标识做归属判定。
//
// 参数说明：
//   - namespace: 命名空间，通常是租户 ID
//
// 返回说明：
//   - string: 索引 key
func (b *KeyBuilder) ExpiryKey(namespace string) string {
	return fmt.Sprintf("%sexpiry", b.Namespace(namespace))
}

// EscapeSegment 转义 key 片段中的特殊字符。
//
// 说明：冒号是 key 的层级分隔符，竖线是索引成员的分隔符，
// 二者若出现在片段中会造成 key 解析错乱与归属判定错误。
//
// 参数说明：
//   - segment: 原始片段
//
// 返回说明：
//   - string: 转义后的片段
func EscapeSegment(segment string) string {
	return escapeSegment(segment)
}

// escapeSegment 转义 key 片段中的特殊字符。
//
// 说明：冒号是 key 的层级分隔符，竖线是索引成员的分隔符，
// 二者若出现在片段中会造成 key 解析错乱与归属判定错误。
//
// 参数说明：
//   - segment: 原始片段
//
// 返回说明：
//   - string: 转义后的片段
func escapeSegment(segment string) string {
	var sb strings.Builder
	sb.Grow(len(segment))
	for _, r := range segment {
		switch r {
		case ':':
			sb.WriteString("_3A")
		case '|':
			sb.WriteString("_7C")
		case '{':
			sb.WriteString("_7B")
		case '}':
			sb.WriteString("_7D")
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}
