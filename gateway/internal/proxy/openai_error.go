package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// 数据面错误响应格式（OpenAI 兼容形状）。
//
// 为什么数据面不能用 EATC 统一结构：
//
//	数据面是 OpenAI 兼容入口，调用方普遍使用 OpenAI SDK。
//	SDK 解析错误响应时读的是 error.message / error.type / error.code，
//	若返回 {code,message,data,request_id}，SDK 拿到的是空错误信息，
//	业务方只能看到一句 "unknown error"。
//
//	PRD 定义的统一结构 {code,message,data,request_id} 适用于管理端 API，
//	两者是不同面向的接口，不应混用。
type openAIError struct {
	// Error 是错误详情对象。
	Error openAIErrorDetail `json:"error"`
}

// openAIErrorDetail 是 OpenAI 风格的错误详情。
type openAIErrorDetail struct {
	// Message 是人类可读的错误描述。
	Message string `json:"message"`
	// Type 是错误类型，如 invalid_request_error / rate_limit_error。
	Type string `json:"type"`
	// Param 是出错的参数名，可为空。
	Param string `json:"param"`
	// Code 是具体错误码，如 insufficient_quota。
	Code string `json:"code"`
	// RequestID 是请求 ID，便于排障关联。
	RequestID string `json:"request_id,omitempty"`
}

// 错误类型常量，对齐 OpenAI SDK 的分类。
const (
	// errTypeInvalidRequest 表示请求本身有问题。
	errTypeInvalidRequest = "invalid_request_error"
	// errTypeAuthentication 表示凭证无效。
	errTypeAuthentication = "authentication_error"
	// errTypePermission 表示无权访问。
	errTypePermission = "permission_error"
	// errTypeRateLimit 表示触发了速率或额度限制。
	errTypeRateLimit = "rate_limit_error"
	// errTypeAPI 表示上游返回的服务端错误。
	errTypeAPI = "api_error"
)

// writeOpenAIError 输出 OpenAI 形状的错误响应。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - status: [int] HTTP 状态码
//   - errType: [string] 错误类型
//   - code: [string] 具体错误码
//   - message: [string] 错误描述
//   - requestID: [string] 请求 ID
//
// 使用示例：
//
//	writeOpenAIError(w, http.StatusTooManyRequests, errTypeRateLimit,
//	    "insufficient_quota", "额度不足", requestID)
func writeOpenAIError(w http.ResponseWriter, status int, errType, code, message, requestID string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(HeaderRequestID, requestID)

	payload := openAIError{
		Error: openAIErrorDetail{
			Message:   message,
			Type:      errType,
			Param:     "",
			Code:      code,
			RequestID: requestID,
		},
	}
	// 编码失败概率极低（结构体全是字符串），此处降级为纯文本错误。
	encoded, err := json.Marshal(payload)
	if err != nil {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":{"message":%q,"type":%q,"code":%q}}`, message, errType, code)
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}
