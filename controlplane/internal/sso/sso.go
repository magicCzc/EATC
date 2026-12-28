// Package sso 实现 OIDC 授权码登录（P2-4 单点登录）。
//
// 职责边界（与用户确认的方案一致）：
//
//  1. SSO 只负责「你是谁」——通过 OIDC Authorization Code Flow
//     向外部 IdP 验证用户身份；
//  2. 验证成功后控制面签发【自有 JWT】——现有 RBAC/租户边界/
//     前端刷新机制零改动，IdP 的 token 绝不透传给前端；
//  3. JIT（Just-In-Time）自动开通——首次登录按 (issuer, subject)
//     自动建号并挂默认角色，无需管理员预先建号。
//
// 授权码流程（生活化比喻：取快递）：
//
//	① /auth/sso/login   —— 生成「取件码申请单」（state），跳去驿站（IdP）；
//	② IdP 登录页        —— 驿站验证身份，给你一张「取件码」（code）寄回回调；
//	③ /auth/sso/callback—— 我们拿取件码 + 私有凭证（client_secret）去驿站
//	                       后台换包裹（id_token），当面验货（验签+防篡改）；
//	④ 签发自有 JWT      —— 拆包裹确认是你，发我们自己系统的门禁卡。
//
// 安全要点：
//   - state 随机 32 字节 + HttpOnly Cookie 保存，回调时严格比对（防 CSRF）；
//   - id_token 用 IdP 的 JWKS 公钥 RS256 验签 + iss/aud/exp 全校验；
//   - 授权码换取在服务端完成，client_secret 绝不进浏览器。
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
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// OIDC 错误定义。
var (
	// ErrNotConfigured 表示 SSO 未启用（缺配置）。
	ErrNotConfigured = errors.New("SSO 未启用")
	// ErrInvalidState 表示 state 校验失败（过期/不匹配，疑似 CSRF）。
	ErrInvalidState = errors.New("state 校验失败")
	// ErrInvalidIDToken 表示 id_token 验签或声明校验失败。
	ErrInvalidIDToken = errors.New("id_token 无效")
	// ErrCodeExchange 表示授权码换取失败。
	ErrCodeExchange = errors.New("授权码换取失败")
)

// Config 是 SSO 客户端配置。
type Config struct {
	// Enabled 是总开关。
	Enabled bool `yaml:"enabled"`
	// Issuer 是 IdP 的签发者标识（发现文档的基地址）。
	Issuer string `yaml:"issuer"`
	// ClientID 是 OIDC 客户端 ID。
	ClientID string `yaml:"client_id"`
	// ClientSecret 是 OIDC 客户端密钥。
	ClientSecret string `yaml:"client_secret"`
	// RedirectURL 是回调地址（必须是 IdP 侧登记的准确值）。
	RedirectURL string `yaml:"redirect_url"`
	// Scopes 是申请的 scope，缺省 "openid profile email"。
	Scopes []string `yaml:"scopes"`
	// DefaultTenantSlug 是 JIT 建号时挂载的默认租户。
	DefaultTenantSlug string `yaml:"default_tenant_slug"`
	// DefaultRoleSlug 是 JIT 建号时赋予的默认角色。
	DefaultRoleSlug string `yaml:"default_role_slug"`
}

// discovery 是 OIDC 发现文档的必要字段。
type discovery struct {
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
	Issuer                string `json:"issuer"`
}

// jwks 是 JWKS 文档。
type jwks struct {
	// Keys 是密钥列表。
	Keys []struct {
		Kid string `json:"kid"`
		Kty string `json:"kty"`
		Alg string `json:"alg"`
		N   string `json:"n"`
		E   string `json:"e"`
	} `json:"keys"`
}

// IDTokenClaims 是 id_token 里我们关心的声明。
type IDTokenClaims struct {
	// Subject 是 IdP 侧用户唯一标识（永不变更，绑定键）。
	Subject string `json:"sub"`
	// Email 是用户邮箱。
	Email string `json:"email"`
	// Name 是显示名。
	Name string `json:"name"`

	// Issuer / Audience / Expiry 由标准校验逻辑单独处理，
	// 这里不再重复映射。
}

// Client 是 OIDC 客户端。
type Client struct {
	// cfg 是生效配置。
	cfg Config
	// httpc 是带超时的 HTTP 客户端。
	httpc *http.Client
	// mu 保护下面的发现/密钥缓存。
	mu sync.Mutex
	// disco 是缓存的发现文档。
	disco *discovery
	// keys 是缓存的 JWKS 公钥（kid → rsa 公钥）。
	keys map[string]*rsa.PublicKey
	// keysFetchedAt 是 JWKS 拉取时刻，用于刷新过期。
	keysFetchedAt time.Time
}

// New 创建 SSO 客户端。
//
// 参数说明：
//   - cfg: [Config] 配置
//
// 返回说明：
//   - [*Client] 客户端实例
func New(cfg Config) *Client {
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{"openid", "profile", "email"}
	}
	return &Client{
		cfg:   cfg,
		httpc: &http.Client{Timeout: 10 * time.Second},
	}
}

// Enabled 返回 SSO 是否已启用。
func (c *Client) Enabled() bool {
	return c != nil && c.cfg.Enabled && c.cfg.Issuer != "" && c.cfg.ClientID != ""
}

// Config 返回配置副本（供 handler 读取默认租户/角色等）。
func (c *Client) Config() Config {
	return c.cfg
}

// discover 拉取（或取缓存）OIDC 发现文档。
func (c *Client) discover(ctx context.Context) (*discovery, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.disco != nil {
		return c.disco, nil
	}
	wellKnown := strings.TrimRight(c.cfg.Issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wellKnown, nil)
	if err != nil {
		return nil, fmt.Errorf("构造发现文档请求失败: %w", err)
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("拉取发现文档失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("发现文档返回 %d", resp.StatusCode)
	}
	var d discovery
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d); err != nil {
		return nil, fmt.Errorf("解析发现文档失败: %w", err)
	}
	if d.AuthorizationEndpoint == "" || d.TokenEndpoint == "" || d.JWKSURI == "" {
		return nil, errors.New("发现文档缺少必要端点")
	}
	c.disco = &d
	return c.disco, nil
}

// BuildAuthURL 生成 IdP 授权跳转地址。
//
// 参数说明：
//   - state: [string] 防 CSRF 随机串
//
// 返回说明：
//   - [string] 完整授权 URL
func (c *Client) BuildAuthURL(state string) (string, error) {
	d, err := c.discover(context.Background())
	if err != nil {
		return "", err
	}
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", c.cfg.ClientID)
	q.Set("redirect_uri", c.cfg.RedirectURL)
	q.Set("scope", strings.Join(c.cfg.Scopes, " "))
	q.Set("state", state)
	return d.AuthorizationEndpoint + "?" + q.Encode(), nil
}

// Exchange 用授权码换取并校验 id_token。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - code: [string] IdP 回传的授权码
//
// 返回说明：
//   - [*IDTokenClaims] 校验通过的身份声明
//   - [error] 任何一步失败
//
// 说明：
//
//	流程：POST token 端点（授权码 + 凭证）→ 解析 id_token →
//	JWKS 验签 → iss/aud/exp 校验。
func (c *Client) Exchange(ctx context.Context, code string) (*IDTokenClaims, error) {
	d, err := c.discover(ctx)
	if err != nil {
		return nil, err
	}

	// 第一步：授权码换取令牌。
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", c.cfg.RedirectURL)
	form.Set("client_id", c.cfg.ClientID)
	form.Set("client_secret", c.cfg.ClientSecret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("构造令牌请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.httpc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCodeExchange, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: 端点返回 %d: %s",
			ErrCodeExchange, resp.StatusCode, truncate(string(body), 200))
	}
	var tok struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.IDToken == "" {
		return nil, fmt.Errorf("%w: 响应缺少 id_token", ErrCodeExchange)
	}

	// 第二步：校验 id_token。
	return c.verifyIDToken(d, tok.IDToken)
}

// verifyIDToken 校验 id_token（验签 + 声明校验）。
func (c *Client) verifyIDToken(d *discovery, raw string) (*IDTokenClaims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: 格式非法", ErrInvalidIDToken)
	}
	// 解析头部拿 kid（只解码不验签，头部是公开信息）。
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("%w: 头部解码失败", ErrInvalidIDToken)
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return nil, fmt.Errorf("%w: 头部解析失败", ErrInvalidIDToken)
	}
	// 显式限定 RS256，防 alg 混淆攻击（none/HS256 降级）。
	if header.Alg != "RS256" {
		return nil, fmt.Errorf("%w: 不支持的算法 %s", ErrInvalidIDToken, header.Alg)
	}

	// 拿公钥验签。
	pub, err := c.publicKey(d.JWKSURI, header.Kid)
	if err != nil {
		return nil, err
	}
	signingInput := parts[0] + "." + parts[1]
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("%w: 签名解码失败", ErrInvalidIDToken)
	}
	digest := sha256.Sum256([]byte(signingInput))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		return nil, fmt.Errorf("%w: 签名验证失败", ErrInvalidIDToken)
	}

	// 解析载荷并校验声明。
	payloadJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("%w: 载荷解码失败", ErrInvalidIDToken)
	}
	var payload struct {
		IDTokenClaims
		Issuer   string `json:"iss"`
		Audience any    `json:"aud"`
		Expiry   int64  `json:"exp"`
	}
	if err := json.Unmarshal(payloadJSON, &payload); err != nil {
		return nil, fmt.Errorf("%w: 载荷解析失败", ErrInvalidIDToken)
	}
	if payload.Subject == "" {
		return nil, fmt.Errorf("%w: 缺少 sub", ErrInvalidIDToken)
	}
	if payload.Issuer != c.cfg.Issuer {
		return nil, fmt.Errorf("%w: iss 不匹配", ErrInvalidIDToken)
	}
	// aud 可能是字符串或数组，两种形态都要兼容。
	audOK := false
	switch v := payload.Audience.(type) {
	case string:
		audOK = v == c.cfg.ClientID
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == c.cfg.ClientID {
				audOK = true
				break
			}
		}
	}
	if !audOK {
		return nil, fmt.Errorf("%w: aud 不匹配", ErrInvalidIDToken)
	}
	// exp 允许 30 秒时钟偏移。
	if payload.Expiry > 0 && time.Now().Add(30*time.Second).Unix() > payload.Expiry {
		return nil, fmt.Errorf("%w: 已过期", ErrInvalidIDToken)
	}
	claims := payload.IDTokenClaims
	return &claims, nil
}

// publicKey 拉取（或取缓存）JWKS 并返回 kid 对应的公钥。
func (c *Client) publicKey(jwksURI, kid string) (*rsa.PublicKey, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// 缓存 5 分钟；kid 未命中时强制刷新一次（IdP 可能刚轮换了密钥）。
	if c.keys != nil && time.Since(c.keysFetchedAt) < 5*time.Minute {
		if pub, ok := c.keys[kid]; ok {
			return pub, nil
		}
	}
	if err := c.fetchKeys(jwksURI); err != nil {
		return nil, err
	}
	pub, ok := c.keys[kid]
	if !ok {
		return nil, fmt.Errorf("%w: JWKS 中没有 kid=%s 的密钥", ErrInvalidIDToken, kid)
	}
	return pub, nil
}

// fetchKeys 从 IdP 拉取 JWKS 并解析出 RSA 公钥。
func (c *Client) fetchKeys(jwksURI string) error {
	req, err := http.NewRequestWithContext(context.Background(),
		http.MethodGet, jwksURI, nil)
	if err != nil {
		return fmt.Errorf("构造 JWKS 请求失败: %w", err)
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return fmt.Errorf("拉取 JWKS 失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var set jwks
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set); err != nil {
		return fmt.Errorf("解析 JWKS 失败: %w", err)
	}
	keys := make(map[string]*rsa.PublicKey, len(set.Keys))
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			continue
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil || len(eBytes) > 4 {
			continue
		}
		// 大端序还原指数。
		e := 0
		for _, b := range eBytes {
			e = e<<8 | int(b)
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: e}
	}
	c.keys = keys
	c.keysFetchedAt = time.Now()
	return nil
}

// NewState 生成防 CSRF 的随机 state。
func NewState() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成 state 失败: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// truncate 截断字符串用于日志。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
