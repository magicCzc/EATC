// mock OIDC IdP：P2-4 SSO 端到端验证的测试桩。
//
// 提供完整的 OIDC 授权码流程端点：
//
//	GET /.well-known/openid-configuration  发现文档
//	GET /jwks                              RSA 公钥集（RS256 验签用）
//	GET /authorize                         授权端点（模拟登录页）
//	POST /token                            令牌端点（授权码换 id_token）
//
// 行为简化（测试桩定位）：
//   - /authorize 不渲染真实登录页，直接 302 回回调并携带 code 与 state；
//   - code 一次性、5 分钟有效，绑定 client_id 与 redirect_uri；
//   - id_token 用固定 RSA 密钥签发（进程启动时生成）；
//   - 用户固定为 sub=mock-user-001 / email=sso-demo@eatc.test / name=SSO演示用户。
//
// 安全说明：仅用于本机验证，绝不暴露到非回环地址（默认 127.0.0.1:18099）。
package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"flag"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// 令牌端点配置常量（与控制面 configs/controlplane.yaml 的 sso 段一致）。
const (
	// clientID 与控制面配置的 client_id 一致。
	clientID = "eatc-controlplane"
	// clientSecret 与控制面配置的 client_secret 一致。
	clientSecret = "eatc-mock-idp-secret"
	// issuer 是 IdP 对外签发者标识（发现文档基地址）。
	issuer = "http://127.0.0.1:18099"
	// codeTTL 是授权码有效期。
	codeTTL = 5 * time.Minute
	// tokenTTL 是 id_token 有效期。
	tokenTTL = 10 * time.Minute
	// kid 是 JWKS 密钥 ID。
	kid = "mock-key-1"
)

// authCodeEntry 是已签发授权码的记录。
type authCodeEntry struct {
	// clientID 是申请时携带的客户端 ID。
	clientID string
	// redirectURI 是申请时的回调地址。
	redirectURI string
	// expiresAt 是过期时刻。
	expiresAt time.Time
}

// mockIDP 是测试桩的服务状态。
type mockIDP struct {
	// mu 保护 codes。
	mu sync.Mutex
	// codes 是已签发的授权码（code → 记录）。
	codes map[string]*authCodeEntry
	// key 是签名用 RSA 私钥（启动时生成）。
	key *rsa.PrivateKey
}

// main 启动 mock IdP 服务。
func main() {
	addr := flag.String("addr", "127.0.0.1:18099", "监听地址")
	flag.Parse()

	// 生成 2048 位 RSA 密钥：测试桩够用且生成快。
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		log.Fatalf("生成 RSA 密钥失败: %v", err)
	}
	s := &mockIDP{
		codes: make(map[string]*authCodeEntry),
		key:   key,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", s.handleDiscovery)
	mux.HandleFunc("GET /jwks", s.handleJWKS)
	mux.HandleFunc("GET /authorize", s.handleAuthorize)
	mux.HandleFunc("POST /token", s.handleToken)

	log.Printf("mock OIDC IdP 已启动 issuer=%s addr=%s", issuer, *addr)
	if err := http.ListenAndServe(*addr, mux); err != nil {
		log.Fatal(err)
	}
}

// handleDiscovery 返回 OIDC 发现文档。
func (s *mockIDP) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"issuer":                                issuer,
		"authorization_endpoint":                issuer + "/authorize",
		"token_endpoint":                        issuer + "/token",
		"jwks_uri":                              issuer + "/jwks",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"scopes_supported":                      []string{"openid", "profile", "email"},
	})
}

// handleJWKS 返回 RSA 公钥集。
func (s *mockIDP) handleJWKS(w http.ResponseWriter, r *http.Request) {
	pub := &s.key.PublicKey
	// 模数与指数按 RFC 7517 用 base64url 无填充编码。
	nBytes := pub.N.Bytes()
	eBytes := big.NewInt(int64(pub.E)).Bytes()
	writeJSON(w, map[string]any{
		"keys": []map[string]any{{
			"kty": "RSA",
			"alg": "RS256",
			"use": "sig",
			"kid": kid,
			"n":   base64.RawURLEncoding.EncodeToString(nBytes),
			"e":   base64.RawURLEncoding.EncodeToString(eBytes),
		}},
	})
}

// handleAuthorize 模拟授权端点：校验参数后直接签发 code 并 302 回调。
func (s *mockIDP) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("response_type") != "code" {
		http.Error(w, "仅支持 response_type=code", http.StatusBadRequest)
		return
	}
	if q.Get("client_id") != clientID {
		http.Error(w, "未知 client_id", http.StatusBadRequest)
		return
	}
	redirectURI := q.Get("redirect_uri")
	if redirectURI == "" {
		http.Error(w, "缺少 redirect_uri", http.StatusBadRequest)
		return
	}
	state := q.Get("state")

	// 签发一次性授权码。
	code := randomToken(24)
	s.mu.Lock()
	s.codes[code] = &authCodeEntry{
		clientID:    clientID,
		redirectURI: redirectURI,
		expiresAt:   time.Now().Add(codeTTL),
	}
	s.mu.Unlock()

	target := redirectURI + "?code=" + url.QueryEscape(code) +
		"&state=" + url.QueryEscape(state)
	http.Redirect(w, r, target, http.StatusFound)
}

// handleToken 令牌端点：校验凭证与授权码，签发 id_token。
func (s *mockIDP) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "表单解析失败", http.StatusBadRequest)
		return
	}
	if r.PostForm.Get("grant_type") != "authorization_code" {
		writeTokenError(w, "unsupported_grant_type")
		return
	}
	// 客户端凭证校验（Basic 与表单两种方式都兼容）。
	givenID, givenSecret, hasBasic := r.BasicAuth()
	if !hasBasic {
		givenID = r.PostForm.Get("client_id")
		givenSecret = r.PostForm.Get("client_secret")
	}
	if givenID != clientID || givenSecret != clientSecret {
		writeTokenError(w, "invalid_client")
		return
	}
	if r.PostForm.Get("redirect_uri") == "" {
		writeTokenError(w, "invalid_request")
		return
	}

	// 授权码校验：存在、未过期、client 与 redirect 匹配、一次性。
	code := r.PostForm.Get("code")
	s.mu.Lock()
	entry, ok := s.codes[code]
	if ok {
		delete(s.codes, code) // 一次性：立即删除防重放。
	}
	s.mu.Unlock()
	if !ok || time.Now().After(entry.expiresAt) {
		writeTokenError(w, "invalid_grant")
		return
	}
	if entry.clientID != givenID || entry.redirectURI != r.PostForm.Get("redirect_uri") {
		writeTokenError(w, "invalid_grant")
		return
	}

	now := time.Now()
	idToken, err := s.signIDToken(now)
	if err != nil {
		writeTokenError(w, "server_error")
		return
	}
	writeJSON(w, map[string]any{
		"access_token": "mock-access-" + randomToken(8),
		"token_type":   "Bearer",
		"expires_in":   int(tokenTTL.Seconds()),
		"id_token":     idToken,
	})
}

// signIDToken 用 RSA 私钥签发固定用户的 id_token。
func (s *mockIDP) signIDToken(now time.Time) (string, error) {
	headerJSON, _ := json.Marshal(map[string]any{
		"alg": "RS256",
		"kid": kid,
		"typ": "JWT",
	})
	payloadJSON, _ := json.Marshal(map[string]any{
		"iss":   issuer,
		"sub":   "mock-user-001",
		"aud":   clientID,
		"exp":   now.Add(tokenTTL).Unix(),
		"iat":   now.Unix(),
		"email": "sso-demo@eatc.test",
		"name":  "SSO演示用户",
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." +
		base64.RawURLEncoding.EncodeToString(payloadJSON)
	digest := sha256Sum([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, cryptoSHA256Hash, digest)
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// writeJSON 写 JSON 响应。
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// writeTokenError 按 OAuth2 规范返回令牌端点错误。
func writeTokenError(w http.ResponseWriter, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": code})
}

// randomToken 生成 n 字节随机数的 base64url 字符串。
func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// sha256Sum 计算摘要。
func sha256Sum(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

// cryptoSHA256Hash 是签名算法标识。
const cryptoSHA256Hash = crypto.SHA256
