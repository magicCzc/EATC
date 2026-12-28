// Package guardrails 的 PII 形态扩展（P4-4）。
//
// 背景：
//
//	P2-3 只做了手机号与身份证两类。真实生产环境里，平台侧日志里
//	最常泄露的三类是「看起来不像 PII 但确实是 PII」的东西：
//
//	  - 邮箱：用户注册邮箱常出现在错误上下文里；
//	  - 银行卡：支付类业务的订单号/卡号回显；
//	  - API Key：调用方把自己的密钥拼进错误描述、上游把
//	    「key sk-xxx 无效」原样回显——这类泄露最致命，
//	    因为 API Key 是可以直接用的凭据。
//
// 设计取舍：
//
//	银行卡用 Luhn 校验做二次确认，与身份证校验位同理——
//	纯正则会误伤大量普通长数字串（订单号、时间戳拼接串）。
//	Luhn 是纯数学恒等校验，误伤率极低。
//
//	API Key 用「前缀 + 长度」启发式，而不是穷举各家厂商格式——
//	穷举永远追不上新厂商，而漏检的代价是明文密钥落进日志。
//	宁可对「sk- 开头 20 位以上」这类高置信形态脱敏。
package guardrails

import (
	"regexp"
	"strings"
)

// PII 掩码占位符（P4-4 扩展）。
const (
	// MaskEmail 是邮箱脱敏后的占位形式。
	MaskEmail = "[邮箱已脱敏]"

	// MaskBankCard 是银行卡脱敏后的占位形式。
	MaskBankCard = "[卡号已脱敏]"

	// MaskAPIKey 是 API Key 脱敏后的占位形式。
	MaskAPIKey = "[密钥已脱敏]"
)

// PII 形状正则（P4-4 扩展）。
//
// NOTE: 同样遵循「正则找形状 + 手工判边界」的分工。
var (
	// emailPattern 匹配邮箱形状。
	//
	// 说明：
	//
	//	本地部分允许字母数字与 . _ % + -，域名部分要求有 TLD。
	//	不要求 TLD 是 2 位以上纯字母——内部域名（如 mail.corp）
	//	也可能是真实邮箱，收紧会漏检。
	emailPattern = regexp.MustCompile(
		`[A-Za-z0-9._%+\-]+@[A-Za-z0-9\-]+(?:\.[A-Za-z0-9\-]+)+`)

	// bankCardPattern 匹配银行卡形状：13-19 位连续数字。
	//
	// 说明：
	//
	//	ISO/IEC 7812 规定银行卡号为 12-19 位，但实际主流是 13-19。
	//	取 13-19 是为了避开大量 12 位以下的时间戳、订单短号。
	bankCardPattern = regexp.MustCompile(`\d{13,19}`)

	// apiKeyPattern 匹配高置信度的 API Key 形状。
	//
	// 说明：
	//
	//	覆盖三类常见形态：
	//	  1. sk- 前缀 + 长串（OpenAI 风格，含 EATC 自签的 sk-eatc-）
	//	  2. ghp_/gho_/github_pat_ 前缀（GitHub PAT）
	//	  3. AKIA 前缀（AWS Access Key ID）
	//
	//	另有 sk-ant-（Anthropic）被 sk- 规则覆盖。
	apiKeyPattern = regexp.MustCompile(
		`(?i:sk-[A-Za-z0-9_\-]{16,}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{20,}|AKIA[0-9A-Z]{16})`)
)

// luhnCheck 用 Luhn 算法校验卡号。
//
// 参数说明：
//   - num: [string] 纯数字字符串
//
// 返回说明：
//   - bool: true 表示通过 Luhn 校验
//
// 说明：
//
//	Luhn（ISO/IEC 7812-1）是银行卡号的通用校验算法：
//	从右往左每两位一组，偶数位翻倍（超过 9 则减 9），
//	所有位求和后能被 10 整除即为合法卡号。
//
//	它是纯数学恒等校验——随机 13-19 位数字通过的概率约 1/10，
//	比身份证校验位（1/11）略高，但配合「必须独立成串」的边界规则，
//	误伤率可以接受。误伤一个普通长数字串的代价，
//	远小于漏掉一张真实银行卡的代价。
func luhnCheck(num string) bool {
	if len(num) < 13 {
		return false
	}

	sum := 0
	double := false

	// 从右往左遍历。
	for i := len(num) - 1; i >= 0; i-- {
		c := num[i]
		if c < '0' || c > '9' {
			return false
		}
		d := int(c - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}

// sanitizeEmail 对文本中的邮箱执行脱敏。
//
// 参数说明：
//   - text: [string] 原始文本
//
// 返回说明：
//   - string: 脱敏后的文本
//   - int: 命中的邮箱数量
//
// 说明：
//
//	邮箱的边界规则比数字串简单：前后不能紧贴「邮箱合法字符」，
//	否则会切掉长邮箱的一部分。合法字符集为
//	字母、数字与 . _ % + -。
func sanitizeEmail(text string) (string, int) {
	matches := emailPattern.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return text, 0
	}

	hits := 0
	// 从后往前替换，避免前一次替换改变后续命中的下标。
	for i := len(matches) - 1; i >= 0; i-- {
		start, end := matches[i][0], matches[i][1]
		// 边界检查：前后紧贴邮箱合法字符说明切早了。
		if start > 0 && isEmailChar(text[start-1]) {
			continue
		}
		if end < len(text) && isEmailChar(text[end]) {
			continue
		}
		text = text[:start] + MaskEmail + text[end:]
		hits++
	}
	return text, hits
}

// containsPhoneShape 判断数字串内部是否含手机号形状。
//
// 参数说明：
//   - num: [string] 纯数字字符串
//
// 返回说明：
//   - bool: true 表示内部含 1[3-9] 开头的 11 位手机号形状
//
// 说明：
//
//	为什么卡号规则要排除这类数字串：
//
//	  13-19 位的连续数字串在真实业务里绝大多数不是卡号，
//	  而是订单号、流水号、拼接 ID。这类串常常「碰巧」内嵌
//	  一个 11 位手机号形状的片段。
//
//	  若把整串当卡号脱敏，虽然没泄露 PII（更安全），
//	  但会把手写的日志对照、ID 溯源全变成「[卡号已脱敏]」，
//	  失去可追溯性——这是脱敏过度，属于另一种事故。
//
//	代价：极少数真卡号若恰好内含手机号形状会漏检。
//	概率极低（需要 11 位手机号在 13-19 位串内按位对齐），
//	且这类数字串通常还有其他形态的兜底防护。
func containsPhoneShape(num string) bool {
	return phonePattern.MatchString(num)
}

// sanitizeBankCard 对文本中的银行卡号执行脱敏。
//
// 参数说明：
//   - text: [string] 原始文本
//
// 返回说明：
//   - string: 脱敏后的文本
//   - int: 命中的卡号数量
//
// 说明：
//
//	与手机号不同，银行卡号的「数字边界」要求更严：
//	前后不能紧贴任何数字（含空格分隔的连续数字段），
//	否则很可能是更长数字串的一部分。
//
//	另外还要过 Luhn 校验——纯正则会误伤订单号等长数字串。
func sanitizeBankCard(text string) (string, int) {
	matches := bankCardPattern.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return text, 0
	}

	hits := 0
	for i := len(matches) - 1; i >= 0; i-- {
		start, end := matches[i][0], matches[i][1]
		if !digitBoundaryOK(text, start, end) {
			continue
		}
		// Luhn 校验：纯数字串过不了校验就不是卡号，保持原样。
		if !luhnCheck(text[start:end]) {
			continue
		}
		// 内含手机号形状的数字串更可能是订单/流水号而非卡号，跳过。
		if containsPhoneShape(text[start:end]) {
			continue
		}
		text = text[:start] + MaskBankCard + text[end:]
		hits++
	}
	return text, hits
}

// sanitizeAPIKey 对文本中的 API Key 执行脱敏。
//
// 参数说明：
//   - text: [string] 原始文本
//
// 返回说明：
//   - string: 脱敏后的文本
//   - int: 命中的密钥数量
//
// 说明：
//
//	API Key 的边界规则最严格：前后不能紧贴「标识符字符」
//	（字母数字与 _ -），否则切出来的可能只是长串的一部分。
//
//	注意：密钥里的分隔符（- _）本身属于标识符字符，
//	所以 sk-eatc-xxx 这种带连字符的形式能完整匹配。
func sanitizeAPIKey(text string) (string, int) {
	matches := apiKeyPattern.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return text, 0
	}

	hits := 0
	for i := len(matches) - 1; i >= 0; i-- {
		start, end := matches[i][0], matches[i][1]
		if start > 0 && isIdentifierChar(text[start-1]) {
			continue
		}
		if end < len(text) && isIdentifierChar(text[end]) {
			continue
		}
		text = text[:start] + MaskAPIKey + text[end:]
		hits++
	}
	return text, hits
}

// isEmailChar 判断字节是否为邮箱合法字符。
//
// 参数说明：
//   - b: [byte] 待判断字节
//
// 返回说明：
//   - bool: 是否为邮箱合法字符
func isEmailChar(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z':
		return true
	case b >= 'A' && b <= 'Z':
		return true
	case b >= '0' && b <= '9':
		return true
	case b == '.' || b == '_' || b == '%' || b == '+' || b == '-':
		return true
	default:
		return false
	}
}

// isIdentifierChar 判断字节是否为标识符字符。
//
// 参数说明：
//   - b: [byte] 待判断字节
//
// 返回说明：
//   - bool: 是否为标识符字符（字母数字与 _ -）
func isIdentifierChar(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z':
		return true
	case b >= 'A' && b <= 'Z':
		return true
	case b >= '0' && b <= '9':
		return true
	case b == '_' || b == '-':
		return true
	default:
		return false
	}
}

// detectPIIKind 判断一段文本里主要包含哪类 PII（供检测报告使用）。
//
// 参数说明：
//   - text: [string] 待检测文本
//
// 返回说明：
//   - string: PII 类别标识，空串表示未检出
//
// 说明：
//
//	用于「命中即报告」的粗粒度归类，不参与脱敏决策。
func detectPIIKind(text string) string {
	kinds := []string{}
	if emailPattern.MatchString(text) {
		kinds = append(kinds, "email")
	}
	if apiKeyPattern.MatchString(text) {
		kinds = append(kinds, "api_key")
	}
	for _, m := range bankCardPattern.FindAllString(text, -1) {
		if luhnCheck(m) {
			kinds = append(kinds, "bank_card")
			break
		}
	}
	return strings.Join(kinds, ",")
}
