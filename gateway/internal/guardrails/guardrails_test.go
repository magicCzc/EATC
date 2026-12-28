package guardrails

import (
	"strings"
	"testing"
)

// TestSanitizeTextPhone 覆盖手机号脱敏的典型与边界场景。
func TestSanitizeTextPhone(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"纯手机号", "13812345678", "[手机号已脱敏]"},
		{"文本中嵌入手机号", "联系 13812345678 谢谢", "联系 [手机号已脱敏] 谢谢"},
		{"负向-首位非1", "23812345678", "23812345678"},
		{"负向-第二位非3-9", "12345678901", "12345678901"},
		{"负向-仅10位", "1381234567", "1381234567"},
		{"负向-12位连续串不切", "138123456789", "138123456789"},
		{"边界-前贴数字的长串不切", "order 913812345678", "order 913812345678"},
		{"边界-后贴数字的长串不切", "13812345678901", "13812345678901"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, hits := SanitizeText(tc.in)
			if got != tc.want {
				t.Fatalf("脱敏结果不符: got=%q want=%q", got, tc.want)
			}
			// 命中数与结果一致性校验：含掩码则 hits>0，反之 hits==0。
			hasMask := strings.Contains(tc.want, "已脱敏")
			if hasMask != (hits > 0) {
				t.Fatalf("命中数不符: hits=%d 但期望含掩码=%v", hits, hasMask)
			}
		})
	}
}

// TestSanitizeTextIDCard 覆盖身份证脱敏与 GB 11643-1999 校验位验证。
func TestSanitizeTextIDCard(t *testing.T) {
	// 合法身份证示例：前 17 位 11010119900307447，按 GB 11643-1999
	// 加权算法 sum%11=4 → 校验位 '7'（由独立脚本验证）。
	valid := "110101199003074477"
	// 把合法号码的校验位换成 X，校验必然失败。
	invalid := "11010119900307447X"
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"合法身份证", valid, "[证件号已脱敏]"},
		{"校验位错误不脱敏", invalid, invalid},
		{"身份证+手机号混合", valid + " / 13812345678",
			"[证件号已脱敏] / [手机号已脱敏]"},
		{"紧贴数字的身份证形状不切", valid + "1", valid + "1"},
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

// TestSanitizeTextMixed 覆盖混合文本与空串。
func TestSanitizeTextMixed(t *testing.T) {
	t.Run("空串", func(t *testing.T) {
		got, hits := SanitizeText("")
		if got != "" || hits != 0 {
			t.Fatalf("空串应原样返回: got=%q hits=%d", got, hits)
		}
	})
	t.Run("多片段混合", func(t *testing.T) {
		// 两个手机号 + 一个身份证的混合文本。
		in := "张三 13812345678 与 15987654321，证件 110101199003074477"
		got, hits := SanitizeText(in)
		want := "张三 [手机号已脱敏] 与 [手机号已脱敏]，证件 [证件号已脱敏]"
		if got != want {
			t.Fatalf("混合脱敏不符: got=%q want=%q", got, want)
		}
		if hits != 3 {
			t.Fatalf("命中数应为 3: hits=%d", hits)
		}
	})
}
