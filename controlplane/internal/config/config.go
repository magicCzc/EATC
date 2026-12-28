// Package config 提供控制面服务的配置数据结构与加载逻辑。
//
// 配置采用「代码内置默认值 + YAML 覆盖」的方式：默认值保证零配置即可启动，
// YAML 用于本机开发与部署环境调整。
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

// Config 是控制面的完整配置。
type Config struct {
	// Server 是监听与超时配置。
	Server ServerConfig `yaml:"server"`
	// Database 是 PostgreSQL 连接配置。
	Database DatabaseConfig `yaml:"database"`
	// Log 是日志配置。
	Log LogConfig `yaml:"log"`
	// Auth 是认证配置。
	Auth AuthConfig `yaml:"auth"`
	// Ingest 是数据面事件摄取配置。
	Ingest IngestConfig `yaml:"ingest"`
	// SSO 是 OIDC 单点登录配置（P2-4）。
	SSO SSOConfig `yaml:"sso"`
	// Reconcile 是对账定时调度配置（P4-6）。
	Reconcile ReconcileConfig `yaml:"reconcile"`
	// Alert 是告警通知配置。
	Alert AlertConfig `yaml:"alert"`

	// configDir 是配置文件所在目录（绝对路径），
	// 用于把配置里的相对路径解析成与进程 cwd 无关的绝对路径。
	// 由 Load 在读取文件时写入；使用内置默认配置时为空。
	configDir string
}

// ResolvePath 把配置中的相对路径解析为绝对路径。
//
// 参数说明：
//   - p: [string] 配置中的路径
//
// 返回说明：
//   - [string] 绝对路径；p 本身是绝对路径或无配置文件时原样返回
//
// 说明：
//
//	相对路径一律以「配置文件所在目录」为基准解析，
//	与进程从哪里启动无关。
func (c *Config) ResolvePath(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	if c.configDir == "" {
		return p
	}
	return filepath.Join(c.configDir, p)
}

// ServerConfig 是 HTTP 服务监听与超时配置。
type ServerConfig struct {
	// Listen 是监听地址，如 "127.0.0.1:8081"。
	Listen string `yaml:"listen"`
	// ReadTimeout 是读请求超时。
	ReadTimeout time.Duration `yaml:"read_timeout"`
	// WriteTimeout 是写响应超时。
	WriteTimeout time.Duration `yaml:"write_timeout"`
	// IdleTimeout 是 keep-alive 空闲连接超时。
	IdleTimeout time.Duration `yaml:"idle_timeout"`
	// ShutdownTimeout 是优雅关闭等待时间。
	ShutdownTimeout time.Duration `yaml:"shutdown_timeout"`
}

// DatabaseConfig 是 PostgreSQL 连接配置。
type DatabaseConfig struct {
	// DSN 是连接串，如 postgres://eatc:secret@127.0.0.1:5432/eatc?sslmode=disable。
	DSN string `yaml:"dsn"`
	// MaxConns 是连接池上限。
	MaxConns int32 `yaml:"max_conns"`
	// MinConns 是连接池常驻连接数。
	MinConns int32 `yaml:"min_conns"`
	// ConnectTimeout 是建连超时。
	ConnectTimeout time.Duration `yaml:"connect_timeout"`
	// StatementTimeout 是单条 SQL 执行超时，防止慢查询拖垮连接池。
	StatementTimeout time.Duration `yaml:"statement_timeout"`
}

// LogConfig 是日志配置。
type LogConfig struct {
	// Level 是日志级别：debug / info / warn / error。
	Level string `yaml:"level"`
	// Format 是日志格式：json / text。
	Format string `yaml:"format"`
}

// AuthConfig 是认证与令牌签发配置。
type AuthConfig struct {
	// SecretKey 是令牌签名密钥（HMAC），生产环境必须由环境变量注入。
	SecretKey string `yaml:"secret_key"`
	// TokenTTL 是访问令牌有效期。
	TokenTTL time.Duration `yaml:"token_ttl"`
	// RefreshTTL 是刷新令牌有效期。
	RefreshTTL time.Duration `yaml:"refresh_ttl"`
}

// IngestConfig 是数据面事件摄取配置。
//
// 说明：
//
//	摄取接口是数据面网关把真实调用事件上报到控制面的入口，
//	用独立的服务令牌认证，与用户 JWT 分开。
type IngestConfig struct {
	// ServiceToken 是数据面上报用的服务令牌。
	//
	// 说明：
	//
	//	为空时摄取入口直接拒绝所有请求（不放行），
	//	避免误配置导致任何组件都能写入用量数据。
	ServiceToken string `yaml:"service_token"`
}

// SSOConfig 是 OIDC 单点登录配置（P2-4）。
type SSOConfig struct {
	// Enabled 是总开关。
	Enabled bool `yaml:"enabled"`
	// Issuer 是 IdP 签发者标识（发现文档基地址）。
	Issuer string `yaml:"issuer"`
	// ClientID 是 OIDC 客户端 ID。
	ClientID string `yaml:"client_id"`
	// ClientSecret 是 OIDC 客户端密钥。
	ClientSecret string `yaml:"client_secret"`
	// RedirectURL 是回调地址（须与 IdP 登记一致）。
	RedirectURL string `yaml:"redirect_url"`
	// Scopes 是申请的 scope，缺省 openid profile email。
	Scopes []string `yaml:"scopes"`
	// DefaultTenantSlug 是 JIT 建号时挂载的默认租户。
	DefaultTenantSlug string `yaml:"default_tenant_slug"`
	// DefaultRoleSlug 是 JIT 建号时赋予的默认角色。
	DefaultRoleSlug string `yaml:"default_role_slug"`
}

// ReconcileConfig 是对账定时调度配置。
//
// 说明：
//
//	调度器只负责「到点触发」，账单内容仍必须来自外部来源；
//	缺省关闭，避免在未配置账单来源时产生无意义的扫描。
type ReconcileConfig struct {
	// Enabled 是调度器总开关。
	Enabled bool `yaml:"enabled"`
	// ScanInterval 是调度扫描周期，缺省 10 分钟。
	ScanInterval time.Duration `yaml:"scan_interval"`
}

// AlertConfig 是告警外部通知配置。
//
// 说明：
//
//	告警始终写入 alerts 表（这是持久记录，不依赖外部系统）。
//	本段配置控制「是否额外推送到外部 Webhook」——
//	用于把预算预警实时送达企业微信 / 钉钉 / 飞书等。
type AlertConfig struct {
	// WebhookEnabled 是外发开关。
	//
	// 说明：缺省关闭——未配置接收地址时不应尝试外发。
	WebhookEnabled bool `yaml:"webhook_enabled"`
	// WebhookURL 是接收地址。
	//
	// 说明：为空时即使开关打开也不外发（缺省安全）。
	WebhookURL string `yaml:"webhook_url"`
	// WebhookSecret 是签名密钥，空表示不签名。
	//
	// 说明：用于接收方校验消息来源，防止伪造告警。
	WebhookSecret string `yaml:"webhook_secret"`
	// WebhookTimeout 是单次外发超时，缺省 10 秒。
	WebhookTimeout time.Duration `yaml:"webhook_timeout"`
}

// Default 返回内置默认配置。
//
// 默认值面向本机开发：控制面监听 8081，连本机 PostgreSQL 的 eatc 库。
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			Listen:          "127.0.0.1:8081",
			ReadTimeout:     30 * time.Second,
			WriteTimeout:    30 * time.Second,
			IdleTimeout:     120 * time.Second,
			ShutdownTimeout: 15 * time.Second,
		},
		Database: DatabaseConfig{
			DSN:              "postgres://eatc:eatc@127.0.0.1:5432/eatc?sslmode=disable",
			MaxConns:         10,
			MinConns:         2,
			ConnectTimeout:   10 * time.Second,
			StatementTimeout: 30 * time.Second,
		},
		Log: LogConfig{
			Level:  "info",
			Format: "text",
		},
		Auth: AuthConfig{
			SecretKey:  "eatc-dev-secret-change-me",
			TokenTTL:   2 * time.Hour,
			RefreshTTL: 168 * time.Hour,
		},
		// 缺省不开启摄取入口：必须显式配置服务令牌才可写入用量数据。
		Ingest: IngestConfig{
			ServiceToken: "",
		},
		// 缺省不开对账调度：需显式开启并配置账单来源。
		Reconcile: ReconcileConfig{
			Enabled:      false,
			ScanInterval: 10 * time.Minute,
		},
		// 缺省不开告警外发：需显式开启并配置接收地址。
		Alert: AlertConfig{
			WebhookEnabled: false,
			WebhookURL:     "",
			WebhookTimeout: 10 * time.Second,
		},
	}
}

// Load 从 YAML 文件加载配置，并与默认值合并。
//
// 参数说明：
//   - path: [string] 配置文件路径。为空时直接返回默认配置。
//
// 返回说明：
//   - [*Config] 合并后的有效配置
//   - [error] 文件读取或解析失败时的错误
//
// 使用示例：
// >>> cfg, err := config.Load("controlplane/configs/controlplane.yaml")
// >>> if err != nil { panic(err) }
// >>> fmt.Println(cfg.Server.Listen)
func Load(path string) (*Config, error) {
	cfg := Default()
	if path == "" {
		return cfg, nil
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置文件 %s 失败: %w", path, err)
	}

	// 记录配置文件所在目录：配置里的相对路径以此为基准解析。
	if abs, absErr := filepath.Abs(path); absErr == nil {
		cfg.configDir = filepath.Dir(abs)
	}

	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
	}

	// 展开 YAML 里的 ${VAR} / ${VAR:-default} 环境变量占位符。
	// 逐个敏感字段处理，避免把占位符写进日志或错误信息。
	for _, field := range []*string{
		&cfg.Database.DSN,
		&cfg.Auth.SecretKey,
		&cfg.Ingest.ServiceToken,
		&cfg.SSO.ClientSecret,
		&cfg.Alert.WebhookURL,
		&cfg.Alert.WebhookSecret,
	} {
		*field = expandEnv(*field)
	}

	// 环境变量优先级高于 YAML，用于生产环境注入真实凭据。
	applyEnvOverrides(cfg)

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	warnIfDevSecret(cfg)
	return cfg, nil
}

// Validate 校验配置的必填项。
//
// 返回说明：
//   - [error] 校验不通过时的错误描述
func (c *Config) Validate() error {
	if c.Server.Listen == "" {
		return fmt.Errorf("server.listen 不能为空")
	}
	if c.Database.DSN == "" {
		return fmt.Errorf("database.dsn 不能为空")
	}
	if c.Database.MaxConns <= 0 {
		return fmt.Errorf("database.max_conns 必须大于 0")
	}
	if c.Database.MinConns < 0 {
		return fmt.Errorf("database.min_conns 不能为负数")
	}
	if c.Database.MinConns > c.Database.MaxConns {
		return fmt.Errorf("database.min_conns 不能大于 max_conns")
	}
	if c.Auth.SecretKey == "" {
		return fmt.Errorf("auth.secret_key 不能为空")
	}
	if c.Auth.TokenTTL <= 0 {
		return fmt.Errorf("auth.token_ttl 必须大于 0")
	}
	return nil
}
