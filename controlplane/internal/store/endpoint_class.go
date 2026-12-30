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

// NormalizePolicyEndpointClass 归一化限流规则作用的端点类别。
//
// 参数说明：
//   - class: [string] 原始类别
//
// 返回说明：
//   - [string] 归一化后的类别；非法值返回空串（通配全部类别）
//   - [bool] 原始值是否合法
//
// 说明：
//
//	与 NormalizeEndpointClass 的关键差异：
//	本函数**允许空串**且空串是合法值。
//
//	WHY 语义不同：
//	  - NormalizeEndpointClass 处理「本次请求属于哪类」，
//	    必有值，缺失即异常，所以兜底成 other；
//	  - 本函数处理「这条规则作用在哪类」，
//	    空串表达的是「通配全部类别」，是一个明确的业务意图，
//	    不是缺失。
//
//	所以这里**不能**把非法值兜底成 other：
//	「这条规则本想作用于 image，写错了成 chatt」，
//	兜底成 other 会让它作用到一个完全不相干的类别上，
//	静默错配比不生效更危险。
//	兜底成空串（通配）同样危险——
//	限流范围会悄悄放大到全部端点。
//	正确做法是**拒绝**（返回 ok=false），
//	由 API 层挡下并返回 422，让配置者立刻看到错误。
func NormalizePolicyEndpointClass(class string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(class))
	if normalized == "" {
		return "", true
	}
	if endpointClassSet[normalized] {
		return normalized, true
	}
	return "", false
}
