package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

// devSecretKey 是内置的开发环境默认签名密钥。
//
// IMPORTANT: 仅用于本机开发，公开仓库中不构成真实凭据；
// 生产部署必须通过环境变量 EATC_AUTH_SECRET_KEY 注入真实密钥。
const devSecretKey = "eatc-dev-secret-change-me"

// envPlaceholderPattern 匹配配置值中的环境变量占位符。
//
// 支持两种写法：
//
//	${VAR}          取环境变量 VAR 的值；未设置时替换为空串
//	${VAR:-default} 取环境变量 VAR 的值；未设置时使用 default 作为兜底值
var envPlaceholderPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

// expandEnv 展开配置字符串里的环境变量占位符。
//
// 参数说明：
//   - value: [string] 原始配置值，可能含 ${VAR} 或 ${VAR:-default} 占位符
//
// 返回说明：
//   - [string] 展开后的字符串
//   - [bool] 是否命中了占位符。调用方据此决定是否需要输出提醒日志
//
// 使用示例：
// >>> expandEnv("${EATC_DATABASE_DSN}")
// ("", true)
// >>> expandEnv("${EATC_DATABASE_DSN:-postgres://localhost/eatc}")
// ("postgres://localhost/eatc", true)
func expandEnv(value string) (string, bool) {
	if !strings.Contains(value, "${") {
		return value, false
	}

	matched := false
	expanded := envPlaceholderPattern.ReplaceAllStringFunc(value, func(token string) string {
		matched = true
		groups := envPlaceholderPattern.FindStringSubmatch(token)
		envName := groups[1]
		fallback := groups[2]

		if envValue, ok := os.LookupEnv(envName); ok && envValue != "" {
			return envValue
		}
		return fallback
	})
	return expanded, matched
}

// applyEnvOverrides 用环境变量覆盖敏感配置项。
//
// 覆盖顺序：环境变量 > YAML 值 > 内置开发默认值。
// 之所以放在 YAML 解析之后做，是为了让 YAML 里的占位符
// 与环境变量都能生效，同时保留「不配环境变量也能本机跑通」的能力。
//
// 参数说明：
//   - c: [*Config] 已完成 YAML 解析的配置对象，函数原地修改
//
// 返回说明：
//   - [void]
func applyEnvOverrides(c *Config) {
	// 数据库连接串：内含账号密码，必须由环境变量注入。
	if envValue, ok := os.LookupEnv("EATC_DATABASE_DSN"); ok && envValue != "" {
		c.Database.DSN = envValue
	}

	// 令牌签名密钥：泄露即等于任意伪造访问令牌。
	if envValue, ok := os.LookupEnv("EATC_AUTH_SECRET_KEY"); ok && envValue != "" {
		c.Auth.SecretKey = envValue
	}

	// 数据面摄取令牌：需与网关侧 telemetry.service_token 保持一致。
	if envValue, ok := os.LookupEnv("EATC_INGEST_SERVICE_TOKEN"); ok && envValue != "" {
		c.Ingest.ServiceToken = envValue
	}

	// OIDC 客户端密钥。
	if envValue, ok := os.LookupEnv("EATC_SSO_CLIENT_SECRET"); ok && envValue != "" {
		c.SSO.ClientSecret = envValue
	}
}

// warnIfDevSecret 在敏感字段仍使用内置开发默认值时输出提醒。
//
// 参数说明：
//   - c: [*Config] 待检查的配置对象
//
// 返回说明：
//   - [void]
func warnIfDevSecret(c *Config) {
	if c.Auth.SecretKey == devSecretKey {
		fmt.Fprintf(os.Stderr,
			"[警告] auth.secret_key 正在使用内置开发默认值 %q。\n"+
				"        生产环境请设置环境变量 EATC_AUTH_SECRET_KEY 注入真实密钥。\n",
			devSecretKey)
	}
}
