package secretbox

// secretbox 的单元测试。
//
// 覆盖的核心不变量：
//   - 加解密往返（roundtrip）无损；
//   - 主密钥轮换后旧钥仍可解密、新钥立即生效；
//   - 密文任意一段被篡改时显式报错（AES-GCM 认证标签防篡改）；
//   - 未知 kid 显式报错（fail-closed）；
//   - 不带前缀的存量明文原样透传（向后兼容）；
//   - 空串不加密；ParseKeyring 拒绝一切非法输入。

import (
	"encoding/base64"
	"strings"
	"testing"
)

// testKeySpec 构造测试用密钥环条目（密钥由 seed 推导，32 字节）。
//
// 参数说明：
//   - kid: [string] 密钥标识
//   - seed: [byte] 首字节基值，不同 seed 产出不同密钥
//
// 返回说明：
//   - [string] 形如 "<kid>:<base64>" 的密钥环条目
func testKeySpec(kid string, seed byte) string {
	key := make([]byte, dekSize)
	for i := range key {
		key[i] = seed + byte(i)
	}
	return kid + ":" + base64.StdEncoding.EncodeToString(key)
}

// mustKeyring 解析测试用密钥环，失败直接终止测试。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - spec: [string] 密钥环 spec
//
// 返回说明：
//   - [*Keyring] 解析成功的密钥环
func mustKeyring(t *testing.T, spec string) *Keyring {
	t.Helper()
	kr, err := ParseKeyring(spec)
	if err != nil {
		t.Fatalf("解析密钥环 %q 失败: %v", spec, err)
	}
	return kr
}

// flipFirstChar 把 base64 段的首字符换成不同的合法字符，制造篡改。
//
// 参数说明：
//   - s: [string] 原始 base64 文本
//
// 返回说明：
//   - [string] 首字符被替换后的文本（保证与原文不同且仍是合法 base64）
func flipFirstChar(s string) string {
	if s == "" {
		return s
	}
	if s[0] == 'A' {
		return "B" + s[1:]
	}
	return "A" + s[1:]
}

// TestRoundTripAndEnvelopeShape 验证加解密往返与信封格式。
//
// 使用示例：
//
//	go test -run TestRoundTripAndEnvelopeShape ./internal/secretbox/
func TestRoundTripAndEnvelopeShape(t *testing.T) {
	kr := mustKeyring(t, testKeySpec("v2026", 1))
	secret := "sk-eatc-凭据-含中文"

	sealed, err := kr.Encrypt(secret)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	if !strings.HasPrefix(sealed, "enc:v1:v2026:") {
		t.Fatalf("密文应以 enc:v1:<kid>: 开头，实际: %s", sealed)
	}

	// 信封四段齐全，且每段都是合法 base64。
	parts := strings.Split(strings.TrimPrefix(sealed, envelopePrefix), ":")
	if len(parts) != 4 {
		t.Fatalf("信封应为 4 段，实际 %d 段: %s", len(parts), sealed)
	}
	segNames := []string{"封装密钥", "随机数", "密文"}
	for i, name := range segNames {
		if _, err := base64.StdEncoding.DecodeString(parts[i+1]); err != nil {
			t.Fatalf("%s 段不是合法 base64: %v", name, err)
		}
	}

	plain, err := kr.Decrypt(sealed)
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	if plain != secret {
		t.Fatalf("往返结果不一致: got=%q want=%q", plain, secret)
	}
}

// TestEmptyPlaintextSkipsEncryption 验证空串不加密、原样返回。
//
// 使用示例：
//
//	go test -run TestEmptyPlaintextSkipsEncryption ./internal/secretbox/
func TestEmptyPlaintextSkipsEncryption(t *testing.T) {
	kr := mustKeyring(t, testKeySpec("v1", 1))

	sealed, err := kr.Encrypt("")
	if err != nil {
		t.Fatalf("空串加密不应报错: %v", err)
	}
	if sealed != "" {
		t.Fatalf("空串应返回空串，实际: %q", sealed)
	}

	plain, err := kr.Decrypt("")
	if err != nil {
		t.Fatalf("空串解密不应报错: %v", err)
	}
	if plain != "" {
		t.Fatalf("空串解密应返回空串，实际: %q", plain)
	}
}

// TestPlaintextPassthrough 验证不带前缀的存量明文原样透传。
//
// 使用示例：
//
//	go test -run TestPlaintextPassthrough ./internal/secretbox/
func TestPlaintextPassthrough(t *testing.T) {
	kr := mustKeyring(t, testKeySpec("v1", 1))

	plain, err := kr.Decrypt("sk-legacy-plaintext")
	if err != nil {
		t.Fatalf("明文透传不应报错: %v", err)
	}
	if plain != "sk-legacy-plaintext" {
		t.Fatalf("明文应原样返回，实际: %q", plain)
	}
}

// TestEncryptRandomizesCiphertext 验证同一明文两次加密密文不同。
//
// 说明：DEK 与 nonce 每条记录随机生成，密文不泄露内容等价性。
//
// 使用示例：
//
//	go test -run TestEncryptRandomizesCiphertext ./internal/secretbox/
func TestEncryptRandomizesCiphertext(t *testing.T) {
	kr := mustKeyring(t, testKeySpec("v1", 1))

	first, err := kr.Encrypt("same-content")
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	second, err := kr.Encrypt("same-content")
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	if first == second {
		t.Fatal("同一明文两次加密的密文不应相同（DEK/nonce 应随机）")
	}
}

// TestRotationOldKeyStillDecrypts 验证主密钥轮换的过渡语义。
//
// 说明：
//
//	轮换后密钥环为 [新钥, 旧钥]：新钥立即用于加密，
//	旧钥仅保留解密能力，存量密文在迁移期照常可读。
//
// 使用示例：
//
//	go test -run TestRotationOldKeyStillDecrypts ./internal/secretbox/
func TestRotationOldKeyStillDecrypts(t *testing.T) {
	old := mustKeyring(t, testKeySpec("v2025", 1))
	sealedWithOld, err := old.Encrypt("rotation-secret")
	if err != nil {
		t.Fatalf("旧钥加密失败: %v", err)
	}

	// 轮换：第一项是活跃加密钥，其余仅可解密。
	rotated := mustKeyring(t,
		testKeySpec("v2026", 2)+","+testKeySpec("v2025", 1))

	plain, err := rotated.Decrypt(sealedWithOld)
	if err != nil {
		t.Fatalf("轮换后旧钥密文应仍可解密: %v", err)
	}
	if plain != "rotation-secret" {
		t.Fatalf("轮换解密结果不一致: got=%q", plain)
	}

	// 新数据用新钥（活跃 kid）封装。
	sealedWithNew, err := rotated.Encrypt("new-secret")
	if err != nil {
		t.Fatalf("新钥加密失败: %v", err)
	}
	if !strings.HasPrefix(sealedWithNew, "enc:v1:v2026:") {
		t.Fatalf("轮换后应改用新钥加密，实际: %s", sealedWithNew)
	}

	plainNew, err := rotated.Decrypt(sealedWithNew)
	if err != nil {
		t.Fatalf("新钥密文解密失败: %v", err)
	}
	if plainNew != "new-secret" {
		t.Fatalf("新钥往返结果不一致: got=%q", plainNew)
	}
}

// TestTamperDetection 验证密文任意一段被篡改时显式报错。
//
// 说明：AES-GCM 的认证标签是「防拆封条」——
// 任何一段被改动，解密都必须失败而不是带病返回。
//
// 使用示例：
//
//	go test -run TestTamperDetection ./internal/secretbox/
func TestTamperDetection(t *testing.T) {
	kr := mustKeyring(t, testKeySpec("v1", 1))
	sealed, err := kr.Encrypt("tamper-target")
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}

	// 信封结构：enc:v1:<kid>:<wrappedDEK>:<nonce>:<ciphertext>。
	parts := strings.Split(sealed, ":")
	if len(parts) != 6 {
		t.Fatalf("信封段数异常: %s", sealed)
	}

	// 逐段篡改（封装密钥 / 随机数 / 密文三段），认证标签必须拦住每一次。
	segs := []int{3, 4, 5}
	names := []string{"封装密钥", "随机数", "密文"}
	for i, seg := range segs {
		tampered := make([]string, len(parts))
		copy(tampered, parts)
		tampered[seg] = flipFirstChar(parts[seg])

		_, err := kr.Decrypt(strings.Join(tampered, ":"))
		if err == nil {
			t.Fatalf("篡改 %s 段后解密应报错，实际通过: %s", names[i], sealed)
		}
	}
}

// TestUnknownKidRejected 验证 kid 不在密钥环中时显式报错。
//
// 使用示例：
//
//	go test -run TestUnknownKidRejected ./internal/secretbox/
func TestUnknownKidRejected(t *testing.T) {
	writer := mustKeyring(t, testKeySpec("kidA", 1))
	sealed, err := writer.Encrypt("ghost-target")
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}

	// 读取方持有另一把钥匙：kid 未知必须报错而不是静默失败。
	reader := mustKeyring(t, testKeySpec("kidB", 2))
	_, err = reader.Decrypt(sealed)
	if err == nil {
		t.Fatal("未知 kid 解密应报错（fail-closed）")
	}
	if !strings.Contains(err.Error(), "未知密钥标识") {
		t.Fatalf("错误信息应指明未知密钥标识，实际: %v", err)
	}
}

// TestNilKeyringBehavior 验证未配置密钥环（nil）时的行为。
//
// 说明：
//
//	nil 密钥环是「未启用加密」的合法形态：
//	明文照常透传，遇到密文则 fail-closed 报错。
//
// 使用示例：
//
//	go test -run TestNilKeyringBehavior ./internal/secretbox/
func TestNilKeyringBehavior(t *testing.T) {
	var kr *Keyring

	plain, err := kr.Decrypt("sk-plain")
	if err != nil {
		t.Fatalf("nil 密钥环透传明文不应报错: %v", err)
	}
	if plain != "sk-plain" {
		t.Fatalf("明文应原样返回，实际: %q", plain)
	}

	// 伪造一个格式完整的信封：nil 密钥环必须拒绝。
	fake := envelopePrefix + "kid:AAAA:AAAA:AAAA"
	if _, err := kr.Decrypt(fake); err == nil {
		t.Fatal("nil 密钥环遇到密文应报错（fail-closed）")
	}

	if _, err := kr.Encrypt("secret"); err == nil {
		t.Fatal("nil 密钥环加密应报错（fail-closed）")
	}
}

// TestParseKeyringRejectsInvalid 验证非法 spec 一律报错。
//
// 使用示例：
//
//	go test -run TestParseKeyringRejectsInvalid ./internal/secretbox/
func TestParseKeyringRejectsInvalid(t *testing.T) {
	valid32 := base64.StdEncoding.EncodeToString(make([]byte, dekSize))
	cases := []struct {
		name string
		spec string
	}{
		{"缺少冒号分隔", "only-kid"},
		{"base64 非法", "v1:!!!非法字符!!!"},
		{"密钥长度不是 32 字节",
			"v1:" + base64.StdEncoding.EncodeToString(make([]byte, 16))},
		{"kid 重复", testKeySpec("v1", 1) + "," + testKeySpec("v1", 2)},
		{"条目为空", testKeySpec("v1", 1) + ",  "},
		{"kid 含空白字符", "v 1:" + valid32},
		{"kid 为空", ":" + valid32},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kr, err := ParseKeyring(tc.spec)
			if err == nil {
				t.Fatalf("spec %q 应报错，实际通过", tc.spec)
			}
			if kr != nil {
				t.Fatal("解析失败时不应返回密钥环")
			}
		})
	}
}

// TestParseKeyringEmptyMeansDisabled 验证空 spec 表示未启用（nil，不是错误）。
//
// 使用示例：
//
//	go test -run TestParseKeyringEmptyMeansDisabled ./internal/secretbox/
func TestParseKeyringEmptyMeansDisabled(t *testing.T) {
	for _, spec := range []string{"", "   ", "\t"} {
		kr, err := ParseKeyring(spec)
		if err != nil {
			t.Fatalf("空 spec %q 不应报错: %v", spec, err)
		}
		if kr != nil {
			t.Fatalf("空 spec %q 应返回 nil 密钥环", spec)
		}
	}
}
