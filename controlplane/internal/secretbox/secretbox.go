// Package secretbox 实现敏感值的信封加密（envelope encryption）与解密。
//
// 信封格式：
//
//	enc:v1:<kid>:<b64(加密封装后的DEK)>:<b64(nonce)>:<b64(密文)>
//
// 工作原理（生活化比喻：保险柜里放保险柜的钥匙）：
//
//   - DEK（数据加密密钥）：每条记录随机生成一把 32 字节的 AES-256 钥匙，
//     只用来加密这一条记录本身；
//   - KEK（主密钥）：长期保管的主钥匙，只用来「封装」每条记录的 DEK
//     （把 DEK 锁进保险柜），从不直接加密业务数据；
//   - 解密时先用 KEK 从信封里取出 DEK，再用 DEK 还原明文。
//
// 为什么不直接用 KEK 加密数据：直接加密时轮换主密钥要重加密全部存量数据；
// 信封结构下轮换只需用新 KEK 重新封装每条记录的 DEK，
// 数据密文一动不动，轮换成本从「全部数据」降为「每条记录的头部」。
//
// WHY nonce 可以共用：封装（KEK）与数据加密（DEK）用两把不同的钥匙，
// AES-GCM 的 nonce 重放灾难只发生在「同一把密钥重复使用同一个 nonce」时。
// 每条记录随机生成一个 nonce，两把钥匙各自独立地满足唯一性。
// 生活化比喻：同一把钥匙不能重复用同一个「盐」，
// 但两把不同的钥匙可以用同一个——危险的是「钥匙+盐」组合重复，
// 不是盐本身重复。
//
// WHY 双份实现：
//
//	本仓库是 gateway 与 controlplane 两个独立 Go module 的单仓库。
//	Go 的 internal 包只能被所属 module 引用，跨 module 共享需要引入
//	共享库 module（违背当前「只依赖标准库 crypto/*」的约束）。
//	因此两个模块各放一份内容完全相同的实现，各自独立部署所需；
//	修改时必须同步两份文件（gateway/internal/secretbox 与
//	controlplane/internal/secretbox）。
package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// envelopePrefix 是信封密文的固定前缀，用于区分「密文」与「存量明文」。
const envelopePrefix = "enc:v1:"

// nonceSize 是 AES-GCM 标准的随机数长度（字节）。
const nonceSize = 12

// dekSize 是数据加密密钥（DEK）的长度（字节），AES-256 要求 32 字节。
const dekSize = 32

// errNoKeyring 表示「值是密文，但密钥环未配置」。
//
// 说明：
//
//	这是 fail-closed 的统一出口：宁可报错，也不把密文当明文放行。
var errNoKeyring = errors.New(
	"值是加密信封，但密钥环未配置（未设置 EATC_MASTER_KEY）")

// errInvalidSpec 表示密钥环 spec 不合法。
var errInvalidSpec = errors.New("密钥环 spec 不合法")

// Keyring 是主密钥（KEK）集合。
//
// 说明：
//
//	spec 里的第一把是活跃加密钥（Encrypt 只用它），
//	其余钥匙仅用于解密——这是主密钥轮换的过渡形态：
//	新数据用新钥加密，存量密文仍能用旧钥打开，
//	等全部密文都换成新钥封装后再移除旧钥。
type Keyring struct {
	// active 是活跃加密钥的 kid（密钥标识）。
	active string
	// keys 是 kid → KEK 原始字节（32 字节）的映射。
	keys map[string][]byte
}

// ParseKeyring 解析密钥环 spec，构造 Keyring。
//
// 参数说明：
//   - spec: [string] 密钥环描述，形如
//     "<kid1>:<b64-32字节>,<kid2>:<b64-32字节>"；
//     逗号分隔，第一项是活跃加密钥，其余仅可解密；
//     空串（或全空白）表示未启用加密。
//
// 返回说明：
//   - [*Keyring] 密钥环；spec 为空时返回 nil（未启用，不是错误）
//   - [error] spec 不合法时的错误
//
// 使用示例：
//
//	>>> kr, err := ParseKeyring("v2026:AAECAw...,v2025:AQIDBA...")
//	>>> // v2026 用于加密，v2025 仅用于解密轮换前的存量密文
//
// 异常情况：
//   - 条目缺少冒号分隔、base64 解码失败、密钥不是 32 字节、
//     kid 重复、kid 含空白字符、条目为空：返回错误（fail-closed，
//     拒绝带病启动）。
func ParseKeyring(spec string) (*Keyring, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		// 未启用加密：nil 是合法结果，调用方据此走明文路径。
		return nil, nil
	}

	entries := strings.Split(spec, ",")
	kr := &Keyring{keys: make(map[string][]byte, len(entries))}
	for i, entry := range entries {
		kid, raw, err := parseKeyEntry(strings.TrimSpace(entry), i+1)
		if err != nil {
			return nil, err
		}
		if _, dup := kr.keys[kid]; dup {
			return nil, fmt.Errorf("密钥环中 kid %q 重复: %w",
				kid, errInvalidSpec)
		}
		if i == 0 {
			kr.active = kid
		}
		kr.keys[kid] = raw
	}
	return kr, nil
}

// parseKeyEntry 解析单个密钥环条目。
//
// 参数说明：
//   - entry: [string] 单个条目，形如 "<kid>:<base64>"
//   - pos: [int] 条目在 spec 中的位置（从 1 起），用于错误定位
//
// 返回说明：
//   - [string] 密钥标识 kid
//   - [[]byte] 解码后的 32 字节密钥
//   - [error] 条目不合法时的错误
func parseKeyEntry(entry string, pos int) (string, []byte, error) {
	if entry == "" {
		return "", nil, fmt.Errorf("密钥环第 %d 项为空: %w", pos, errInvalidSpec)
	}

	kid, encoded, ok := strings.Cut(entry, ":")
	if !ok {
		return "", nil, fmt.Errorf(
			"密钥环第 %d 项缺少冒号分隔（期望 <kid>:<base64>）: %w",
			pos, errInvalidSpec)
	}
	kid = strings.TrimSpace(kid)
	if kid == "" {
		return "", nil, fmt.Errorf("密钥环第 %d 项的 kid 不能为空: %w",
			pos, errInvalidSpec)
	}
	// kid 会嵌入信封格式（冒号是分隔符），含空白多半是笔误。
	if strings.ContainsAny(kid, " \t\r\n") {
		return "", nil, fmt.Errorf(
			"密钥环第 %d 项的 kid 不能含空白字符: %w", pos, errInvalidSpec)
	}

	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return "", nil, fmt.Errorf(
			"密钥环第 %d 项（kid=%s）不是合法 base64: %w", pos, kid, err)
	}
	if len(raw) != dekSize {
		return "", nil, fmt.Errorf(
			"密钥环第 %d 项（kid=%s）的密钥长度为 %d 字节，必须是 32 字节（AES-256）: %w",
			pos, kid, len(raw), errInvalidSpec)
	}
	return kid, raw, nil
}

// Encrypt 用活跃主密钥把明文加密成信封密文。
//
// 参数说明：
//   - plaintext: [string] 明文；空串原样返回（空值无需加密）
//
// 返回说明：
//   - [string] 形如 enc:v1:<kid>:... 的信封密文；输入为空串时返回空串
//   - [error] 随机数生成或加密失败时的错误
//
// 使用示例：
//
//	>>> sealed, err := kr.Encrypt("sk-upstream-secret")
//	>>> strings.HasPrefix(sealed, "enc:v1:")
//	true
//
// 异常情况：
//   - 密钥环未配置（nil 接收者）：返回错误（fail-closed）；
//   - crypto/rand 读取失败：返回错误。
//
// 说明：
//
//	每条记录独立生成 DEK 与 nonce，因此同一明文两次加密得到的密文不同——
//	这是特性不是缺陷：密文不泄露「两条记录内容相同」这件事。
func (k *Keyring) Encrypt(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if k == nil {
		return "", errNoKeyring
	}

	kek, ok := k.keys[k.active]
	if !ok {
		return "", fmt.Errorf("活跃密钥 %q 不在密钥环中: %w",
			k.active, errInvalidSpec)
	}

	// 每条记录独立随机生成 DEK 与 nonce：
	// DEK 只加密这条记录，KEK 只封装 DEK，两把钥匙各司其职。
	dek := make([]byte, dekSize)
	if _, err := rand.Read(dek); err != nil {
		return "", fmt.Errorf("生成数据加密密钥失败: %w", err)
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("生成随机数失败: %w", err)
	}

	// WHY 封装与数据加密共用同一个 nonce 值是安全的：
	//
	//	AES-GCM 的 nonce 重放灾难只发生在「同一把密钥重复使用
	//	同一个 nonce」时。这里封装用 KEK、数据加密用 DEK——
	//	两把不同的钥匙各自独立满足 nonce 唯一性，
	//	每条记录随机生成一次即对两者同时成立。
	//
	//	生活化比喻：同一把钥匙不能重复用同一个「盐」，
	//	但两把不同的钥匙可以用同一个——
	//	危险的是「钥匙+盐」组合重复，不是盐本身重复。
	wrapped, err := sealAesGcm(kek, nonce, dek)
	if err != nil {
		return "", fmt.Errorf("封装数据加密密钥失败: %w", err)
	}
	ciphertext, err := sealAesGcm(dek, nonce, []byte(plaintext))
	if err != nil {
		return "", fmt.Errorf("加密数据失败: %w", err)
	}

	encode := base64.StdEncoding.EncodeToString
	return envelopePrefix + k.active + ":" + encode(wrapped) + ":" +
		encode(nonce) + ":" + encode(ciphertext), nil
}

// Decrypt 还原信封密文；不带密文前缀的值原样返回（存量明文兼容）。
//
// 参数说明：
//   - value: [string] 待还原的值，可以是明文或信封密文
//
// 返回说明：
//   - [string] 明文（输入是明文时原样返回）
//   - [error] 密文不合法、密钥缺失或校验失败时的错误
//
// 使用示例：
//
//	>>> kr.Decrypt("sk-plain")   // 存量明文直接透传
//	"sk-plain", nil
//	>>> kr.Decrypt(sealed)       // 信封密文还原
//	"sk-secret", nil
//
// 异常情况：
//   - 不带 enc:v1: 前缀：原样返回明文（存量数据向后兼容）；
//   - 带前缀但密钥环未配置（nil 接收者）/ kid 不在密钥环中 /
//     GCM 校验失败（被篡改或钥匙不对）：返回错误（fail-closed）。
//
// 说明：
//
//	WHY 明文透传：存量数据里可能还有升级前落库的明文行，
//	读取时按「不是密文就原样交还」处理，升级不需要一次性数据迁移。
func (k *Keyring) Decrypt(value string) (string, error) {
	if !strings.HasPrefix(value, envelopePrefix) {
		// 存量明文：无前缀即透传，向后兼容。
		return value, nil
	}
	if k == nil {
		return "", errNoKeyring
	}

	// 信封格式：enc:v1:<kid>:<wrappedDEK>:<nonce>:<ciphertext>。
	parts := strings.Split(strings.TrimPrefix(value, envelopePrefix), ":")
	if len(parts) != 4 {
		return "", fmt.Errorf(
			"加密信封格式不合法（期望 %s<kid>:<封装密钥>:<随机数>:<密文>）",
			envelopePrefix)
	}
	kid := parts[0]
	kek, ok := k.keys[kid]
	if !ok {
		return "", fmt.Errorf(
			"密文使用未知密钥标识 %q（密钥可能已从密钥环移除；轮换时旧 kid 必须保留到全部存量密文迁移完成）",
			kid)
	}

	wrapped, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("信封的封装密钥段不是合法 base64: %w", err)
	}
	nonce, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return "", fmt.Errorf("信封的随机数段不是合法 base64: %w", err)
	}
	ciphertext, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil {
		return "", fmt.Errorf("信封的密文段不是合法 base64: %w", err)
	}

	dek, err := openAesGcm(kek, nonce, wrapped)
	if err != nil {
		return "", fmt.Errorf(
			"解封数据密钥失败（主密钥不匹配或信封被篡改）: %w", err)
	}
	plaintext, err := openAesGcm(dek, nonce, ciphertext)
	if err != nil {
		return "", fmt.Errorf(
			"解密数据失败（密文被篡改或数据密钥不匹配）: %w", err)
	}
	return string(plaintext), nil
}

// sealAesGcm 用 AES-256-GCM 加密（输出 = 密文 + 16 字节认证标签）。
//
// 参数说明：
//   - key: [[]byte] 32 字节 AES 密钥
//   - nonce: [[]byte] 12 字节随机数
//   - plaintext: [[]byte] 明文
//
// 返回说明：
//   - [[]byte] 密文（含认证标签）
//   - [error] 密钥或随机数长度非法时的错误
func sealAesGcm(key, nonce, plaintext []byte) ([]byte, error) {
	gcm, err := newAesGcm(key)
	if err != nil {
		return nil, err
	}
	return gcm.Seal(nil, nonce, plaintext, nil), nil
}

// openAesGcm 用 AES-256-GCM 解密并校验认证标签。
//
// 参数说明：
//   - key: [[]byte] 32 字节 AES 密钥
//   - nonce: [[]byte] 12 字节随机数（与加密时相同）
//   - ciphertext: [[]byte] 密文（含认证标签）
//
// 返回说明：
//   - [[]byte] 明文
//   - [error] 认证标签校验失败（密文被篡改或密钥不对）时的错误
func openAesGcm(key, nonce, ciphertext []byte) ([]byte, error) {
	gcm, err := newAesGcm(key)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, fmt.Errorf("AES-GCM 校验失败: %w", err)
	}
	return plain, nil
}

// newAesGcm 构建指定密钥的 AES-GCM 实例。
//
// 参数说明：
//   - key: [[]byte] AES 密钥（16/24/32 字节）
//
// 返回说明：
//   - [cipher.AEAD] AES-GCM 实例
//   - [error] 密钥长度非法或 GCM 初始化失败时的错误
func newAesGcm(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("初始化 AES 失败: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("初始化 AES-GCM 失败: %w", err)
	}
	return gcm, nil
}
