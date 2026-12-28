package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// TestIngestPersistsTraceID 验证上报事件的 trace_id 能被写入数据库。
//
// 说明：
//
//	P4-3 的核心证据：网关上报的 trace_id 真的落到了 request_events.trace_id，
//	而不是像以前那样被硬编码成空串。
func TestIngestPersistsTraceID(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const serviceToken = "test-service-token"
	h := newTestServerWithToken(t, db, serviceToken)

	const (
		traceID   = "4bf92f3577b34da6a3ce929d0e0e4736"
		requestID = "req_trace_test_0001"
	)

	// 上报一条带 trace_id 的事件。
	payload := map[string]any{
		"events": []map[string]any{
			{
				"request_id":       requestID,
				"trace_id":         traceID,
				"attempt_id":       "att_trace_test_0001",
				"consumer":         "auth:testconsumerhash",
				"model":            "gpt-4o-mini",
				"status":           "success",
				"http_status":      200,
				"latency_ms":       123,
				"attempt_count":    1,
				"measurement_type": "ACTUAL",
				"input_tokens":     10,
				"output_tokens":    20,
			},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("序列化请求体失败: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/ingest/events",
		bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Eatc-Service-Token", serviceToken)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("上报应返回 200，实际 %d，响应体 %s", rec.Code, rec.Body.String())
	}

	// 直接查库确认 trace_id 已落库。
	var got string
	err = db.Pool().QueryRow(ctx,
		"SELECT trace_id FROM request_events WHERE request_id = $1", requestID,
	).Scan(&got)
	if err != nil {
		t.Fatalf("查询请求事件失败: %v", err)
	}
	if got != traceID {
		t.Fatalf("trace_id 应落库为 %q，实际 %q", traceID, got)
	}
}

// TestIngestAcceptsEmptyTraceID 验证 trace_id 缺省时不影响正常摄取。
//
// 说明：
//
//	老版本网关不带 trace_id，上报不能因此失败——
//	追踪是增强能力，不能成为硬依赖。
func TestIngestAcceptsEmptyTraceID(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const serviceToken = "test-service-token"
	h := newTestServerWithToken(t, db, serviceToken)

	const requestID = "req_trace_test_0002"

	payload := map[string]any{
		"events": []map[string]any{
			{
				"request_id":    requestID,
				"attempt_id":    "att_trace_test_0002",
				"consumer":      "auth:testconsumerhash",
				"model":         "gpt-4o-mini",
				"status":        "success",
				"http_status":   200,
				"latency_ms":    10,
				"attempt_count": 1,
			},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("序列化请求体失败: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/ingest/events",
		bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Eatc-Service-Token", serviceToken)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("缺省 trace_id 时上报应返回 200，实际 %d", rec.Code)
	}

	var got string
	err = db.Pool().QueryRow(ctx,
		"SELECT trace_id FROM request_events WHERE request_id = $1", requestID,
	).Scan(&got)
	if err != nil {
		t.Fatalf("查询请求事件失败: %v", err)
	}
	if got != "" {
		t.Fatalf("缺省 trace_id 应落库为空串，实际 %q", got)
	}
}

// TestIngestUpsertKeepsTraceID 验证重复上报同一 request_id 时 trace_id 不被清空。
//
// 说明：
//
//	UPSERT 场景很常见：网关重试、业务侧重放。
//	若第二次上报没带 trace_id，绝不能把已有的 trace_id 覆盖成空串——
//	那等于把调用链信息擦掉了。
func TestIngestUpsertKeepsTraceID(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const serviceToken = "test-service-token"
	h := newTestServerWithToken(t, db, serviceToken)

	const (
		traceID   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		requestID = "req_trace_test_0003"
	)

	// 第一次：带 trace_id。
	first := map[string]any{
		"events": []map[string]any{
			{
				"request_id":    requestID,
				"trace_id":      traceID,
				"attempt_id":    "att_trace_test_0003a",
				"consumer":      "auth:testconsumerhash",
				"model":         "gpt-4o-mini",
				"status":        "failed",
				"http_status":   500,
				"latency_ms":    50,
				"attempt_count": 1,
			},
		},
	}
	body, _ := json.Marshal(first)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/ingest/events",
		bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Eatc-Service-Token", serviceToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次上报应返回 200，实际 %d", rec.Code)
	}

	// 第二次：同一 request_id，不带 trace_id。
	second := map[string]any{
		"events": []map[string]any{
			{
				"request_id":    requestID,
				"attempt_id":    "att_trace_test_0003b",
				"consumer":      "auth:testconsumerhash",
				"model":         "gpt-4o-mini",
				"status":        "success",
				"http_status":   200,
				"latency_ms":    80,
				"attempt_count": 2,
			},
		},
	}
	body2, _ := json.Marshal(second)
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/ingest/events",
		bytes.NewReader(body2))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Eatc-Service-Token", serviceToken)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("重复上报应返回 200，实际 %d", rec2.Code)
	}

	var got string
	var attemptCount int
	err := db.Pool().QueryRow(ctx,
		"SELECT trace_id, attempt_count FROM request_events WHERE request_id = $1",
		requestID,
	).Scan(&got, &attemptCount)
	if err != nil {
		t.Fatalf("查询请求事件失败: %v", err)
	}
	if got != traceID {
		t.Fatalf("重复上报不应擦除 trace_id，期望 %q，实际 %q", traceID, got)
	}
	if attemptCount != 2 {
		t.Fatalf("attempt_count 应更新为 2，实际 %d", attemptCount)
	}
}

// 确认 store.IngestEvent 已带 TraceID 字段（编译期断言）。
var _ = store.IngestEvent{TraceID: ""}
