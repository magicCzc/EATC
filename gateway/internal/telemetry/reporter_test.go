package telemetry

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// newTestLogger 创建一个丢弃输出的测试日志器。
//
// 参数说明：
//   - t: [*testing.T] 测试句柄
//
// 返回说明：
//   - [*slog.Logger] 日志器
func newTestLogger(t *testing.T) *slog.Logger {
	t.Helper()
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestReporterDisabled 未启用时不发送任何请求。
//
// 说明：
//
//	这是最基本的安全约束——未配置控制面时网关不该产生网络请求。
func TestReporterDisabled(t *testing.T) {
	var hits int32
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
	defer srv.Close()

	rep := New(Options{
		Enabled:         false,
		ControlPlaneURL: srv.URL,
		ServiceToken:    "token",
	}, newTestLogger(t))

	rep.Report(Event{RequestID: "r1", AttemptID: "a1"})
	time.Sleep(200 * time.Millisecond)

	mu.Lock()
	got := hits
	mu.Unlock()
	if got != 0 {
		t.Fatalf("未启用时不应发送请求，实际发送 %d 次", got)
	}
	_ = rep.Close()
}

// TestReporterMissingToken 缺少服务令牌时禁用上报。
func TestReporterMissingToken(t *testing.T) {
	var hits int32
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
	defer srv.Close()

	rep := New(Options{
		Enabled:         true,
		ControlPlaneURL: srv.URL,
		ServiceToken:    "",
	}, newTestLogger(t))

	rep.Report(Event{RequestID: "r1", AttemptID: "a1"})
	time.Sleep(200 * time.Millisecond)

	mu.Lock()
	got := hits
	mu.Unlock()
	if got != 0 {
		t.Fatalf("缺少服务令牌时不应发送请求，实际发送 %d 次", got)
	}
	_ = rep.Close()
}

// TestReporterSendsBatch 验证事件被正确批量发送到控制面。
// TestReporterIncludesEndpointClass 验证端点类别进入上报报文。
//
// WHY 这条断言重要：
//
//	端点类别是控制面「按端点统计成本」的唯一依据。
//	如果 JSON 标签写错或字段遗漏，
//	控制面会收到空类别并归到 other——
//	表面正常，实际多模态业务的账全归到了对话桶。
//
// 使用示例：
//
//	go test -run TestReporterIncludesEndpointClass ./internal/telemetry/
func TestReporterIncludesEndpointClass(t *testing.T) {
	var mu sync.Mutex
	var gotClass string
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var payload struct {
				Events []struct {
					Class string `json:"class"`
				} `json:"events"`
			}
			_ = json.Unmarshal(body, &payload)
			mu.Lock()
			if len(payload.Events) > 0 {
				gotClass = payload.Events[0].Class
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
	defer srv.Close()

	rep := New(Options{
		Enabled:         true,
		ControlPlaneURL: srv.URL,
		ServiceToken:    "secret-token",
		BatchSize:       1,
		FlushInterval:   100 * time.Millisecond,
	}, newTestLogger(t))

	rep.Report(Event{
		RequestID:       "req-class",
		AttemptID:       "att-class",
		Model:           "eatc-image",
		Class:           "image",
		Status:          StatusSuccess,
		HTTPStatus:      200,
		MeasurementType: MeasurementActual,
		InputTokens:     10,
	})

	time.Sleep(400 * time.Millisecond)
	_ = rep.Close()

	mu.Lock()
	defer mu.Unlock()
	if gotClass != "image" {
		t.Fatalf("上报报文中的端点类别 = %q，期望 image", gotClass)
	}
}

func TestReporterSendsBatch(t *testing.T) {
	type received struct {
		// Events 是收到的���件列表。
		Events []Event `json:"events"`
		// Token 是收到的服务令牌。
		Token string `json:"-"`
	}

	var mu sync.Mutex
	var got []received
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var payload received
			_ = json.Unmarshal(body, &payload)
			payload.Token = r.Header.Get(serviceTokenHeader)
			mu.Lock()
			got = append(got, payload)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
	defer srv.Close()

	rep := New(Options{
		Enabled:         true,
		ControlPlaneURL: srv.URL,
		ServiceToken:    "secret-token",
		BatchSize:       10,
		FlushInterval:   100 * time.Millisecond,
	}, newTestLogger(t))

	rep.Report(Event{
		RequestID:       "req-1",
		AttemptID:       "att-1",
		Consumer:        "auth:abc",
		Model:           "eatc-main",
		Status:          StatusSuccess,
		HTTPStatus:      200,
		MeasurementType: MeasurementActual,
		InputTokens:     10,
		OutputTokens:    20,
	})
	rep.Report(Event{
		RequestID:       "req-2",
		AttemptID:       "att-2",
		Consumer:        "auth:def",
		Model:           "eatc-main",
		Status:          StatusSuccess,
		HTTPStatus:      200,
		MeasurementType: MeasurementActual,
		InputTokens:     30,
		OutputTokens:    40,
	})

	// 等待刷新周期结束。
	time.Sleep(400 * time.Millisecond)
	_ = rep.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(got) == 0 {
		t.Fatal("未收到任何上报请求")
	}

	total := 0
	for _, p := range got {
		if p.Token != "secret-token" {
			t.Errorf("服务令牌不正确: %q", p.Token)
		}
		total += len(p.Events)
	}
	if total != 2 {
		t.Fatalf("期望上报 2 条事件，实际 %d 条", total)
	}

	// 校验事件内容未被篡改。
	first := got[0].Events[0]
	if first.RequestID != "req-1" || first.AttemptID != "att-1" {
		t.Errorf("事件标识不正确: %+v", first)
	}
	if first.InputTokens != 10 || first.OutputTokens != 20 {
		t.Errorf("Token 数不正确: %+v", first)
	}
}

// TestNormalizeMeasurement 验证测量类型规范化。
//
// 说明：
//
//	PRD 明令禁止伪造用量数据：
//	- ACTUAL（本次调用真实返回）与 ESTIMATED（P2-2 缓存命中——
//	  携带的是缓存条目里的真实历史 usage，标注来源非伪造）
//	保留 Token 数；
//	其余测量类型必须降级为 UNKNOWN 且 Token 置零。
func TestNormalizeMeasurement(t *testing.T) {
	cases := []struct {
		// name 是用例名称。
		name string
		// input 是输入的测量类型。
		input string
		// wantMeasurement 是期望的测量类型。
		wantMeasurement string
		// wantTokensKept 是 Token 数是否应保留。
		wantTokensKept bool
	}{
		{"实际值保持不变", MeasurementActual, MeasurementActual, true},
		{"缓存命中估算值保留", MeasurementEstimated, MeasurementEstimated, true},
		{"空值降级", "", MeasurementUnknown, false},
		{"乱写值降级", "whatever", MeasurementUnknown, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := Event{
				MeasurementType: tc.input,
				InputTokens:     100,
				OutputTokens:    200,
				CachedTokens:    50,
			}
			normalizeMeasurement(&ev)
			if ev.MeasurementType != tc.wantMeasurement {
				t.Errorf("测量类型 = %q，期望 %q",
					ev.MeasurementType, tc.wantMeasurement)
			}
			if tc.wantTokensKept {
				if ev.InputTokens != 100 || ev.OutputTokens != 200 {
					t.Errorf("实际值的 Token 数不应被清零: %+v", ev)
				}
				return
			}
			if ev.InputTokens != 0 || ev.OutputTokens != 0 || ev.CachedTokens != 0 {
				t.Errorf("非实际值的 Token 数应清零: %+v", ev)
			}
		})
	}
}

// TestReportNeverBlocks 验证队列满时投递不阻塞。
//
// 说明：
//
//	这是「上报不得影响转发链路」的硬约束。
func TestReportNeverBlocks(t *testing.T) {
	rep := New(Options{
		Enabled:         true,
		ControlPlaneURL: "http://127.0.0.1:1", // 故意指向不可达地址
		ServiceToken:    "token",
		QueueSize:       1,
		BatchSize:       1,
		FlushInterval:   time.Hour,
	}, newTestLogger(t))
	defer func() { _ = rep.Close() }()

	done := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ {
			rep.Report(Event{RequestID: "r", AttemptID: "a"})
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("投递阻塞了超过 3 秒，违反非阻塞约束")
	}

	stats := rep.Stats()
	if stats.Dropped == 0 {
		t.Error("队列满时应有事件被丢弃计数")
	}
}

// TestSpoolFallback 控制面不可用时事件落入本地兜底文件。
func TestSpoolFallback(t *testing.T) {
	dir := t.TempDir()

	// 指向不可达地址，强制触发兜底路径。
	rep := New(Options{
		Enabled:         true,
		ControlPlaneURL: "http://127.0.0.1:1",
		ServiceToken:    "token",
		BatchSize:       1,
		FlushInterval:   100 * time.Millisecond,
		SpoolDir:        dir,
	}, newTestLogger(t))

	rep.Report(Event{
		RequestID:       "req-spool",
		AttemptID:       "att-spool",
		MeasurementType: MeasurementActual,
		InputTokens:     1,
	})

	time.Sleep(500 * time.Millisecond)
	_ = rep.Close()

	path := filepath.Join(dir, spoolFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("兜底文件应存在: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("兜底文件内容为空")
	}
}

// TestSpoolReplay 兜底文件中的事件能被读回。
func TestSpoolReplay(t *testing.T) {
	dir := t.TempDir()
	store, err := newSpoolStore(dir, newTestLogger(t))
	if err != nil {
		t.Fatalf("创建兜底存储失败: %v", err)
	}

	events := []Event{
		{RequestID: "r1", AttemptID: "a1", InputTokens: 5},
		{RequestID: "r2", AttemptID: "a2", InputTokens: 7},
	}
	n, err := store.Append(events)
	if err != nil {
		t.Fatalf("追加失败: %v", err)
	}
	if n != 2 {
		t.Fatalf("期望写入 2 条，实际 %d 条", n)
	}

	read, err := store.ReadAll()
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if len(read) != 2 {
		t.Fatalf("期望读回 2 条，实际 %d 条", len(read))
	}
	if read[0].RequestID != "r1" || read[1].RequestID != "r2" {
		t.Errorf("读回内容不正确: %+v", read)
	}

	if err := store.Clear(); err != nil {
		t.Fatalf("清空失败: %v", err)
	}
	read, _ = store.ReadAll()
	if len(read) != 0 {
		t.Fatalf("清空后应为空，实际 %d 条", len(read))
	}
}
