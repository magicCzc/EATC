package store

// 本文件实现「端点类别」的归一化。
//
// 为什么归一化要在存储层也做一遍：
//
//	归一化看起来是 API 层的事，但入库才是数据的最后一道闸门——
//	数据库上有 CHECK 约束，空类别会直接撞约束，
//	导致整条事件被拒（连累同批次的其它事件）。
//
//	IMPORTANT: 不能假设「上游一定归一化过了」。
//	存储层可能被直接调用（内部任务、补偿脚本、测试），
//	这些路径都不会经过 API 层。
//	在最靠近数据的地方做防御，才不会漏。

import "strings"

// EndpointClassOther 是无法归类的端点类别。
const EndpointClassOther = "other"

// endpointClassSet 是合法的端点类别集合。
var endpointClassSet = map[string]bool{
	"chat":       true,
	"embedding":  true,
	"rerank":     true,
	"batch":      true,
	"image":      true,
	"audio":      true,
	"moderation": true,
	"other":      true,
}

// NormalizeEndpointClass 归一化端点类别。
//
// 参数说明：
//   - class: [string] 原始类别
//
// 返回说明：
//   - [string] 归一化后的类别；无法识别时返回 "other"
//
// 说明：
//
//	永不返回空字符串——
//	空值会让该条记录在按类别统计时被完全遗漏，
//	账目凭空少一块比归到 other 严重得多。
func NormalizeEndpointClass(class string) string {
	normalized := strings.ToLower(strings.TrimSpace(class))
	if endpointClassSet[normalized] {
		return normalized
	}
	return EndpointClassOther
}
