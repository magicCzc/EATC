// Package guardrails 实现平台侧 PII 脱敏护栏（P2-3）。
//
// 职责边界（与用户确认的方案一致）：
//
//	只处理【平台侧存储面】：网关日志、遥测兜底文件（spool）、
//	控制面对账 unparsed 细节等——这些地方出现 PII 的典型场景是
//	「错误信息回显了用户请求原文」（如上游把请求里的手机号拼进
//	错误消息）。护栏保护的是平台存储，不是改变业务语义。
//
//	【不】改动模型调用链路：业务方发给模型的原文、模型返回的
//	响应原文保持原样——护栏绝不触碰业务数据。
//
// 生活化比喻：平台侧日志像公司的「前台登记簿」——访客（请求）说的话
// （请求内容）我们不打断，但登记簿上涉及隐私的证件号要打码后再归档。
//
// 实现要点：Go 的 regexp 是 RE2 引擎，【不支持环视断言】
// （(?=...) / (?!...) / (?<=...) / (?<!...)），
// 所以「前后不能是数字」这类边界条件不能用正则表达，
// 改为正则找形状 + 手工检查命中位置前后字符的数字边界。
package guardrails

import (
	"regexp"
	"strconv"
	"strings"
)

// PII 掩码占位符。
const (
	// MaskPhone 是手机号脱敏后的占位形式。
	MaskPhone = "[手机号已脱敏]"
	// MaskIDCard 是身份证号脱敏后的占位形式。
	MaskIDCard = "[证件号已脱敏]"
)

// PII 形状正则。
//
// NOTE: 正则只负责「找到长得像 PII 的片段」，不含边界断言——
// Go RE2 引擎不支持环视，边界在 SanitizeText 里手工检查。
var (
	// phonePattern 匹配手机号形状：1 开头、第二位 3-9、共 11 位数字。
	phonePattern = regexp.MustCompile(`1[3-9]\d{9}`)
	// idCardPattern 匹配 18 位身份证形状：
	// 6 位行政区划码（1 开头非零）+ 世纪年份（19xx/20xx）
	// + 合法月日 + 3 位顺序码 + 校验位（数字或 X/x）。
	//
	// 说明：必须包含行政区划码——否则正则从年份开始只会匹配到
	// 后 12 位（生日期+顺序码+校验位），既漏掉前 6 位 PII，
	// 又会让手工边界检查误判（片段紧贴前置数字）。
	idCardPattern = regexp.MustCompile(`[1-9]\d{5}(?:19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[\dXx]`)
)

// isDigit 判断字节是否为 ASCII 数字。
func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// digitBoundaryOK 检查命中片段的数字边界是否成立。
//
// 参数说明：
//   - text: [string] 完整文本
//   - start, end: [int] 命中片段在 text 中的下标区间 [start, end)
//
// 返回说明：
//   - bool: true 表示片段前后都不是数字（是独立的数字串）
//
// 说明：
//   前后任一侧紧贴数字，就说明该片段只是更长数字串的一部分
//   （如 12 位订单号里嵌着的 11 位手机号形状），不应脱敏，
//   否则会把订单号打出个洞，反而破坏数据。
func digitBoundaryOK(text string, start, end int) bool {
	if start > 0 && isDigit(text[start-1]) {
		return false
	}
	if end < len(text) && isDigit(text[end]) {
		return false
	}
	return true
}

// SanitizeText 对文本执行 PII 脱敏。
//
// 参数说明：
//   - text: [string] 原始文本
//
// 返回说明：
//   - string: 脱敏后的文本
//   - int: 命中的 PII 片段数（0 表示原文干净）
//
// 使用示例：
//
//	clean, hits := guardrails.SanitizeText("联系 13812345678")
//	// clean == "联系 [手机号已脱敏]"，hits == 1
//
// 说明：
//
//	处理顺序（顺序很关键，不可随意调整）：
//	  1. API Key —— 必须最先。密钥里含长串数字与字母，
//	     若先跑卡号/手机号规则，密钥会被切碎成碎片，
//	     碎片反而更容易被误判为别的 PII，且掩码后长度变化
//	     会让剩余部分变成新的「疑似密钥」，造成重复脱敏。
//	  2. 邮箱 —— 其次。邮箱的 @ 与域名分隔符不会与数字规则冲突，
//	     但邮箱本地部分可能含长数字串，先脱敏邮箱可避免误切。
//	  3. 身份证 —— 带校验位验证，形状最特殊。
//	  4. 银行卡 —— 需要 Luhn 校验，前置步骤已排除数字干扰。
//	  5. 手机号 —— 形状最宽松，放最后兜底。
//
//	每一步都重新扫描一遍：掩码是中文占位符，不含数字，
//	不会引入新的数字边界问题，但会改变下标，所以从后往前替换。
func SanitizeText(text string) (string, int) {
	if text == "" {
		return text, 0
	}
	hits := 0

	// 第一步：API Key。含字母与数字，先处理可避免被数字规则切碎。
	text, n := sanitizeAPIKey(text)
	hits += n

	// 第二步：邮箱。
	text, n = sanitizeEmail(text)
	hits += n

	// 第三步：身份证。从后往前替换，避免前一次替换改变后续命中的下标。
	matches := idCardPattern.FindAllStringIndex(text, -1)
	for i := len(matches) - 1; i >= 0; i-- {
		start, end := matches[i][0], matches[i][1]
		// 数字边界检查：紧贴数字的片段是更长数字串的一部分，跳过。
		if !digitBoundaryOK(text, start, end) {
			continue
		}
		// 校验位验证：GB 11643-1999 不通过说明只是长得像，保持原样。
		if !isValidIDCard(text[start:end]) {
			continue
		}
		text = text[:start] + MaskIDCard + text[end:]
		hits++
	}

	// 第四步：银行卡。需要 Luhn 校验，避免误伤普通长数字串。
	text, n = sanitizeBankCard(text)
	hits += n

	// 第五步：手机号。身份证已替换成中文掩码（不含数字），
	// 不会产生新的手机号形状，因此这里重新扫描一遍即可。
	matches = phonePattern.FindAllStringIndex(text, -1)
	for i := len(matches) - 1; i >= 0; i-- {
		start, end := matches[i][0], matches[i][1]
		if !digitBoundaryOK(text, start, end) {
			continue
		}
		text = text[:start] + MaskPhone + text[end:]
		hits++
	}
	return text, hits
}

// isValidIDCard 校验 18 位身份证校验位（GB 11643-1999 加权算法）。
//
// 参数说明：
//   - id: [string] 18 位身份证号
//
// 返回说明：
//   - bool: true 表示校验位正确
//
// 说明：
//   加权因子 [7,9,10,5,8,4,2,1,6,3,7,9,10,5,8,4,2]，
//   加权和对 11 取模映射到校验位 "10X98765432"。
//   这是纯数学恒等校验，不会误伤合法号码。
func isValidIDCard(id string) bool {
	if len(id) != 18 {
		return false
	}
	// GB 11643-1999 权威加权因子表。
	weights := [17]int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2}
	checkMap := "10X98765432"

	sum := 0
	for i := 0; i < 17; i++ {
		d, err := strconv.Atoi(string(id[i]))
		if err != nil {
			return false
		}
		sum += d * weights[i]
	}
	return strings.ToUpper(string(id[17])) == string(checkMap[sum%11])
}
