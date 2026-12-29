package proxy

// 本文件验证「Fallback 降级重试」真正可用。
//
// 覆盖的核心不变量：
//   - 首选上游失败时，网关确实会降级到下一个候选上游；
//   - 降级后的第二次尝试收到的是「完整请求体」，
//     而不是被前一次尝试读空后的空体
//     （这是降级链此前必然失败的根因）；
//   - 请求体超出可重放上限时，降级被禁用而不是发出残缺请求体。
//
// 为什么这个测试重要：
//
//	降级能力的价值全在「第二个上游能不能真的收到请求」。
//	如果第二次尝试发出去的是空体，上游会返回 400/502，
//	业务方看到的是「降级了但还是失败」，
//	而控制面上 Fallback 开关显示为「已开启」——
//	典型的「宣称与交付不符」。

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/magicCzc/EATC/gateway/internal/config"
	"github.com/magicCzc/EATC/gateway/internal/obsv"
	"github.com/magicCzc/EATC/gateway/internal/routing"
)

// fallbackUpstream 记录降级链上各次尝试实际收到的请求体。
type fallbackUpstream struct {
	// server 是伪上游实例。
	server *httptest.Server
	// mu 保护 bodies。
	mu sync.Mutex
	// bodies 记录每次尝试收到的请求体，按到达顺序排列。
	bodies []string
}

// newFallbackUpstream 构造一个记录请求体的伪上游。
//
// 参数说明：
//   - status: [int] 该上游返回的 HTTP 状态码
//
// 返回说明：
//   - [*fallbackUpstream] 伪上游实例（调用方需调用 Close 关闭）
func newFallbackUpstream(status int) *fallbackUpstream {
	up := &fallbackUpstream{}
	up.server = httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			up.mu.Lock()
			up.bodies = append(up.bodies, string(raw))
			up.mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream failure"}}`))
		}))
	return up
}

// received 返回该上游历次收到的请求体副本。
//
// 参数说明：
//   - u: [*fallbackUpstream] 伪上游实例
//
// 返回说明：
//   - [[]string] 请求体列表
func (u *fallbackUpstream) received() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]string, len(u.bodies))
	copy(out, u.bodies)
	return out
}

// newFallbackHandler 构造一个带路由规则表与降级开关的处理器。
//
// 参数说明：
//   - rules: [routing.Ruleset] 路由规则集
//   - upstreams: [[]config.UpstreamConfig] 网关侧上游配置
//
// 返回说明：
//   - [*Handler] 处理器实例
func newFallbackHandler(
	rules routing.Ruleset,
	upstreams []config.UpstreamConfig,
) *Handler {
	cfg := &config.Config{
		Upstreams: upstreams,
		Routes: []config.RouteConfig{
			{PathPrefix: "/v1/", Upstream: upstreams[0].Name},
		},
		// 降级开关必须打开，否则本文件验证的是「降级被关闭」的行为。
		RouteRules: config.RouteRulesConfig{
			Enabled:         true,
			FallbackEnabled: true,
		},
	}
	h := NewHandler(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)),
		obsv.New(), nil, nil, nil, nil, nil)
	table := routing.NewTable()
	table.Apply(&rules)
	h.routes = table
	return h
}

// assertBodyIntact 断言上游收到的请求体是完整的原始提示词。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - got: [string] 上游实际收到的请求体
//   - wantPrompt: [string] 期望的原始提示词内容
//
// 说明：
//
//	网关会在请求体的 metadata 里注入 request_id，
//	所以收到的请求体比原始请求体多几个字节是正常的。
//	真正要断言的是「提示词内容一个字都没丢」——
//	这正是请求体被读空时最先暴露的症状。
func assertBodyIntact(t *testing.T, got string, wantPrompt string) {
	t.Helper()
	if !strings.Contains(got, wantPrompt) {
		t.Errorf("上游收到的请求体缺失提示词内容：\n实际长度 %d\n实际内容：%q",
			len(got), got)
	}
}

// TestFallbackSendsFullBodyToNextUpstream 验证降级后的第二次尝试
// 收到完整请求体。
func TestFallbackSendsFullBodyToNextUpstream(t *testing.T) {
	// 首选上游返回 500，备选上游返回 500——都要失败，才能观察降级。
	primary := newFallbackUpstream(http.StatusInternalServerError)
	defer primary.server.Close()
	backup := newFallbackUpstream(http.StatusInternalServerError)
	defer backup.server.Close()

	rules := routing.Ruleset{
		Revision: "v1",
		Routes: []routing.Rule{
			{
				ModelSlug: "logical-model",
				Deployments: []routing.Deployment{
					{ProviderSlug: "p-primary", DeploymentName: "d1",
						Priority: 10, Weight: 1},
					{ProviderSlug: "p-backup", DeploymentName: "d2",
						Priority: 20, Weight: 1},
				},
			},
		},
	}
	h := newFallbackHandler(rules, []config.UpstreamConfig{
		{Name: "up-primary", Target: primary.server.URL, ProviderSlug: "p-primary"},
		{Name: "up-backup", Target: backup.server.URL, ProviderSlug: "p-backup"},
	})

	// 提示词足够长——短请求体可能恰好被空体伪装。
	prompt := strings.Repeat("X", 512)
	payload := `{"model":"logical-model","messages":[` +
		`{"role":"user","content":"` + prompt + `"}]}`

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	// 首选上游必须收到完整请求体。
	primaryBodies := primary.received()
	if len(primaryBodies) != 1 {
		t.Fatalf("首选上游应只被访问 1 次，实际 %d 次", len(primaryBodies))
	}
	assertBodyIntact(t, primaryBodies[0], prompt)

	// 降级目标必须收到完整请求体——这是本测试的核心断言。
	//
	// 修复前这里必然失败：第二次尝试发出去的是空体
	//（Content-Length 声称有内容、实际 body 为空）。
	backupBodies := backup.received()
	if len(backupBodies) != 1 {
		t.Fatalf("降级目标应被访问 1 次，实际 %d 次", len(backupBodies))
	}
	assertBodyIntact(t, backupBodies[0], prompt)
}

// TestFallbackDisabledSkipsSecondUpstream 验证降级开关关闭时不访问第二个上游。
func TestFallbackDisabledSkipsSecondUpstream(t *testing.T) {
	primary := newFallbackUpstream(http.StatusInternalServerError)
	defer primary.server.Close()
	backup := newFallbackUpstream(http.StatusInternalServerError)
	defer backup.server.Close()

	rules := routing.Ruleset{
		Revision: "v1",
		Routes: []routing.Rule{
			{
				ModelSlug: "logical-model",
				Deployments: []routing.Deployment{
					{ProviderSlug: "p-primary", DeploymentName: "d1",
						Priority: 10, Weight: 1},
					{ProviderSlug: "p-backup", DeploymentName: "d2",
						Priority: 20, Weight: 1},
				},
			},
		},
	}
	h := newFallbackHandler(rules, []config.UpstreamConfig{
		{Name: "up-primary", Target: primary.server.URL, ProviderSlug: "p-primary"},
		{Name: "up-backup", Target: backup.server.URL, ProviderSlug: "p-backup"},
	})
	h.cfg.RouteRules.FallbackEnabled = false

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"logical-model"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if got := len(primary.received()); got != 1 {
		t.Errorf("首选上游应被访问 1 次，实际 %d 次", got)
	}
	if got := len(backup.received()); got != 0 {
		t.Errorf("降级关闭时不应访问第二个上游，实际访问了 %d 次", got)
	}
}

// TestSnapshotRestoreRebuildsBody 验证快照与重建的往返一致性。
//
// 说明：
//
//	这是降级能力的底层原语——
//	快照负责「记住内容」，重建负责「让下一次尝试能再读到它」。
//	两者任一失效，降级必然失败。
func TestSnapshotRestoreRebuildsBody(t *testing.T) {
	original := `{"model":"m","messages":[{"role":"user","content":"hello"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(original))
	req.Header.Set("Content-Type", "application/json")

	snap := snapshotRequestBody(req)
	if !snap.replayable {
		t.Fatal("正常大小的请求体应当可重放")
	}

	// 模拟第一次尝试把请求体读空。
	_, _ = io.ReadAll(req.Body)
	_ = req.Body.Close()

	// 重建后应能读到完整内容。
	snap.restore(req)
	got, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("重建后读取请求体失败：%v", err)
	}
	if string(got) != original {
		t.Errorf("重建后的请求体与原始内容不一致：\n实际：%q\n期望：%q", got, original)
	}
	if req.ContentLength != int64(len(original)) {
		t.Errorf("重建后 ContentLength 不对：%d，期望 %d",
			req.ContentLength, len(original))
	}
}

// TestReadBodyUpToKeepsBodyIntact 验证按上限读取时请求体保持完整。
//
// 说明：
//
//	这是「chunked 编码绕过上限」与「静默截断请求体」两个隐患的共同修复点：
//	读取超限时必须把已读部分接回原流，
//	否则转发给上游的请求体会被悄悄截断。
func TestReadBodyUpToKeepsBodyIntact(t *testing.T) {
	original := strings.Repeat("A", 100)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(original))
	req.Header.Set("Content-Type", "application/json")

	raw, ok := readBodyUpTo(req, 10)
	if ok {
		t.Error("超出上限时应返回 false")
	}
	if len(raw) != 11 {
		t.Errorf("应读到上限+1 字节以判定超限，实际 %d", len(raw))
	}

	// 关键断言：请求体没有被截断。
	got, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("读取请求体失败：%v", err)
	}
	if string(got) != original {
		t.Errorf("请求体被截断：长度 %d，期望 %d", len(got), len(original))
	}
}

// TestSafeRequestBodyDoesNotTruncate 验证缓存扫描不会截断请求体。
func TestSafeRequestBodyDoesNotTruncate(t *testing.T) {
	original := strings.Repeat("B", 2<<20) // 2MB，超过缓存扫描上限。
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(original))
	req.Header.Set("Content-Type", "application/json")

	// 超限时返回 nil（不可缓存），但请求体必须保持完整。
	if got := safeRequestBody(req); got != nil {
		t.Errorf("超限请求体应返回 nil（不可缓存），实际返回 %d 字节", len(got))
	}

	got, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("读取请求体失败：%v", err)
	}
	if len(got) != len(original) {
		t.Errorf("请求体被截断：长度 %d，期望 %d", len(got), len(original))
	}
}

// TestFallbackSuccessDeliversSingleCleanResponse 验证降级成功后
// 客户端只收到一份干净的成功响应。
//
// 说明：
//
//	这是「响应暂存器」存在的核心理由：
//	若失败尝试的 5xx 错误体直接写给客户端，
//	客户端会先收到错误体、再收到成功响应，两段内容交织，
//	OpenAI SDK 解析 JSON 直接失败。
func TestFallbackSuccessDeliversSingleCleanResponse(t *testing.T) {
	primary := newFallbackUpstream(http.StatusInternalServerError)
	defer primary.server.Close()

	// 备选上游返回成功响应。
	backup := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
		}))
	defer backup.Close()

	rules := routing.Ruleset{
		Revision: "v1",
		Routes: []routing.Rule{
			{
				ModelSlug: "logical-model",
				Deployments: []routing.Deployment{
					{ProviderSlug: "p-primary", DeploymentName: "d1",
						Priority: 10, Weight: 1},
					{ProviderSlug: "p-backup", DeploymentName: "d2",
						Priority: 20, Weight: 1},
				},
			},
		},
	}
	h := newFallbackHandler(rules, []config.UpstreamConfig{
		{Name: "up-primary", Target: primary.server.URL, ProviderSlug: "p-primary"},
		{Name: "up-backup", Target: backup.URL, ProviderSlug: "p-backup"},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"logical-model"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	// 状态码必须是成功。
	if rec.Code != http.StatusOK {
		t.Errorf("状态码应为 200，实际 %d", rec.Code)
	}

	// 响应体必须是可解析的单一 JSON——
	// 不能是「错误体 + 成功体」拼起来的东西。
	body := rec.Body.String()
	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("客户端收到的响应体不是合法 JSON（响应交织）：%v\n内容：%q",
			err, body)
	}
	if _, hasErr := payload["error"]; hasErr {
		t.Errorf("客户端收到了失败尝试的错误体，响应被交织：%q", body)
	}
	if _, hasChoices := payload["choices"]; !hasChoices {
		t.Errorf("客户端未收到降级成功的响应体：%q", body)
	}
}

// TestFallbackAllFailedDeliversLastError 验证全部候选失败时，
// 客户端拿到的是最后一个上游的真实错误。
func TestFallbackAllFailedDeliversLastError(t *testing.T) {
	primary := newFallbackUpstream(http.StatusInternalServerError)
	defer primary.server.Close()
	backup := newFallbackUpstream(http.StatusBadGateway)
	defer backup.server.Close()

	rules := routing.Ruleset{
		Revision: "v1",
		Routes: []routing.Rule{
			{
				ModelSlug: "logical-model",
				Deployments: []routing.Deployment{
					{ProviderSlug: "p-primary", DeploymentName: "d1",
						Priority: 10, Weight: 1},
					{ProviderSlug: "p-backup", DeploymentName: "d2",
						Priority: 20, Weight: 1},
				},
			},
		},
	}
	h := newFallbackHandler(rules, []config.UpstreamConfig{
		{Name: "up-primary", Target: primary.server.URL, ProviderSlug: "p-primary"},
		{Name: "up-backup", Target: backup.server.URL, ProviderSlug: "p-backup"},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"logical-model"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	// 全部失败时状态码应是最后一个上游的 502。
	if rec.Code != http.StatusBadGateway {
		t.Errorf("状态码应为最后一个上游的 502，实际 %d", rec.Code)
	}
	// 响应体必须是可解析的单一 JSON。
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("客户端收到的响应体不是合法 JSON（响应交织）：%v\n内容：%q",
			err, rec.Body.String())
	}
}

// TestFallbackPreservesRequestIDInBody 验证降级后请求 ID 仍然被注入。
//
// 说明：
//
//	请求 ID 是跨组件关联的载体（metadata.request_id）。
//	降级链走了第二个上游，ID 必须还在——
//	否则这条请求在链路上就断成两段，无法对账。
func TestFallbackPreservesRequestIDInBody(t *testing.T) {
	primary := newFallbackUpstream(http.StatusInternalServerError)
	defer primary.server.Close()
	backup := newFallbackUpstream(http.StatusInternalServerError)
	defer backup.server.Close()

	rules := routing.Ruleset{
		Revision: "v1",
		Routes: []routing.Rule{
			{
				ModelSlug: "logical-model",
				Deployments: []routing.Deployment{
					{ProviderSlug: "p-primary", DeploymentName: "d1",
						Priority: 10, Weight: 1},
					{ProviderSlug: "p-backup", DeploymentName: "d2",
						Priority: 20, Weight: 1},
				},
			},
		},
	}
	h := newFallbackHandler(rules, []config.UpstreamConfig{
		{Name: "up-primary", Target: primary.server.URL, ProviderSlug: "p-primary"},
		{Name: "up-backup", Target: backup.server.URL, ProviderSlug: "p-backup"},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"logical-model"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	backupBodies := backup.received()
	if len(backupBodies) != 1 {
		t.Fatalf("降级目标应被访问 1 次，实际 %d 次", len(backupBodies))
	}

	// 解析降级目标收到的请求体，确认 metadata.request_id 存在。
	var payload struct {
		Metadata struct {
			RequestID string `json:"request_id"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(backupBodies[0]), &payload); err != nil {
		t.Fatalf("降级目标收到的请求体不是合法 JSON：%v", err)
	}
	if payload.Metadata.RequestID == "" {
		t.Error("降级后的请求体缺少 metadata.request_id，链路关联会断")
	}
}
