package guardrails

import (
	"strings"
	"testing"
)

// TestSanitizeEmail 覆盖邮箱脱敏的典型与边界场景。
func TestSanitizeEmail(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"纯邮箱", "user@example.com", MaskEmail},
		{"文本中嵌入邮箱", "联系 user@example.com 谢谢", "联系 " + MaskEmail + " 谢谢"},
		{"带点号本地部分", "first.last@example.com", MaskEmail},
		{"带下划线", "my_user@corp.example.com", MaskEmail},
		{"带加号", "user+tag@example.com", MaskEmail},
		{"多级域名", "a@b.c.example.com", MaskEmail},
		{"负向-缺TLD", "user@example", "user@example"},
		{"负向-缺@", "userexample.com", "userexample.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, hits := SanitizeText(tc.in)
			if got != tc.want {
				t.Fatalf("脱敏结果不符: got=%q want=%q", got, tc.want)
			}
			hasMask := strings.Contains(tc.want, "已脱敏")
			if hasMask != (hits > 0) {
				t.Fatalf("命中数不符: hits=%d 但期望含掩码=%v", hits, hasMask)
			}
		})
	}
}

// TestSanitizeBankCard 覆盖银行卡脱敏与 Luhn 校验。
func TestSanitizeBankCard(t *testing.T) {
	// 通过 Luhn 校验的测试卡号（Visa 测试号族）。
	const valid = "4111111111111111"
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"纯卡号", valid, MaskBankCard},
		{"文本中嵌入卡号", "卡号 " + valid + " 已收到", "卡号 " + MaskBankCard + " 已收到"},
		{"负向-Luhn校验失败", "4111111111111112", "4111111111111112"},
		{"负向-12位太短", "123456789012", "123456789012"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := SanitizeText(tc.in)
			if got != tc.want {
				t.Fatalf("脱敏结果不符: got=%q want=%q", got, tc.want)
			}
		})
	}
}

// TestSanitizeAPIKey 覆盖 API Key 脱敏的典型与边界场景。
func TestSanitizeAPIKey(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"OpenAI风格", "sk-abcdefghijklmnopqrstuvwxyz123456", MaskAPIKey},
		{"EATC风格", "sk-eatc-622bfe0d85f7a49e22f9cfb9f6416d", MaskAPIKey},
		{"GitHub PAT", "ghp_abcdefghijklmnopqrstuvwxyz0123", MaskAPIKey},
		{"AWS Access Key", "AKIAIOSFODNN7EXAMPLE", MaskAPIKey},
		{"文本中嵌入", "key sk-abcdefghijklmnopqrstuvwxyz123456 无效",
			"key " + MaskAPIKey + " 无效"},
		{"负向-太短", "sk-short", "sk-short"},
		{"负向-无前缀", "abcdefghijklmnopqrstuvwxyz123456", "abcdefghijklmnopqrstuvwxyz123456"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := SanitizeText(tc.in)
			if got != tc.want {
				t.Fatalf("脱敏结果不符: got=%q want=%q", got, tc.want)
			}
		})
	}
}

// TestLuhnCheck 覆盖 Luhn 算法的正确性。
func TestLuhnCheck(t *testing.T) {
	cases := []struct {
		num  string
		want bool
	}{
		{"4111111111111111", true},
		{"5500005555555559", true},
		{"4111111111111112", false},
		{"1234567890123", false},
		{"abcd", false},
		{"", false},
	}
	for _, tc := range cases {
		t.Run(tc.num, func(t *testing.T) {
			if got := luhnCheck(tc.num); got != tc.want {
				t.Fatalf("Luhn 校验不符: got=%v want=%v", got, tc.want)
			}
		})
	}
}

// TestSanitizePIIMixed 覆盖多类型 PII 混合文本。
//
// 说明：
//
//	这条用例专门验证「处理顺序」的正确性——
//	API Key 必须最先处理，否则密钥里的长数字段会被卡号规则切碎。
func TestSanitizePIIMixed(t *testing.T) {
	in := "邮箱 user@example.com 卡号 4111111111111111 密钥 sk-abcdefghijklmnopqrstuvwxyz123456 手机 13812345678"
	got, hits := SanitizeText(in)

	want := "邮箱 " + MaskEmail +
		" 卡号 " + MaskBankCard +
		" 密钥 " + MaskAPIKey +
		" 手机 " + MaskPhone
	if got != want {
		t.Fatalf("混合脱敏不符:\n got=%q\nwant=%q", got, want)
	}
	if hits != 4 {
		t.Fatalf("命中数应为 4: hits=%d", hits)
	}
}

// TestAPIKeyNotBrokenByCardRule 验证 API Key 不会被卡号规则切碎。
//
// 说明：
//
//	这是顺序约束的回归防线：若有人把卡号规则提到 API Key 之前，
//	密钥里的 16 位数字会被当成卡号切掉，剩下碎片。
func TestAPIKeyNotBrokenByCardRule(t *testing.T) {
	const key = "sk-4111111111111111abcdefghijklmnop"
	got, _ := SanitizeText(key)

	if got != MaskAPIKey {
		t.Fatalf("API Key 应被完整脱敏为一个掩码: got=%q", got)
	}
	if strings.Contains(got, "4111111111111111") {
		t.Fatalf("API Key 内的数字段不应残留: got=%q", got)
	}
}

// TestDetectPIIKind 验证 PII 类别归类。
func TestDetectPIIKind(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"邮箱", "user@example.com", "email"},
		{"API Key", "sk-abcdefghijklmnopqrstuvwxyz123456", "api_key"},
		{"卡号", "4111111111111111", "bank_card"},
		{"干净文本", "hello world", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := detectPIIKind(tc.in); got != tc.want {
				t.Fatalf("类别归类不符: got=%q want=%q", got, tc.want)
			}
		})
	}
}
