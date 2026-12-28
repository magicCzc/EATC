package sso

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newTestServer 起一个内嵌 mock IdP（发现文档 + JWKS + token 端点），
// 返回指向它的 Client 与 IdP 私钥。测试结束自动关闭。
func newTestServer(t *testing.T) (*Client, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成测试密钥失败: %v", err)
	}

	mux := http.NewServeMux()
	// 发现文档：指向自身。
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		base := "http://" + r.Host
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 base,
			"authorization_endpoint": base + "/authorize",
			"token_endpoint":         base + "/token",
			"jwks_uri":               base + "/jwks",
		})
	})
	// JWKS：暴露测试私钥对应的公钥。
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		pub := &key.PublicKey
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "test-kid",
				"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
			}},
		})
	})
	// token 端点：校验凭证后返回测试签发的 id_token。
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("client_id") != "test-client" ||
			r.PostForm.Get("client_secret") != "test-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_client"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id_token": ""})
	})

	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	cfg := Config{
		Enabled:      true,
		Issuer:       ts.URL,
		ClientID:     "test-client",
		ClientSecret: "test-secret",
		RedirectURL:  ts.URL + "/callback",
	}
	client := New(cfg)
	return client, key
}

// signTestToken 用给定密钥签发 id_token（与 mock IdP 同款逻辑）。
func signTestToken(
	t *testing.T,
	key *rsa.PrivateKey,
	issuer, audience string,
	exp int64,
	alg, kid string,
) string {
	t.Helper()
	headerJSON, _ := json.Marshal(map[string]any{"alg": alg, "kid": kid})
	payloadJSON, _ := json.Marshal(map[string]any{
		"iss": issuer, "sub": "user-abc", "aud": audience, "exp": exp,
		"email": "a@b.test", "name": "测试用户",
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." +
		base64.RawURLEncoding.EncodeToString(payloadJSON)
	digest := sha256SumForTest([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, cryptoSHAForTest, digest)
	if err != nil {
		t.Fatalf("签名失败: %v", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// sha256SumForTest 计算摘要。
func sha256SumForTest(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

// cryptoSHAForTest 是签名算法标识。
var cryptoSHAForTest = crypto.SHA256

// TestNewState 测试 state 唯一性与长度。
func TestNewState(t *testing.T) {
	s1, err := NewState()
	if err != nil {
		t.Fatalf("生成 state 失败: %v", err)
	}
	s2, _ := NewState()
	if s1 == s2 {
		t.Fatal("两次生成的 state 不应相同")
	}
	if len(s1) < 32 {
		t.Fatalf("state 太短: %d", len(s1))
	}
}

// TestBuildAuthURL 测试授权 URL 组装。
func TestBuildAuthURL(t *testing.T) {
	client, _ := newTestServer(t)
	urlStr, err := client.BuildAuthURL("my-state")
	if err != nil {
		t.Fatalf("构建授权 URL 失败: %v", err)
	}
	for _, want := range []string{
		"/authorize?", "response_type=code", "client_id=test-client",
		"state=my-state", "scope=openid",
	} {
		if !strings.Contains(urlStr, want) {
			t.Fatalf("授权 URL 缺少 %s: %s", want, urlStr)
		}
	}
}

// TestExchangeVerifyOK 测试合法 id_token 的完整校验链路。
func TestExchangeVerifyOK(t *testing.T) {
	client, key := newTestServer(t)
	// 重新起一个带注入 token 的服务器（闭包注入简化：直接测 verify 路径）。
	// 用内嵌 token 端点方式无法注入，改为直接调底层 verifyIDToken。
	d, err := client.discover(context.Background())
	if err != nil {
		t.Fatalf("发现文档失败: %v", err)
	}
	tok := signTestToken(t, key, client.cfg.Issuer, "test-client",
		time.Now().Add(5*time.Minute).Unix(), "RS256", "test-kid")
	claims, err := client.verifyIDToken(d, tok)
	if err != nil {
		t.Fatalf("合法 token 校验失败: %v", err)
	}
	if claims.Subject != "user-abc" || claims.Email != "a@b.test" {
		t.Fatalf("声明不符: %+v", claims)
	}
}

// TestExchangeVerifyRejects 测试各非法情形的拒绝。
func TestExchangeVerifyRejects(t *testing.T) {
	client, key := newTestServer(t)
	d, err := client.discover(context.Background())
	if err != nil {
		t.Fatalf("发现文档失败: %v", err)
	}
	goodExp := time.Now().Add(5 * time.Minute).Unix()

	cases := []struct {
		name string
		tok  string
	}{
		{"alg 混淆-none", signTestToken(t, key, client.cfg.Issuer, "test-client", goodExp, "none", "test-kid")},
		{"alg 混淆-HS256", signTestToken(t, key, client.cfg.Issuer, "test-client", goodExp, "HS256", "test-kid")},
		{"iss 不匹配", signTestToken(t, key, "http://evil.example", "test-client", goodExp, "RS256", "test-kid")},
		{"aud 不匹配", signTestToken(t, key, client.cfg.Issuer, "other-client", goodExp, "RS256", "test-kid")},
		{"已过期", signTestToken(t, key, client.cfg.Issuer, "test-client", time.Now().Add(-time.Minute).Unix(), "RS256", "test-kid")},
		{"未知 kid", signTestToken(t, key, client.cfg.Issuer, "test-client", goodExp, "RS256", "other-kid")},
		{"格式非法", "not.a.jwt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.verifyIDToken(d, tc.tok)
			if err == nil {
				t.Fatal("应当拒绝却通过了")
			}
			if !errors.Is(err, ErrInvalidIDToken) {
				t.Fatalf("错误类型不符: %v", err)
			}
		})
	}
}
