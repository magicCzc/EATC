package config

import (
	"os"
	"regexp"
	"strings"
)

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
// >>> expandEnv("${EATC_UPSTREAM_CREDENTIAL}")
// ("", true)
// >>> expandEnv("${EATC_UPSTREAM_CREDENTIAL:-sk-placeholder}")
// ("sk-placeholder", true)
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
	// 上游转发凭证：New API 渠道密钥，属敏感信息。
	//
	// 说明：留空表示原样透传调用方的 Authorization 头，
	// 因此只有配置了渠道凭证的上游才会被覆盖。
	if envValue, ok := os.LookupEnv("EATC_UPSTREAM_CREDENTIAL"); ok && envValue != "" {
		for i := range c.Upstreams {
			if c.Upstreams[i].Credential != "" {
				c.Upstreams[i].Credential = envValue
			}
		}
	}

	// 数据面上报服务令牌：需与控制面 ingest.service_token 保持一致。
	if envValue, ok := os.LookupEnv("EATC_INGEST_SERVICE_TOKEN"); ok && envValue != "" {
		c.Telemetry.ServiceToken = envValue
	}
}
