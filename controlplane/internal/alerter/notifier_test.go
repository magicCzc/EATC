package alerter

// 本文件验证告警外发 Webhook 的行为。
//
// 说明：
//
//	告警落库是「持久记录」，外发是「额外通知渠道」。
//	因此外发失败绝不能影响告警本身，更不能影响评估流程——
//	这一点由 alerter.go 里的调用侧保证，本文件验证通知器自身的行为。

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestWebhookNotifierSendsPayload 验证外发请求的方法、头与体。
func TestWebhookNotifierSendsPayload(t *testing.T) {
	var (
		gotMethod string
		gotPath   string
		gotBody   []byte
		gotType   string
		gotTS     string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotType = r.Header.Get("Content-Type")
		gotTS = r.Header.Get("X-EATC-Timestamp")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n := NewWebhookNotifier(srv.URL+"/hook", "", 0)
	payload := WebhookPayload{
		Title:     "预算用量达到 80%",
		Content:   "租户 1 的 organization/2 用量已达限额的 80%",
		Severity:  "warning",
		TenantID:  1,
		RuleID:    7,
		Subject:   "organization/2",
		UsagePct:  80,
		Timestamp: "2026-12-28T10:00:00+08:00",
	}
	if err := n.Notify(context.Background(), payload); err != nil {
		t.Fatalf("外发应成功: %v", err)
	}

	if gotMethod != http.MethodPost {
		t.Errorf("请求方法应为 POST，实际 %s", gotMethod)
	}
	if gotPath != "/hook" {
		t.Errorf("请求路径应为 /hook，实际 %s", gotPath)
	}
	if gotType != "application/json" {
		t.Errorf("Content-Type 应为 application/json，实际 %s", gotType)
	}
	if gotTS != payload.Timestamp {
		t.Errorf("时间戳头应为 %s，实际 %s", payload.Timestamp, gotTS)
	}

	var decoded WebhookPayload
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatalf("响应体应为合法 JSON: %v", err)
	}
	if decoded.Title != payload.Title {
		t.Errorf("标题不匹配，期望 %s，实际 %s", payload.Title, decoded.Title)
	}
	if decoded.TenantID != payload.TenantID {
		t.Errorf("租户 ID 不匹配，期望 %d，实际 %d", payload.TenantID, decoded.TenantID)
	}
	if decoded.UsagePct != payload.UsagePct {
		t.Errorf("用量比例不匹配，期望 %d，实际 %d", payload.UsagePct, decoded.UsagePct)
	}
}

// TestWebhookNotifierSignsPayload 验证签名头存在且可被接收方校验。
func TestWebhookNotifierSignsPayload(t *testing.T) {
	var gotSig string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get("X-EATC-Signature")
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n := NewWebhookNotifier(srv.URL, "test-secret", 0)
	payload := WebhookPayload{
		Title:     "t",
		Content:   "c",
		Severity:  "info",
		Timestamp: "2026-12-28T10:00:00+08:00",
	}
	if err := n.Notify(context.Background(), payload); err != nil {
		t.Fatalf("外发应成功: %v", err)
	}

	if gotSig == "" {
		t.Fatalf("配置密钥后应产生签名头")
	}

	// 接收方按同样算法校验签名。
	body, _ := json.Marshal(payload)
	mac := hmac.New(sha256.New, []byte("test-secret"))
	mac.Write([]byte(payload.Timestamp))
	mac.Write([]byte("\n"))
	mac.Write(body)
	want := hex.EncodeToString(mac.Sum(nil))
	if gotSig != want {
		t.Errorf("签名不匹配，期望 %s，实际 %s", want, gotSig)
	}
}

// TestWebhookNotifierNoSignatureWithoutSecret 验证未配置密钥时不签名。
func TestWebhookNotifierNoSignatureWithoutSecret(t *testing.T) {
	var gotSig string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// IMPORTANT: 用 Header.Get 取值——http.Header 的键会被规范化，
		// 直接用原始 map 下标查 "X-EATC-Signature" 永远取不到。
		gotSig = r.Header.Get("X-EATC-Signature")
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n := NewWebhookNotifier(srv.URL, "", 0)
	if err := n.Notify(context.Background(), WebhookPayload{Title: "t"}); err != nil {
		t.Fatalf("外发应成功: %v", err)
	}
	if gotSig != "" {
		t.Errorf("未配置密钥时不应发送签名头，实际值 %q", gotSig)
	}
}

// TestWebhookNotifierNonSuccessStatus 验证非 2xx 响应返回错误。
//
// 说明：
//
//	外发失败必须能被调用方感知——
//	调用方据此记 Warn 日志，运维能看出通知渠道挂了。
func TestWebhookNotifierNonSuccessStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	n := NewWebhookNotifier(srv.URL, "", 0)
	err := n.Notify(context.Background(), WebhookPayload{Title: "t"})
	if err == nil {
		t.Fatalf("非 2xx 响应应返回错误")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("错误信息应含状态码，实际 %v", err)
	}
}

// TestWebhookNotifierEmptyURL 验证未配置地址时返回错误。
func TestWebhookNotifierEmptyURL(t *testing.T) {
	n := NewWebhookNotifier("", "", 0)
	if err := n.Notify(context.Background(), WebhookPayload{Title: "t"}); err == nil {
		t.Fatalf("地址为空时应返回错误")
	}
}

// TestWebhookNotifierTimeout 验证外发超时被正确处理。
func TestWebhookNotifierTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	n := NewWebhookNotifier(srv.URL, "", 50*time.Millisecond)
	err := n.Notify(context.Background(), WebhookPayload{Title: "t"})
	if err == nil {
		t.Fatalf("超时时应返回错误")
	}
	if !strings.Contains(err.Error(), "webhook") {
		t.Errorf("错误信息应说明是 webhook 发送失败，实际 %v", err)
	}
}

// TestWebhookNotifierContextCancel 验证上下文取消后立即返回。
func TestWebhookNotifierContextCancel(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	n := NewWebhookNotifier(srv.URL, "", 5*time.Second)
	if err := n.Notify(ctx, WebhookPayload{Title: "t"}); err == nil {
		t.Fatalf("上下文已取消时应返回错误")
	}
}

// TestSignPayloadIsStable 验证签名对相同输入稳定、对不同输入变化。
func TestSignPayloadIsStable(t *testing.T) {
	a := signPayload("k", "ts", []byte("body"))
	b := signPayload("k", "ts", []byte("body"))
	if a != b {
		t.Errorf("相同输入的签名应一致，实际 %s 与 %s", a, b)
	}

	c := signPayload("k", "ts", []byte("body2"))
	if a == c {
		t.Errorf("不同请求体的签名应不同")
	}

	d := signPayload("k2", "ts", []byte("body"))
	if a == d {
		t.Errorf("不同密钥的签名应不同")
	}

	e := signPayload("k", "ts2", []byte("body"))
	if a == e {
		t.Errorf("不同时间戳的签名应不同（防重放）")
	}
}
