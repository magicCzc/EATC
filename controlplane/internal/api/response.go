// Package api 实现控制面的 HTTP 接口层。
//
// 职责边界：
//   - 统一返回结构（PRD 第 5 节）
//   - 健康检查、就绪检查、指标暴露
//   - 管理端 API 的路由骨架（认证与 RBAC 在后续阶段接入）
package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// Response 是管理端 API 的统一返回结构。
//
// 说明：
//
//	PRD 第 5 节要求管理端接口统一使用该形状。
//	注意：数据面（OpenAI 兼容入口）不走这个结构，
//	数据面错误体保持 OpenAI 形状，两者不可混用。
type Response struct {
	// Code 为 0 表示成功，非 0 为业务错误码。
	Code int `json:"code"`
	// Message 是可读描述。
	Message string `json:"message"`
	// Data 是业务数据，失败时为 null。
	Data any `json:"data"`
	// RequestID 是本次请求的统一请求 ID，用于日志关联。
	RequestID string `json:"request_id"`
}

// 业务错误码。
const (
	// CodeOK 表示成功。
	CodeOK = 0
	// CodeNotFound 表示资源不存在。
	CodeNotFound = 40400
	// CodeUnauthorized 表示未认证。
	CodeUnauthorized = 40100
	// CodeForbidden 表示无权限。
	CodeForbidden = 40300
	// CodeConflict 表示资源冲突。
	CodeConflict = 40900
	// CodeInvalidParam 表示参数不合法。
	CodeInvalidParam = 42200
	// CodeInternal 表示服务内部错误。
	CodeInternal = 50000
	// CodeUnavailable 表示依赖组件不可用。
	CodeUnavailable = 50300
)

// writeJSON 写出 JSON 响应。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - status: [int] HTTP 状态码
//   - payload: [any] 待序列化的内容
//
// 说明：
//
//	设置 Content-Type 前先显式写状态码，避免被后续 Set 覆盖。
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	// 说明：编码失败不改变已写出的状态码，只记录为半截响应。
	_ = json.NewEncoder(w).Encode(payload)
}

// writeOK 写出成功响应。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - requestID: [string] 请求 ID
//   - data: [any] 业务数据
func writeOK(w http.ResponseWriter, requestID string, data any) {
	writeJSON(w, http.StatusOK, Response{
		Code:      CodeOK,
		Message:   "success",
		Data:      data,
		RequestID: requestID,
	})
}

// writeError 写出错误响应。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - status: [int] HTTP 状态码
//   - code: [int] 业务错误码
//   - message: [string] 错误描述
//   - requestID: [string] 请求 ID
func writeError(w http.ResponseWriter, status, code int, message, requestID string) {
	writeJSON(w, status, Response{
		Code:      code,
		Message:   message,
		Data:      nil,
		RequestID: requestID,
	})
}

// writeStoreError 把存储层错误映射为 HTTP 响应。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - err: [error] 存储层返回的错误
//   - log: [interface{Error(string, ...any)}] 日志器
//   - requestID: [string] 请求 ID
//   - fallbackMsg: [string] 兜底错误描述
//
// 说明：
//
//	把「记录不存在」「唯一冲突」映射成明确的 404/409，
//	其余一律按 500 处理并把真实原因写进日志——
//	对外只暴露兜底文案，避免泄露数据库结构。
func writeStoreError(
	w http.ResponseWriter,
	err error,
	log interface{ Error(string, ...any) },
	requestID string,
	fallbackMsg string,
) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, CodeNotFound,
			"资源不存在", requestID)
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, CodeConflict,
			"资源已存在或违反唯一约束", requestID)
	case errors.Is(err, store.ErrInvalidSubject):
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"主体类型非法", requestID)
	case errors.Is(err, store.ErrHasReference):
		// 还有下级资源在引用它，属于业务约束，返回 409 并给出可执行提示。
		writeError(w, http.StatusConflict, CodeConflict,
			"该资源仍被其它资源引用，请先删除相关依赖", requestID)
	case errors.Is(err, store.ErrOrgHasChildren):
		// 有下级节点是业务约束，不是服务端故障，返回 409 让前端提示用户先清理。
		writeError(w, http.StatusConflict, CodeConflict,
			err.Error(), requestID)
	case errors.Is(err, store.ErrCredentialNotFound):
		// 凭证不存在或不属于当前企业。
		//
		// IMPORTANT: 统一返回 404 而不是 403——
		// 若返回 403，调用方能反推出「这个 ID 存在但属于别人」，
		// 泄露其他租户的资源存在性。404 对两种情况表现一致。
		writeError(w, http.StatusNotFound, CodeNotFound,
			"凭证不存在", requestID)
	default:
		log.Error(fallbackMsg, "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
	}
}
