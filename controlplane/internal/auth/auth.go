// Package auth 提供控制面的认证与授权核心能力。
//
// 包含三部分：
//  1. 密码哈希与校验：argon2id（PHC 标准编码格式）。
//  2. 令牌签发与校验：HS256 JWT，携带用户身份与租户上下文。
//  3. 权限判定：把角色绑定的权限码集合用于路由级授权。
//
// 安全设计：
//   - 密码永不落库明文，只存 argon2id 哈希。
//   - 令牌签名密钥来自配置，不硬编码在代码里。
//   - 权限判定在服务端完成，不信任客户端传来的任何角色标识。
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// 密码哈希参数。
//
// 说明：
//
//	这三个值是 OWASP 推荐的 argon2id 最低配置。
//	内存 64MB / 迭代 3 次 / 并行度 2，在本机开发机上单次哈希约 50-100ms，
//	足以让暴力破解成本高昂，又不至于让登录接口明显变慢。
const (
	// argon2Memory 是内存占用（KiB）。
	argon2Memory uint32 = 64 * 1024
	// argon2Iterations 是迭代轮数。
	argon2Iterations uint32 = 3
	// argon2Parallelism 是并行度。
	argon2Parallelism uint8 = 2
	// argon2SaltLength 是随机盐字节数。
	argon2SaltLength = 16
	// argon2KeyLength 是输出密钥字节数。
	argon2KeyLength = 32
)

// ErrInvalidPassword 表示密码校验不通过。
//
// 说明：
//
//	区分「密码错误」与「用户不存在」在登录场景下会造成用户枚举风险，
//	因此上层拿到的都是同一个错误。
var ErrInvalidPassword = errors.New("用户名或密码错误")

// HashPassword 计算密码的 argon2id 哈希。
//
// 参数说明：
//   - password: [string] 明文密码
//
// 返回说明：
//   - [string] PHC 格式哈希，形如 $argon2id$v=19$m=65536,t=3,p=2$<salt>$<hash>
//   - [error] 随机数生成失败时的错误
//
// 使用示例：
//
//	>>> hashed, err := auth.HashPassword("correct-horse")
//	>>> if err != nil { panic(err) }
//	>>> fmt.Println(hashed[:20]) // $argon2id$v=19$m=65536
//
// 异常情况：
//   - 系统随机源不可用：返回错误，此时不应放行登录。
func HashPassword(password string) (string, error) {
	// IMPORTANT: 每个密码用独立随机盐，避免相同密码产生相同哈希
	// 而被彩虹表反查。
	salt := make([]byte, argon2SaltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("生成盐值失败: %w", err)
	}

	hash := argon2.IDKey([]byte(password), salt,
		argon2Iterations, argon2Memory, argon2Parallelism, argon2KeyLength)

	// 用无填充 base64 编码，符合 PHC 规范。
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argon2Memory, argon2Iterations, argon2Parallelism,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash),
	), nil
}

// VerifyPassword 校验明文密码是否与哈希匹配。
//
// 参数说明：
//   - password: [string] 待校验的明文密码
//   - encodedHash: [string] PHC 格式哈希
//
// 返回说明：
//   - [bool] 是否匹配
//   - [error] 哈希格式非法时的错误
//
// 使用示例：
//
//	>>> ok, err := auth.VerifyPassword("correct-horse", storedHash)
//	>>> if err != nil { panic(err) }
//	>>> fmt.Println(ok) // true
//
// 异常情况：
//   - 哈希格式非法（不是存储层写入的）：返回错误，视为校验失败。
//   - 密码不匹配：返回 false，不返回错误。
//
// 说明：
//
//	使用 subtle.ConstantTimeCompare 做恒定时间比较，
//	避免通过响应耗时差异侧信道逐字节猜测哈希。
func VerifyPassword(password, encodedHash string) (bool, error) {
	parts := strings.Split(encodedHash, "$")
	// PHC 格式固定 6 段：["", "argon2id", "v=19", "m=..,t=..,p=..", salt, hash]
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false, fmt.Errorf("密码哈希格式非法")
	}

	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil {
		return false, fmt.Errorf("密码哈希版本解析失败: %w", err)
	}
	if version != argon2.Version {
		return false, fmt.Errorf("不支持的密码哈希版本: %d", version)
	}

	var memory, iterations uint32
	var parallelism uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d",
		&memory, &iterations, &parallelism); err != nil {
		return false, fmt.Errorf("密码哈希参数解析失败: %w", err)
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, fmt.Errorf("密码盐值解析失败: %w", err)
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false, fmt.Errorf("密码哈希解析失败: %w", err)
	}

	got := argon2.IDKey([]byte(password), salt,
		iterations, memory, parallelism, uint32(len(want)))

	return subtle.ConstantTimeCompare(got, want) == 1, nil
}
