package store

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/guardrails"
	"github.com/jackc/pgx/v5"
)

// 对账差异类型常量。
const (
	// DiffTypeLocalMissing 表示本地缺失：上游账单有该条记录，
	// 但本地账本（usage_records / cost_records）查不到对应数据。
	DiffTypeLocalMissing = "local_missing"
	// DiffTypeUpstreamMissing 表示上游缺失：本地账本有该条记录，
	// 但上游账单里没有对应条目（可能被上游漏计或多计）。
	DiffTypeUpstreamMissing = "upstream_missing"
	// DiffTypeTokenMismatch 表示 Token 数差异：两侧都有该条记录，但 Token 数不一致。
	DiffTypeTokenMismatch = "token_mismatch"
	// DiffTypeAmountMismatch 表示金额差异：两侧都有该条记录，但金额不一致。
	DiffTypeAmountMismatch = "amount_mismatch"
)

// 上游账单条目所在周期的对账口径常量。
const (
	// reconciliationAlignByRequest 是按请求号对齐的粒度。
	//
	// 说明：
	//
	//	上游账单条目携带 request_id 时用它做对齐键，
	//	可以把差异精确定位到单次调用。
	reconciliationAlignByRequest = "request"
	// reconciliationAlignByModelDay 是按「模型 + 自然日」对齐的粒度。
	//
	// 说明：
	//
	//	上游账单只给到模型粒度（没有 request_id）时用它做对齐键，
	//	差异定位到「模型 + 日期」这一级。
	reconciliationAlignByModelDay = "model_day"
)

// ErrBillParse 表示上游账单文件解析失败。
//
// 说明：
//
//	这是调用方的数据问题（账单格式不对），
//	上层据此返回 422 而不是 500。
var ErrBillParse = errors.New("上游账单解析失败")

// UpstreamBillEntry 是上游账单文件里的一行。
//
// 说明：
//
//	金额统一用「分」为单位的整数存储（AmountFen），
//	不用浮点数，避免金额出现精度误差。
type UpstreamBillEntry struct {
	// ModelSlug 是账单上的模型标识。
	ModelSlug string
	// RequestID 是账单上的请求标识，可能为空。
	//
	// 说明：
	//
	//	有值时可以精确定位到单次调用，是最理想的差异定位依据。
	RequestID string
	// OccurredAt 是该条记录的计费时刻。
	OccurredAt time.Time
	// InputTokens 是输入 Token 数。
	InputTokens int64
	// OutputTokens 是输出 Token 数。
	OutputTokens int64
	// TotalTokens 是总 Token 数。
	TotalTokens int64
	// AmountFen 是账单金额，单位「分」。
	AmountFen int64
	// Currency 是币种。
	Currency string
}

// ReconciliationPeriod 是对账周期的一行。
type ReconciliationPeriod struct {
	// ID 是周期主键。
	ID int64 `json:"id"`
	// TenantID 是租户 ID，0 表示平台级作用域。
	TenantID int64 `json:"tenant_id"`
	// PeriodStart 是周期起始时间（含）。
	PeriodStart time.Time `json:"period_start"`
	// PeriodEnd 是周期结束时间（不含）。
	PeriodEnd time.Time `json:"period_end"`
	// Status 是周期状态：pending / running / completed / failed。
	Status string `json:"status"`
	// TriggerType 是触发方式：manual / scheduled / api。
	TriggerType string `json:"trigger_type"`
	// SourceName 是账单来源标识。
	SourceName string `json:"source_name"`
	// Currency 是结算币种。
	Currency string `json:"currency"`
	// UpstreamCount 是上游账单条目数。
	UpstreamCount int `json:"upstream_count"`
	// UpstreamUnparsed 是上游账单中无法解析的行数。
	UpstreamUnparsed int `json:"upstream_unparsed"`
	// LocalCount 是本地账本参与比对的记录数。
	LocalCount int `json:"local_count"`
	// TokenDiff 是上游减本地的 Token 差额。
	TokenDiff int64 `json:"token_diff"`
	// AmountDiffFen 是上游减本地的金额差额，单位「分」。
	AmountDiffFen int64 `json:"amount_diff_fen"`
	// DiffCount 是差异明细条数。
	DiffCount int `json:"diff_count"`
	// LastError 是最后一次错误描述。
	LastError string `json:"last_error"`
	// CreatedAt 是创建时间。
	CreatedAt time.Time `json:"created_at"`
	// CompletedAt 是完成时间。
	CompletedAt *time.Time `json:"completed_at"`
}

// ReconciliationSnapshot 是周期快照的一行（按模型汇总的两侧对比）。
type ReconciliationSnapshot struct {
	// ModelSlug 是模型标识。
	ModelSlug string `json:"model_slug"`
	// LocalCount 是本地账本记录数。
	LocalCount int `json:"local_count"`
	// LocalTokens 是本地账本 Token 总量。
	LocalTokens int64 `json:"local_tokens"`
	// LocalAmountFen 是本地账本金额合计，单位「分」。
	LocalAmountFen int64 `json:"local_amount_fen"`
	// UpstreamCount 是上游账单条目数。
	UpstreamCount int `json:"upstream_count"`
	// UpstreamTokens 是上游账单 Token 总量。
	UpstreamTokens int64 `json:"upstream_tokens"`
	// UpstreamAmountFen 是上游账单金额合计，单位「分」。
	UpstreamAmountFen int64 `json:"upstream_amount_fen"`
	// TokenDiff 是上游减本地的 Token 差额。
	TokenDiff int64 `json:"token_diff"`
	// AmountDiffFen 是上游减本地的金额差额，单位「分」。
	AmountDiffFen int64 `json:"amount_diff_fen"`
	// Currency 是币种。
	Currency string `json:"currency"`
}

// ReconciliationDiff 是差异明细的一行。
type ReconciliationDiff struct {
	// ID 是差异明细主键。
	ID int64 `json:"id"`
	// DiffType 是差异类型。
	DiffType string `json:"diff_type"`
	// ModelSlug 是差异涉及的模型。
	ModelSlug string `json:"model_slug"`
	// RequestID 是可定位到的请求号，可能为空。
	RequestID string `json:"request_id"`
	// UsageID 是可定位到的本地用量记录 ID，0 表示没有对应记录。
	UsageID int64 `json:"usage_id"`
	// LocalTokens 是本地侧 Token 数。
	LocalTokens int64 `json:"local_tokens"`
	// LocalAmountFen 是本地侧金额，单位「分」。
	LocalAmountFen int64 `json:"local_amount_fen"`
	// UpstreamTokens 是上游侧 Token 数。
	UpstreamTokens int64 `json:"upstream_tokens"`
	// UpstreamAmountFen 是上游侧金额，单位「分」。
	UpstreamAmountFen int64 `json:"upstream_amount_fen"`
	// TokenDiff 是上游减本地的 Token 差额。
	TokenDiff int64 `json:"token_diff"`
	// AmountDiffFen 是上游减本地的金额差额，单位「分」。
	AmountDiffFen int64 `json:"amount_diff_fen"`
	// Currency 是币种。
	Currency string `json:"currency"`
	// Detail 是人类可读的差异说明。
	Detail string `json:"detail"`
	// alignKey 是对齐键，用于在同类型差异内唯一定位一条。
	//
	// 说明：
	//
	//	请求级对齐时是「模型|请求号」，模型日级对齐时是「模型|日期」。
	//	与数据库唯一约束 (period_id, diff_type, align_key) 对应，
	//	不导出：仅落库使用，不参与 JSON 序列化。
	alignKey string
}

// ReconciliationDetail 是对账周期详情。
type ReconciliationDetail struct {
	// Period 是周期基本信息。
	Period ReconciliationPeriod `json:"period"`
	// Snapshots 是按模型汇总的快照列表。
	Snapshots []ReconciliationSnapshot `json:"snapshots"`
	// DiffStats 是按差异类型统计的条数。
	DiffStats map[string]int `json:"diff_stats"`
}

// DiffPage 是差异明细分页结果。
type DiffPage struct {
	// Items 是当前页的差异明细。
	Items []ReconciliationDiff `json:"items"`
	// Total 是差异明细总条数。
	Total int `json:"total"`
	// Page 是当前页码，从 1 开始。
	Page int `json:"page"`
	// PageSize 是每页条数。
	PageSize int `json:"page_size"`
}

// ImportBillRequest 是导入上游账单并触发对账的入参。
type ImportBillRequest struct {
	// TenantID 是租户 ID，0 表示平台级作用域。
	TenantID int64
	// PeriodStart 是对账周期起始时间（含）。
	PeriodStart time.Time
	// PeriodEnd 是对账周期结束时间（不含）。
	PeriodEnd time.Time
	// SourceName 是账单来源标识。
	SourceName string
	// TriggerType 是触发方式：manual / scheduled / api。
	TriggerType string
	// Currency 是结算币种，缺省 CNY。
	Currency string
	// Content 是账单文件原始内容。
	Content []byte
	// Format 是账单格式：csv / json，缺省按内容自动识别。
	Format string
}

// ImportBillResult 是导入并对账的结果。
type ImportBillResult struct {
	// PeriodID 是对账周期 ID。
	PeriodID int64 `json:"period_id"`
	// ParsedCount 是成功解析的账单条目数。
	ParsedCount int `json:"parsed_count"`
	// UnparsedCount 是无法解析的账单行数。
	UnparsedCount int `json:"unparsed_count"`
	// UnparsedDetails 是无法解析行的说明。
	UnparsedDetails []string `json:"unparsed_details"`
	// DiffCount 是差异明细条数。
	DiffCount int `json:"diff_count"`
	// TokenDiff 是上游减本地的 Token 差额。
	TokenDiff int64 `json:"token_diff"`
	// AmountDiffFen 是上游减本地的金额差额，单位「分」。
	AmountDiffFen int64 `json:"amount_diff_fen"`
}

// 账单解析用的列名别名。
//
// 说明：
//
//	不同厂商的账单列名不统一，这里按「常见列名」做别名映射，
//	让同一套解析器能吃下 CSV 与 JSON 两种形态。
var (
	// billModelKeys 是模型标识的候选列名。
	billModelKeys = []string{"model", "model_slug", "model_name", "模型"}
	// billRequestIDKeys 是请求号的候选列名。
	billRequestIDKeys = []string{"request_id", "requestid", "rid", "请求号"}
	// billTimeKeys 是时间戳的候选列名。
	billTimeKeys = []string{"timestamp", "occurred_at", "time", "created_at", "时间"}
	// billInputTokenKeys 是输入 Token 数的候选列名。
	billInputTokenKeys = []string{"input_tokens", "prompt_tokens", "input", "输入token"}
	// billOutputTokenKeys 是输出 Token 数的候选列名。
	billOutputTokenKeys = []string{"output_tokens", "completion_tokens", "output", "输出token"}
	// billTotalTokenKeys 是总 Token 数的候选列名。
	billTotalTokenKeys = []string{"total_tokens", "tokens", "token_count", "总token"}
	// billAmountKeys 是金额的候选列名。
	billAmountKeys = []string{"amount", "cost", "cost_amount", "amount_fen", "金额"}
	// billCurrencyKeys 是币种的候选列名。
	billCurrencyKeys = []string{"currency", "币种"}
)

// ParseUpstreamBill 解析上游账单文件。
//
// 参数说明：
//   - content: [[]byte] 账单文件原始内容
//   - format: [string] 格式，csv / json；为空时按内容自动识别
//
// 返回说明：
//   - [[]UpstreamBillEntry] 解析出的账单条目
//   - [int] 无法解析的行数
//   - [[]string] 无法解析行的说明
//   - [error] 解析失败时的错误（ErrBillParse）
//
// 异常情况：
//   - 文件为空：返回错误，不允许把空账单当成「零账单」。
//   - 某行缺少模型标识、时间戳、金额：记为无法解析，不塞默认值。
//   - 所有行都无法解析：返回错误，避免生成一份全是假的对账结果。
func ParseUpstreamBill(
	content []byte,
	format string,
) ([]UpstreamBillEntry, int, []string, error) {
	if len(strings.TrimSpace(string(content))) == 0 {
		return nil, 0, nil, fmt.Errorf("%w: 账单内容为空", ErrBillParse)
	}

	switch strings.ToLower(strings.TrimSpace(format)) {
	case "csv":
		return parseUpstreamBillCSV(content)
	case "json":
		return parseUpstreamBillJSON(content)
	case "":
		// 自动识别：以 [ 或 { 开头视为 JSON，其余视为 CSV。
		trimmed := strings.TrimSpace(string(content))
		if strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{") {
			return parseUpstreamBillJSON(content)
		}
		return parseUpstreamBillCSV(content)
	default:
		return nil, 0, nil, fmt.Errorf("%w: 不支持的账单格式 %q", ErrBillParse, format)
	}
}

// parseUpstreamBillCSV 解析 CSV 格式账单。
//
// 参数说明：
//   - content: [[]byte] 账单文件原始内容
//
// 返回说明：
//   - [[]UpstreamBillEntry] 解析出的账单条目
//   - [int] 无法解析的行数
//   - [[]string] 无法解析行的说明
//   - [error] 解析失败时的错误
func parseUpstreamBillCSV(
	content []byte,
) ([]UpstreamBillEntry, int, []string, error) {
	reader := csv.NewReader(strings.NewReader(string(content)))
	// 允许字段数不一致的行，由下面逐行校验拦截真正的坏数据。
	reader.FieldsPerRecord = -1
	reader.TrimLeadingSpace = true

	records, err := reader.ReadAll()
	if err != nil {
		return nil, 0, nil, fmt.Errorf("%w: CSV 读取失败: %v", ErrBillParse, err)
	}
	if len(records) == 0 {
		return nil, 0, nil, fmt.Errorf("%w: CSV 账单没有数据行", ErrBillParse)
	}

	header := records[0]
	entries := make([]UpstreamBillEntry, 0, len(records)-1)
	unparsed := make([]string, 0)
	for i, row := range records[1:] {
		lineNo := i + 2
		entry, perr := parseBillRecord(header, row)
		if perr != nil {
			// NOTE: 解析错误可能回显原始行内容（含 PII），
			// 落 API 响应与 last_error 前必须脱敏（P2-3）。
			unparsed = append(unparsed,
				sanitizeUnparsedDetail(fmt.Sprintf("第 %d 行: %v", lineNo, perr)))
			continue
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return nil, len(unparsed), unparsed, fmt.Errorf(
			"%w: CSV 账单没有任何可解析的数据行", ErrBillParse)
	}
	return entries, len(unparsed), unparsed, nil
}

// parseUpstreamBillJSON 解析 JSON 格式账单。
//
// 参数说明：
//   - content: [[]byte] 账单文件原始内容
//
// 返回说明：
//   - [[]UpstreamBillEntry] 解析出的账单条目
//   - [int] 无法解析的行数
//   - [[]string] 无法解析行的说明
//   - [error] 解析失败时的错误
func parseUpstreamBillJSON(
	content []byte,
) ([]UpstreamBillEntry, int, []string, error) {
	// 说明：先按通用结构探出数组元素，
	// 这样每行的列名既可以来自数组头，也可以来自 JSON 对象的键。
	var raw []map[string]any
	if err := json.Unmarshal(content, &raw); err != nil {
		// 退回到 {"entries": [...]} 的包装形态。
		var wrapped struct {
			Entries []map[string]any `json:"entries"`
		}
		if werr := json.Unmarshal(content, &wrapped); werr != nil {
			return nil, 0, nil, fmt.Errorf(
				"%w: JSON 解析失败: %v", ErrBillParse, err)
		}
		raw = wrapped.Entries
	}
	if len(raw) == 0 {
		return nil, 0, nil, fmt.Errorf(
			"%w: JSON 账单没有任何数据行", ErrBillParse)
	}

	// 用所有行的键并集当表头，缺列的行走「无法解析」分支。
	header := make([]string, 0, 16)
	seen := make(map[string]bool, 16)
	for _, row := range raw {
		for key := range row {
			if !seen[key] {
				seen[key] = true
				header = append(header, key)
			}
		}
	}

	entries := make([]UpstreamBillEntry, 0, len(raw))
	unparsed := make([]string, 0)
	for i, row := range raw {
		lineNo := i + 1
		values := make([]string, len(header))
		for j, key := range header {
			values[j] = jsonValueToString(row[key])
		}
		entry, perr := parseBillRecord(header, values)
		if perr != nil {
			// NOTE: 同 CSV 分支——错误信息可能回显原始行内容，先脱敏。
			unparsed = append(unparsed,
				sanitizeUnparsedDetail(fmt.Sprintf("第 %d 行: %v", lineNo, perr)))
			continue
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return nil, len(unparsed), unparsed, fmt.Errorf(
			"%w: JSON 账单没有任何可解析的数据行", ErrBillParse)
	}
	return entries, len(unparsed), unparsed, nil
}

// sanitizeUnparsedDetail 对无法解析行的描述执行 PII 脱敏（P2-3）。
//
// 参数说明：
//   - detail: [string] 原始描述文本
//
// 返回说明：
//   - string: 脱敏后的文本
//
// 说明：
//
//	账单行可能包含业务方附带的自由文本（如备注列里的客户信息），
//	解析失败时错误信息会回显原始值，最终进入 ImportBillResult
//	（API 响应）与 reconciliation_periods.last_error（数据库）。
func sanitizeUnparsedDetail(detail string) string {
	clean, _ := guardrails.SanitizeText(detail)
	return clean
}

// jsonValueToString 把 JSON 值转成文本。
//
// 参数说明：
//   - v: [any] JSON 值
//
// 返回说明：
//   - [string] 文本形式；nil 返回空串
func jsonValueToString(v any) string {
	switch typed := v.(type) {
	case nil:
		return ""
	case string:
		return typed
	case bool:
		return strconv.FormatBool(typed)
	case float64:
		// 说明：JSON 数字先用 strconv 保留原始精度，
		// 金额字段会在 parseBillRecord 里按「分」解析。
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case json.Number:
		return typed.String()
	default:
		return fmt.Sprintf("%v", typed)
	}
}

// parseBillRecord 解析单行账单记录。
//
// 参数说明：
//   - header: []string 表头列名
//   - row: []string 该行的值
//
// 返回说明：
//   - [UpstreamBillEntry] 解析结果
//   - [error] 字段缺失或格式非法时的错误
//
// 说明：
//
//	必需的字段：模型标识、时间戳、金额。
//	Token 数若账单未提供则记 0，并在 detail 里说明——
//	但绝不用「猜出来的默认值」冒充真实值。
func parseBillRecord(
	header []string,
	row []string,
) (UpstreamBillEntry, error) {
	pick := func(keys []string) (string, bool) {
		for _, key := range keys {
			for i, col := range header {
				if strings.EqualFold(strings.TrimSpace(col), key) {
					if i < len(row) {
						return strings.TrimSpace(row[i]), true
					}
					return "", true
				}
			}
		}
		return "", false
	}

	var entry UpstreamBillEntry

	model, ok := pick(billModelKeys)
	if !ok || model == "" {
		return entry, errors.New("缺少模型标识")
	}
	entry.ModelSlug = model

	if raw, ok := pick(billTimeKeys); ok && raw != "" {
		ts, err := parseBillTime(raw)
		if err != nil {
			return entry, fmt.Errorf("时间戳 %q 无法解析: %w", raw, err)
		}
		entry.OccurredAt = ts
	} else {
		return entry, errors.New("缺少时间戳")
	}

	// 金额：必填。缺失或非法都不能当成 0。
	amountRaw, ok := pick(billAmountKeys)
	if !ok || amountRaw == "" {
		return entry, errors.New("缺少金额")
	}
	amount, err := parseBillAmountFen(amountRaw)
	if err != nil {
		return entry, fmt.Errorf("金额 %q 无法解析: %w", amountRaw, err)
	}
	entry.AmountFen = amount

	// Token 数：可缺省，缺省记 0。
	if raw, ok := pick(billInputTokenKeys); ok && raw != "" {
		n, err := parseBillInt64(raw)
		if err != nil {
			return entry, fmt.Errorf("输入 Token %q 无法解析: %w", raw, err)
		}
		entry.InputTokens = n
	}
	if raw, ok := pick(billOutputTokenKeys); ok && raw != "" {
		n, err := parseBillInt64(raw)
		if err != nil {
			return entry, fmt.Errorf("输出 Token %q 无法解析: %w", raw, err)
		}
		entry.OutputTokens = n
	}
	if raw, ok := pick(billTotalTokenKeys); ok && raw != "" {
		n, err := parseBillInt64(raw)
		if err != nil {
			return entry, fmt.Errorf("总 Token %q 无法解析: %w", raw, err)
		}
		entry.TotalTokens = n
	} else {
		// 说明：账单没给总 Token 时用输入 + 输出补齐，
		// 这是恒等推导而不是编造数值。
		entry.TotalTokens = entry.InputTokens + entry.OutputTokens
	}

	if raw, ok := pick(billRequestIDKeys); ok {
		entry.RequestID = raw
	}
	if raw, ok := pick(billCurrencyKeys); ok && raw != "" {
		entry.Currency = raw
	} else {
		entry.Currency = "CNY"
	}
	return entry, nil
}

// parseBillTime 解析账单里的时间戳。
//
// 参数说明：
//   - raw: [string] 时间文本
//
// 返回说明：
//   - [time.Time] 解析结果（UTC）
//   - [error] 格式非法时的错误
func parseBillTime(raw string) (time.Time, error) {
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if ts, err := time.Parse(layout, raw); err == nil {
			return ts.UTC(), nil
		}
	}
	return time.Time{}, errors.New("不支持的时间格式")
}

// parseBillAmountFen 解析账单金额并换算成「分」。
//
// 参数说明：
//   - raw: [string] 金额文本
//
// 返回说明：
//   - [int64] 金额，单位「分」
//   - [error] 格式非法时的错误
//
// 说明：
//
//	账单金额按「分」处理：1234 表示 12.34 元。
//	如果账单带 ¥ / $ 之类符号会被直接拒绝，
//	避免把币种单位搞错后当成真实金额。
func parseBillAmountFen(raw string) (int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errors.New("金额为空")
	}
	// 说明：拒绝带货币符号的金额。
	//	单位不明确时宁可报错，也不猜。
	for _, bad := range []string{"¥", "$", "€", "£", "￥", "元", "USD", "CNY"} {
		if strings.Contains(trimmed, bad) {
			return 0, fmt.Errorf("金额包含货币符号或单位 %q，请统一换算为「分」", bad)
		}
	}
	// 说明：允许 1 位小数（角），不接受 2 位及以上，避免「元/分」混用。
	dot := strings.Index(trimmed, ".")
	if dot >= 0 {
		frac := trimmed[dot+1:]
		if len(frac) > 1 {
			return 0, errors.New("金额最多保留 1 位小数（单位「分」）")
		}
	}
	value, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return 0, errors.New("金额不是合法整数")
	}
	if value < 0 {
		return 0, errors.New("金额不能为负数")
	}
	return value, nil
}

// parseBillInt64 解析账单里的整数。
//
// 参数说明：
//   - raw: [string] 整数文本
//
// 返回说明：
//   - [int64] 解析结果
//   - [error] 格式非法时的错误
func parseBillInt64(raw string) (int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errors.New("数值为空")
	}
	value, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return 0, errors.New("不是合法整数")
	}
	if value < 0 {
		return 0, errors.New("数值不能为负数")
	}
	return value, nil
}

// localBillRecord 是本地账本侧参与比对的聚合记录。
type localBillRecord struct {
	// requestID 是请求号。
	requestID string
	// modelSlug 是模型标识。
	modelSlug string
	// day 是自然日（UTC）。
	day string
	// tokens 是 Token 总量。
	tokens int64
	// amountFen 是金额合计，单位「分」。
	amountFen int64
	// usageID 是可用于定位的用量记录 ID。
	usageID int64
}

// ImportBillAndReconcile 导入上游账单并执行对账。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - req: [*ImportBillRequest] 导入请求
//
// 返回说明：
//   - [*ImportBillResult] 对账结果
//   - [error] 执行失败时的错误
//
// 说明：
//
//	两侧数据来源严格分离：
//	  - 上游侧：本次导入的外部账单文件（真实外部数据）
//	  - 本地侧：usage_records / cost_records 的真实聚合结果
//	不允许拿本地账本自己跟自己对账来制造差异。
func (d *DB) ImportBillAndReconcile(
	ctx context.Context,
	req *ImportBillRequest,
) (*ImportBillResult, error) {
	if req == nil {
		return nil, errors.New("导入请求为空")
	}
	if !req.PeriodStart.IsZero() && !req.PeriodEnd.IsZero() &&
		!req.PeriodEnd.After(req.PeriodStart) {
		return nil, errors.New("对账周期结束时间必须晚于起始时间")
	}

	// 第一步：解析外部账单文件（解析失败直接返回，不落任何数据）。
	entries, unparsedCount, unparsedDetails, err :=
		ParseUpstreamBill(req.Content, req.Format)
	if err != nil {
		return nil, err
	}

	currency := strings.TrimSpace(req.Currency)
	if currency == "" {
		currency = "CNY"
	}
	triggerType := strings.TrimSpace(req.TriggerType)
	if triggerType == "" {
		triggerType = "manual"
	}
	if triggerType != "manual" && triggerType != "scheduled" &&
		triggerType != "api" {
		return nil, fmt.Errorf("不支持的触发方式 %q", triggerType)
	}

	// 第二步：读取本地账本真实数据（来自 usage_records / cost_records）。
	localRecords, err := d.queryLocalBillRecords(ctx, req.TenantID,
		req.PeriodStart, req.PeriodEnd)
	if err != nil {
		return nil, err
	}

	// 第三步：两侧对齐比对，产出差异明细与周期快照。
	diffs, snapshots := reconcileBill(entries, localRecords, currency)

	// 第四步：在一个事务里落库，保证「周期 + 账单条目 + 快照 + 差异」一致。
	periodID, err := d.persistReconciliation(ctx, req, currency, triggerType,
		entries, snapshots, diffs, unparsedCount, unparsedDetails,
		localRecords)
	if err != nil {
		return nil, err
	}

	tokenDiff, amountDiff := int64(0), int64(0)
	for _, snap := range snapshots {
		tokenDiff += snap.TokenDiff
		amountDiff += snap.AmountDiffFen
	}
	return &ImportBillResult{
		PeriodID:        periodID,
		ParsedCount:     len(entries),
		UnparsedCount:   unparsedCount,
		UnparsedDetails: unparsedDetails,
		DiffCount:       len(diffs),
		TokenDiff:       tokenDiff,
		AmountDiffFen:   amountDiff,
	}, nil
}

// queryLocalBillRecords 查询本地账本侧参与比对的聚合记录。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示平台级（不限租户）
//   - periodStart: [time.Time] 周期起始
//   - periodEnd: [time.Time] 周期结束
//
// 返回说明：
//   - [[]localBillRecord] 聚合记录列表
//   - [error] 执行失败时的错误
//
// 说明：
//
//	Token 数取自 usage_records（单次模型调用的真实用量），
//	金额取自 cost_records（已核算的成本），按用量记录 ID 关联。
//	只统计 measurement_type = 'ACTUAL' 或 'ESTIMATED' 的真实用量，
//	UNKNOWN（无法计量）的记录不参与金额比对。
func (d *DB) queryLocalBillRecords(
	ctx context.Context,
	tenantID int64,
	periodStart, periodEnd time.Time,
) ([]localBillRecord, error) {
	const q = `
SELECT u.request_id,
       u.model_slug,
       to_char(u.occurred_at, 'YYYY-MM-DD') AS day,
       SUM(u.input_tokens + u.output_tokens) AS tokens,
       COALESCE(SUM(c.cost_amount), 0) AS amount,
       MIN(u.id) AS usage_id
FROM usage_records u
LEFT JOIN cost_records c ON c.usage_id = u.id
WHERE ($1 = 0 OR u.tenant_id = $1)
  AND ($2::timestamptz IS NULL OR u.occurred_at >= $2)
  AND ($3::timestamptz IS NULL OR u.occurred_at < $3)
  AND u.measurement_type IN ('ACTUAL', 'ESTIMATED')
GROUP BY u.request_id, u.model_slug, day
ORDER BY u.request_id, u.model_slug`

	rows, err := d.pool.Query(ctx, q, tenantID,
		nullTime(periodStart), nullTime(periodEnd))
	if err != nil {
		return nil, fmt.Errorf("查询本地账本用量失败: %w", err)
	}
	defer rows.Close()

	out := make([]localBillRecord, 0, 64)
	for rows.Next() {
		var rec localBillRecord
		var amount float64
		if err := rows.Scan(&rec.requestID, &rec.modelSlug, &rec.day,
			&rec.tokens, &amount, &rec.usageID); err != nil {
			return nil, fmt.Errorf("扫描本地账本用量失败: %w", err)
		}
		rec.amountFen = fenFromNumeric(amount)
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历本地账本用量失败: %w", err)
	}
	return out, nil
}

// reconcileBill 执行两侧对齐与比对。
//
// 参数说明：
//   - entries: []UpstreamBillEntry 上游账单条目
//   - localRecords: []localBillRecord 本地账本聚合记录
//   - currency: [string] 结算币种
//
// 返回说明：
//   - [[]ReconciliationDiff] 差异明细
//   - [[]ReconciliationSnapshot] 周期快照
//
// 对齐算法（IMPORTANT：保证同一笔差异只记一次）：
//
//	第一步，按「模型 + 请求号」在每个「模型 + 自然日」桶内做贪心配对：
//	  - 配对成功 → 逐条比对 Token 与金额，数值不一致才记差异，
//	    差异精确落到 request_id 与 usage_id；
//	  - 配对不上 → 两侧条目进入「残差」。
//	第二步，对残差做日级总量比对：
//	  - 残差两侧完全相等 → 该日无差异（常见于两侧请求号不同源、
//	    但金额与 Token 一致的情况）；
//	  - 残差只有上游有 → 判「本地缺失」，有条目请求号的逐条列出，
//	    无请求号的合并成一条日级差异；
//	  - 残差只有本地有 → 判「上游缺失」，规则同上；
//	  - 残差两侧都有且不等 → 记日级 token_mismatch / amount_mismatch。
//
// 说明：
//
//	本地 request_id 由网关生成，上游账单 request_id 由供应商生成，
//	两者并不同源。因此「请求号配不上」不等于「有差异」，
//	必须以日级总量为准绳，否则每笔都会被误判成缺失，
//	凭空造出双倍差异。
func reconcileBill(
	entries []UpstreamBillEntry,
	localRecords []localBillRecord,
	currency string,
) ([]ReconciliationDiff, []ReconciliationSnapshot) {
	// dayBucket 聚合同一个「模型 + 自然日」下的两侧数据。
	type dayBucket struct {
		model           string
		day             string
		localRecords    []localBillRecord
		upstreamEntries []UpstreamBillEntry
	}

	// buckets 以「模型 + 自然日」为键，是比对的主单位。
	buckets := make(map[string]*dayBucket, 8)
	// bucketOrder 记录桶的首次出现顺序，保证输出稳定可复现。
	var bucketOrder []string

	// getBucket 取（或新建）某个模型日桶。
	getBucket := func(model, day string) *dayBucket {
		key := model + "\x00" + day
		bucket, ok := buckets[key]
		if !ok {
			bucket = &dayBucket{model: model, day: day}
			buckets[key] = bucket
			bucketOrder = append(bucketOrder, key)
		}
		return bucket
	}

	// NOTE: 本地记录本身已按 (request_id, model, 日期) 聚合，
	// 直接按其日期归桶即可。
	for _, rec := range localRecords {
		bucket := getBucket(rec.modelSlug, rec.day)
		bucket.localRecords = append(bucket.localRecords, rec)
	}
	for _, entry := range entries {
		day := entry.OccurredAt.UTC().Format("2006-01-02")
		bucket := getBucket(entry.ModelSlug, day)
		bucket.upstreamEntries = append(bucket.upstreamEntries, entry)
	}

	diffs := make([]ReconciliationDiff, 0, 32)

	for _, key := range bucketOrder {
		bucket := buckets[key]
		model, day := bucket.model, bucket.day

		// ---------- 第一步：请求号配对 ----------
		//
		// localByRequest 把本地记录按请求号索引，便于 O(1) 查表。
		localByRequest := make(map[string]localBillRecord, len(bucket.localRecords))
		for _, rec := range bucket.localRecords {
			if rec.requestID == "" {
				continue
			}
			localByRequest[rec.requestID] = rec
		}
		// matchedLocal 标记已被配对的本地记录。
		matchedLocal := make(map[string]bool, len(bucket.localRecords))
		// residualUpstream 保存未配对的上游条目。
		residualUpstream := make([]UpstreamBillEntry, 0, len(bucket.upstreamEntries))

		for _, entry := range bucket.upstreamEntries {
			if entry.RequestID != "" {
				if rec, ok := localByRequest[entry.RequestID]; ok {
					// 配对成功：逐条精确比对。
					matchedLocal[entry.RequestID] = true
					appendValueDiffs(&diffs, DiffTypeTokenMismatch, DiffTypeAmountMismatch,
						model, entry.RequestID, rec.usageID, rec.tokens, rec.amountFen,
						entry.TotalTokens, entry.AmountFen, currency,
						"请求号", alignKeyOf(model+"\x00"+entry.RequestID))
					continue
				}
			}
			residualUpstream = append(residualUpstream, entry)
		}

		// residualLocal 保存未配对的本地记录。
		residualLocal := make([]localBillRecord, 0, len(bucket.localRecords))
		for _, rec := range bucket.localRecords {
			if rec.requestID != "" && matchedLocal[rec.requestID] {
				continue
			}
			residualLocal = append(residualLocal, rec)
		}

		// ---------- 第二步：残差日级比对 ----------
		var upTokens, upAmount int64
		for _, entry := range residualUpstream {
			upTokens += entry.TotalTokens
			upAmount += entry.AmountFen
		}
		var loTokens, loAmount int64
		for _, rec := range residualLocal {
			loTokens += rec.tokens
			loAmount += rec.amountFen
		}

		upEmpty := upTokens == 0 && upAmount == 0
		loEmpty := loTokens == 0 && loAmount == 0

		switch {
		case upEmpty && loEmpty:
			// 残差两侧都空 → 该日完全对齐，无差异。

		case upTokens == loTokens && upAmount == loAmount:
			// 残差两侧总量一致 → 无差异。
			//
			// NOTE: 这是两侧请求号不同源时的正常情形，
			// 金额与 Token 对得上就说明账务一致。

		case loEmpty:
			// 只有上游有 → 本地缺失。
			//
			// IMPORTANT: 有请求号的逐条列出（便于定位到具体调用），
			// 无请求号的合并成一条日级差异，避免同一笔被重复记账。
			var noIDTokens, noIDAmount int64
			for _, entry := range residualUpstream {
				if entry.RequestID == "" {
					noIDTokens += entry.TotalTokens
					noIDAmount += entry.AmountFen
					continue
				}
				diffs = append(diffs, ReconciliationDiff{
					DiffType:          DiffTypeLocalMissing,
					ModelSlug:         model,
					RequestID:         entry.RequestID,
					LocalTokens:       0,
					LocalAmountFen:    0,
					UpstreamTokens:    entry.TotalTokens,
					UpstreamAmountFen: entry.AmountFen,
					TokenDiff:         entry.TotalTokens,
					AmountDiffFen:     entry.AmountFen,
					Currency:          currency,
					Detail: fmt.Sprintf(
						"上游账单存在请求 %s 的计费记录（%d Token / %d 分），本地账本未找到对应用量记录",
						entry.RequestID, entry.TotalTokens, entry.AmountFen),
					alignKey: alignKeyOf(model + "\x00" + entry.RequestID),
				})
			}
			if noIDTokens != 0 || noIDAmount != 0 {
				diffs = append(diffs, ReconciliationDiff{
					DiffType:          DiffTypeLocalMissing,
					ModelSlug:         model,
					LocalTokens:       0,
					LocalAmountFen:    0,
					UpstreamTokens:    noIDTokens,
					UpstreamAmountFen: noIDAmount,
					TokenDiff:         noIDTokens,
					AmountDiffFen:     noIDAmount,
					Currency:          currency,
					Detail: fmt.Sprintf(
						"上游账单存在模型 %s 在 %s 的计费记录（%d Token / %d 分），本地账本未找到对应用量记录",
						model, day, noIDTokens, noIDAmount),
					alignKey: alignKeyOf(model + "\x00" + day),
				})
			}

		case upEmpty:
			// 只有本地有 → 上游缺失。
			var noIDTokens, noIDAmount int64
			for _, rec := range residualLocal {
				if rec.requestID == "" {
					noIDTokens += rec.tokens
					noIDAmount += rec.amountFen
					continue
				}
				diffs = append(diffs, ReconciliationDiff{
					DiffType:          DiffTypeUpstreamMissing,
					ModelSlug:         model,
					RequestID:         rec.requestID,
					UsageID:           rec.usageID,
					LocalTokens:       rec.tokens,
					LocalAmountFen:    rec.amountFen,
					UpstreamTokens:    0,
					UpstreamAmountFen: 0,
					TokenDiff:         -rec.tokens,
					AmountDiffFen:     -rec.amountFen,
					Currency:          currency,
					Detail: fmt.Sprintf(
						"本地账本存在请求 %s 的用量记录（%d Token / %d 分），上游账单未找到对应计费条目",
						rec.requestID, rec.tokens, rec.amountFen),
					alignKey: alignKeyOf(model + "\x00" + rec.requestID),
				})
			}
			if noIDTokens != 0 || noIDAmount != 0 {
				diffs = append(diffs, ReconciliationDiff{
					DiffType:          DiffTypeUpstreamMissing,
					ModelSlug:         model,
					LocalTokens:       noIDTokens,
					LocalAmountFen:    noIDAmount,
					UpstreamTokens:    0,
					UpstreamAmountFen: 0,
					TokenDiff:         -noIDTokens,
					AmountDiffFen:     -noIDAmount,
					Currency:          currency,
					Detail: fmt.Sprintf(
						"本地账本存在模型 %s 在 %s 的用量记录（%d Token / %d 分），上游账单未找到对应计费条目",
						model, day, noIDTokens, noIDAmount),
					alignKey: alignKeyOf(model + "\x00" + day),
				})
			}

		default:
			// 残差两侧都有且不等 → 记日级数值差异。
			appendValueDiffs(&diffs, DiffTypeTokenMismatch, DiffTypeAmountMismatch,
				model, "", 0, loTokens, loAmount, upTokens, upAmount,
				currency, "模型日", alignKeyOf(model+"\x00"+day))
		}
	}

	// 按模型汇总两侧数据，写周期快照（独立于差异明细计算）。
	snapshots := buildReconciliationSnapshots(entries, localRecords, currency)
	return diffs, snapshots
}

// appendValueDiffs 比对两侧数值并追加差异明细。
//
// 参数说明：
//   - diffs: *[]ReconciliationDiff 差异明细切片
//   - tokenType: [string] Token 差异类型
//   - amountType: [string] 金额差异类型
//   - modelSlug: [string] 模型标识
//   - requestID: [string] 请求号
//   - usageID: [int64] 本地用量记录 ID
//   - localTokens: [int64] 本地 Token
//   - localAmountFen: [int64] 本地金额（分）
//   - upstreamTokens: [int64] 上游 Token
//   - upstreamAmountFen: [int64] 上游金额（分）
//   - currency: [string] 币种
//   - alignLabel: [string] 对齐粒度描述
//   - alignKey: [string] 对齐键，与数据库唯一约束
//     (period_id, diff_type, align_key) 对应
//
// 说明：
//
//	Token 与金额是两个独立维度，分别比对、分别出差异，
//	这样报表上能直接看出「量对不上」还是「价对不上」。
func appendValueDiffs(
	diffs *[]ReconciliationDiff,
	tokenType, amountType string,
	modelSlug, requestID string,
	usageID int64,
	localTokens int64,
	localAmountFen int64,
	upstreamTokens int64,
	upstreamAmountFen int64,
	currency, alignLabel, alignKey string,
) {
	if localTokens != upstreamTokens {
		*diffs = append(*diffs, ReconciliationDiff{
			DiffType:          tokenType,
			ModelSlug:         modelSlug,
			RequestID:         requestID,
			UsageID:           usageID,
			LocalTokens:       localTokens,
			LocalAmountFen:    localAmountFen,
			UpstreamTokens:    upstreamTokens,
			UpstreamAmountFen: upstreamAmountFen,
			TokenDiff:         upstreamTokens - localTokens,
			AmountDiffFen:     upstreamAmountFen - localAmountFen,
			Currency:          currency,
			Detail: fmt.Sprintf(
				"%s对齐下 Token 数不一致：上游 %d，本地 %d，差额 %d",
				alignLabel, upstreamTokens, localTokens,
				upstreamTokens-localTokens),
			alignKey: alignKey,
		})
	}
	if localAmountFen != upstreamAmountFen {
		*diffs = append(*diffs, ReconciliationDiff{
			DiffType:          amountType,
			ModelSlug:         modelSlug,
			RequestID:         requestID,
			UsageID:           usageID,
			LocalTokens:       localTokens,
			LocalAmountFen:    localAmountFen,
			UpstreamTokens:    upstreamTokens,
			UpstreamAmountFen: upstreamAmountFen,
			TokenDiff:         upstreamTokens - localTokens,
			AmountDiffFen:     upstreamAmountFen - localAmountFen,
			Currency:          currency,
			Detail: fmt.Sprintf(
				"%s对齐下金额不一致：上游 %d 分，本地 %d 分，差额 %d 分",
				alignLabel, upstreamAmountFen, localAmountFen,
				upstreamAmountFen-localAmountFen),
			alignKey: alignKey,
		})
	}
}

// buildReconciliationSnapshots 按模型汇总两侧数据生成周期快照。
//
// 参数说明：
//   - entries: []UpstreamBillEntry 上游账单条目
//   - localRecords: []localBillRecord 本地账本聚合记录
//   - currency: [string] 币种
//
// 返回说明：
//   - [[]ReconciliationSnapshot] 快照列表（按模型排序）
func buildReconciliationSnapshots(
	entries []UpstreamBillEntry,
	localRecords []localBillRecord,
	currency string,
) []ReconciliationSnapshot {
	type agg struct {
		count     int
		tokens    int64
		amountFen int64
	}
	localAgg := make(map[string]*agg)
	for _, rec := range localRecords {
		bucket, ok := localAgg[rec.modelSlug]
		if !ok {
			bucket = &agg{}
			localAgg[rec.modelSlug] = bucket
		}
		bucket.count++
		bucket.tokens += rec.tokens
		bucket.amountFen += rec.amountFen
	}
	upstreamAgg := make(map[string]*agg)
	for _, entry := range entries {
		bucket, ok := upstreamAgg[entry.ModelSlug]
		if !ok {
			bucket = &agg{}
			upstreamAgg[entry.ModelSlug] = bucket
		}
		bucket.count++
		bucket.tokens += entry.TotalTokens
		bucket.amountFen += entry.AmountFen
	}

	models := make(map[string]bool, len(localAgg)+len(upstreamAgg))
	for model := range localAgg {
		models[model] = true
	}
	for model := range upstreamAgg {
		models[model] = true
	}

	out := make([]ReconciliationSnapshot, 0, len(models))
	for model := range models {
		local := localAgg[model]
		upstream := upstreamAgg[model]
		snap := ReconciliationSnapshot{ModelSlug: model, Currency: currency}
		if local != nil {
			snap.LocalCount = local.count
			snap.LocalTokens = local.tokens
			snap.LocalAmountFen = local.amountFen
		}
		if upstream != nil {
			snap.UpstreamCount = upstream.count
			snap.UpstreamTokens = upstream.tokens
			snap.UpstreamAmountFen = upstream.amountFen
		}
		snap.TokenDiff = snap.UpstreamTokens - snap.LocalTokens
		snap.AmountDiffFen = snap.UpstreamAmountFen - snap.LocalAmountFen
		out = append(out, snap)
	}
	sortSnapshotsByModel(out)
	return out
}

// sortSnapshotsByModel 按模型标识排序快照。
//
// 参数说明：
//   - snapshots: []ReconciliationSnapshot 快照列表
func sortSnapshotsByModel(snapshots []ReconciliationSnapshot) {
	// 说明：用简单的插入排序，列表长度是模型数（几十以内），够用。
	for i := 1; i < len(snapshots); i++ {
		current := snapshots[i]
		j := i - 1
		for j >= 0 && snapshots[j].ModelSlug > current.ModelSlug {
			snapshots[j+1] = snapshots[j]
			j--
		}
		snapshots[j+1] = current
	}
}

// splitAlignKey 拆开对齐键。
//
// 参数说明：
//   - key: [string] 对齐键，格式为「模型\x00标识」
//
// 返回说明：
//   - [string] 模型标识
//   - [string] 标识（请求号或日期）
func splitAlignKey(key string) (string, string) {
	parts := strings.SplitN(key, "\x00", 2)
	if len(parts) != 2 {
		return key, ""
	}
	return parts[0], parts[1]
}

// alignKeyOf 把内部对齐键转换成可读的落库形式。
//
// 参数说明：
//   - key: [string] 内部对齐键，格式为「模型\x00标识」
//
// 返回说明：
//   - [string] 落库对齐键，格式为「模型|标识」
//
// 说明：
//
//	与数据库唯一约束 (period_id, diff_type, align_key) 对应，
//	分隔符用「|」便于人工排查数据库里的差异记录。
func alignKeyOf(key string) string {
	return strings.Replace(key, "\x00", "|", 1)
}

// fenFromNumeric 把数据库里的 NUMERIC 金额换算成「分」。
//
// 参数说明：
//   - value: [float64] 数据库读出的数值
//
// 返回说明：
//   - [int64] 金额，单位「分」
//
// 说明：
//
//	数据库列是 NUMERIC(18,4)，本身已是精确十进制；
//	这里读成 float64 只是 pgx 的传输方式，
//	换算时四舍五入回整数分，避免把 0.1 元存成 0.09 元。
func fenFromNumeric(value float64) int64 {
	if value == 0 {
		return 0
	}
	return int64(value*100 + signHalf(value))
}

// signHalf 返回数值的符号，用于四舍五入时保证负数也远离零。
//
// 参数说明：
//   - value: [float64] 数值
//
// 返回说明：
//   - [float64] 0.5 或 -0.5
func signHalf(value float64) float64 {
	if value < 0 {
		return -0.5
	}
	return 0.5
}

// fenToNumeric 把「分」换算成数据库可写的十进制字符串。
//
// 参数说明：
//   - fen: [int64] 金额，单位「分」
//
// 返回说明：
//   - [string] 十进制文本（元为单位）
func fenToNumeric(fen int64) string {
	sign := ""
	if fen < 0 {
		sign = "-"
		fen = -fen
	}
	return fmt.Sprintf("%s%d.%02d", sign, fen/100, fen%100)
}

// billRowHash 计算账单条目的稳定摘要。
//
// 参数说明：
//   - entry: [UpstreamBillEntry] 账单条目
//
// 返回说明：
//   - [string] 摘要字符串
//
// 说明：
//
//	用于「同一账单重复导入不产生重复行」的唯一键。
func billRowHash(entry UpstreamBillEntry) string {
	hasher := fnv.New64a()
	_, _ = hasher.Write([]byte(entry.ModelSlug))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte(entry.RequestID))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte(entry.OccurredAt.UTC().Format(time.RFC3339Nano)))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte(strconv.FormatInt(entry.TotalTokens, 10)))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte(strconv.FormatInt(entry.AmountFen, 10)))
	return strconv.FormatUint(hasher.Sum64(), 16)
}

// persistReconciliation 落库对账结果。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - req: [*ImportBillRequest] 导入请求
//   - currency: [string] 币种
//   - triggerType: [string] 触发方式
//   - entries: []UpstreamBillEntry 上游账单条目
//   - snapshots: []ReconciliationSnapshot 周期快照
//   - diffs: []ReconciliationDiff 差异明细
//   - unparsedCount: [int] 无法解析行数
//   - unparsedDetails: []string 无法解析行说明
//   - localRecords: []localBillRecord 本地账本聚合记录
//
// 返回说明：
//   - [int64] 对账周期 ID
//   - [error] 执行失败时的错误
func (d *DB) persistReconciliation(
	ctx context.Context,
	req *ImportBillRequest,
	currency, triggerType string,
	entries []UpstreamBillEntry,
	snapshots []ReconciliationSnapshot,
	diffs []ReconciliationDiff,
	unparsedCount int,
	unparsedDetails []string,
	localRecords []localBillRecord,
) (int64, error) {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("开启对账事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 说明：tenant_id 用 COALESCE 折叠成 0（平台级），
	// 与唯一索引 idx_reconciliation_periods_uniq 的口径保持一致。
	const upsertPeriod = `
INSERT INTO reconciliation_periods (
    tenant_id, period_start, period_end, status, trigger_type,
    source_name, currency, upstream_count, upstream_unparsed, local_count,
    token_diff, amount_diff, diff_count, last_error, created_at, updated_at
) VALUES (
    NULLIF($1, 0), $2, $3, 'completed', $4,
    $5, $6, $7, $8, $9,
    $10, $11::numeric, $12, $13, now(), now()
)
ON CONFLICT ((COALESCE(tenant_id, 0)), period_start, period_end) DO UPDATE SET
    status         = 'completed',
    trigger_type   = EXCLUDED.trigger_type,
    source_name    = EXCLUDED.source_name,
    currency       = EXCLUDED.currency,
    upstream_count = EXCLUDED.upstream_count,
    upstream_unparsed = EXCLUDED.upstream_unparsed,
    local_count    = EXCLUDED.local_count,
    token_diff     = EXCLUDED.token_diff,
    amount_diff    = EXCLUDED.amount_diff,
    diff_count     = EXCLUDED.diff_count,
    last_error     = EXCLUDED.last_error,
    updated_at     = now(),
    completed_at   = now()
RETURNING id`

	tokenDiff, amountDiff := int64(0), int64(0)
	for _, snap := range snapshots {
		tokenDiff += snap.TokenDiff
		amountDiff += snap.AmountDiffFen
	}
	lastError := ""
	if len(unparsedDetails) > 0 {
		lastError = strings.Join(unparsedDetails, "; ")
	}

	var periodID int64
	if err := tx.QueryRow(ctx, upsertPeriod,
		req.TenantID, req.PeriodStart, req.PeriodEnd, triggerType,
		req.SourceName, currency, len(entries), unparsedCount,
		len(localRecords), tokenDiff, fenToNumeric(amountDiff),
		len(diffs), lastError,
	).Scan(&periodID); err != nil {
		return 0, wrapWriteError(err, "写入对账周期失败")
	}

	// 说明：重复导入同一账单时先清掉上一轮的条目与明细，
	// 保证「一次导入对应一套数据」，不会出现新旧混杂。
	const clearEntries = `DELETE FROM upstream_bill_entries WHERE period_id = $1`
	const clearSnapshots = `DELETE FROM reconciliation_snapshots WHERE period_id = $1`
	const clearDiffs = `DELETE FROM reconciliation_diffs WHERE period_id = $1`
	for _, stmt := range []string{clearEntries, clearSnapshots, clearDiffs} {
		if _, err := tx.Exec(ctx, stmt, periodID); err != nil {
			return 0, fmt.Errorf("清理对账历史数据失败: %w", err)
		}
	}

	const insertEntry = `
INSERT INTO upstream_bill_entries (
    period_id, tenant_id, model_slug, request_id, occurred_at,
    input_tokens, output_tokens, total_tokens, amount, currency, row_hash
) VALUES ($1, NULLIF($2, 0), $3, $4, $5, $6, $7, $8, $9::numeric, $10, $11)
ON CONFLICT (period_id, row_hash) DO UPDATE SET
    model_slug    = EXCLUDED.model_slug,
    request_id    = EXCLUDED.request_id,
    occurred_at   = EXCLUDED.occurred_at,
    input_tokens  = EXCLUDED.input_tokens,
    output_tokens = EXCLUDED.output_tokens,
    total_tokens  = EXCLUDED.total_tokens,
    amount        = EXCLUDED.amount,
    currency      = EXCLUDED.currency`
	for _, entry := range entries {
		if _, err := tx.Exec(ctx, insertEntry,
			periodID, req.TenantID, entry.ModelSlug, entry.RequestID,
			entry.OccurredAt, entry.InputTokens, entry.OutputTokens,
			entry.TotalTokens, fenToNumeric(entry.AmountFen), entry.Currency,
			billRowHash(entry),
		); err != nil {
			return 0, wrapWriteError(err, "写入上游账单条目失败")
		}
	}

	const insertSnapshot = `
INSERT INTO reconciliation_snapshots (
    period_id, tenant_id, model_slug,
    local_count, local_tokens, local_amount,
    upstream_count, upstream_tokens, upstream_amount,
    token_diff, amount_diff, currency
) VALUES ($1, NULLIF($2, 0), $3, $4, $5, $6::numeric, $7, $8, $9::numeric,
          $10, $11::numeric, $12)
ON CONFLICT (period_id, model_slug) DO UPDATE SET
    local_count    = EXCLUDED.local_count,
    local_tokens   = EXCLUDED.local_tokens,
    local_amount   = EXCLUDED.local_amount,
    upstream_count = EXCLUDED.upstream_count,
    upstream_tokens = EXCLUDED.upstream_tokens,
    upstream_amount = EXCLUDED.upstream_amount,
    token_diff     = EXCLUDED.token_diff,
    amount_diff    = EXCLUDED.amount_diff,
    currency       = EXCLUDED.currency,
    updated_at     = now()`
	for _, snap := range snapshots {
		if _, err := tx.Exec(ctx, insertSnapshot,
			periodID, req.TenantID, snap.ModelSlug,
			snap.LocalCount, snap.LocalTokens, fenToNumeric(snap.LocalAmountFen),
			snap.UpstreamCount, snap.UpstreamTokens,
			fenToNumeric(snap.UpstreamAmountFen),
			snap.TokenDiff, fenToNumeric(snap.AmountDiffFen), snap.Currency,
		); err != nil {
			return 0, wrapWriteError(err, "写入对账快照失败")
		}
	}

	const insertDiff = `
INSERT INTO reconciliation_diffs (
    period_id, tenant_id, diff_type, align_key, model_slug, request_id,
    usage_id, local_tokens, local_amount, upstream_tokens, upstream_amount,
    token_diff, amount_diff, currency, detail
) VALUES ($1, NULLIF($2, 0), $3, $4, $5, $6, $7, $8::numeric, $9,
          $10::numeric, $11, $12::numeric, $13, $14, $15)
ON CONFLICT (period_id, diff_type, align_key)
DO UPDATE SET
    model_slug      = EXCLUDED.model_slug,
    request_id      = EXCLUDED.request_id,
    usage_id        = EXCLUDED.usage_id,
    local_tokens    = EXCLUDED.local_tokens,
    local_amount    = EXCLUDED.local_amount,
    upstream_tokens = EXCLUDED.upstream_tokens,
    upstream_amount = EXCLUDED.upstream_amount,
    token_diff      = EXCLUDED.token_diff,
    amount_diff     = EXCLUDED.amount_diff,
    currency        = EXCLUDED.currency,
    detail          = EXCLUDED.detail`
	for _, diff := range diffs {
		if _, err := tx.Exec(ctx, insertDiff,
			periodID, req.TenantID, diff.DiffType, diff.alignKey,
			diff.ModelSlug, diff.RequestID, diff.UsageID,
			diff.LocalTokens, fenToNumeric(diff.LocalAmountFen),
			diff.UpstreamTokens, fenToNumeric(diff.UpstreamAmountFen),
			diff.TokenDiff, fenToNumeric(diff.AmountDiffFen),
			diff.Currency, diff.Detail,
		); err != nil {
			return 0, wrapWriteError(err, "写入对账差异明细失败")
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("提交对账事务失败: %w", err)
	}
	return periodID, nil
}

// ListReconciliationPeriods 列出对账周期。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示不限（含平台级周期）
//   - limit: [int] 返回行数上限
//
// 返回说明：
//   - [[]ReconciliationPeriod] 周期列表
//   - [error] 执行失败时的错误
func (d *DB) ListReconciliationPeriods(
	ctx context.Context,
	tenantID int64,
	limit int,
) ([]ReconciliationPeriod, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	const q = `
SELECT id, COALESCE(tenant_id, 0), period_start, period_end, status,
       trigger_type, source_name, currency, upstream_count, upstream_unparsed,
       local_count, token_diff, amount_diff, diff_count, last_error,
       created_at, completed_at
FROM reconciliation_periods
WHERE ($1 = 0 OR tenant_id = $1)
ORDER BY period_start DESC, id DESC
LIMIT $2`

	rows, err := d.pool.Query(ctx, q, tenantID, limit)
	if err != nil {
		return nil, fmt.Errorf("查询对账周期失败: %w", err)
	}
	defer rows.Close()

	out := make([]ReconciliationPeriod, 0, limit)
	for rows.Next() {
		var p ReconciliationPeriod
		var amountDiff float64
		if err := rows.Scan(&p.ID, &p.TenantID, &p.PeriodStart, &p.PeriodEnd,
			&p.Status, &p.TriggerType, &p.SourceName, &p.Currency,
			&p.UpstreamCount, &p.UpstreamUnparsed, &p.LocalCount,
			&p.TokenDiff, &amountDiff, &p.DiffCount, &p.LastError,
			&p.CreatedAt, &p.CompletedAt); err != nil {
			return nil, fmt.Errorf("扫描对账周期失败: %w", err)
		}
		p.AmountDiffFen = fenFromNumeric(amountDiff)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历对账周期失败: %w", err)
	}
	return out, nil
}

// GetReconciliationPeriod 读取对账周期详情。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - periodID: [int64] 对账周期 ID
//   - tenantID: [int64] 租户 ID，0 表示不限
//
// 返回说明：
//   - [*ReconciliationDetail] 周期详情（含快照与差异统计）
//   - [error] 不存在返回 ErrNotFound
func (d *DB) GetReconciliationPeriod(
	ctx context.Context,
	periodID, tenantID int64,
) (*ReconciliationDetail, error) {
	const q = `
SELECT id, COALESCE(tenant_id, 0), period_start, period_end, status,
       trigger_type, source_name, currency, upstream_count, upstream_unparsed,
       local_count, token_diff, amount_diff, diff_count, last_error,
       created_at, completed_at
FROM reconciliation_periods
WHERE id = $1 AND ($2 = 0 OR tenant_id = $2)`

	var p ReconciliationPeriod
	var amountDiff float64
	err := d.pool.QueryRow(ctx, q, periodID, tenantID).Scan(
		&p.ID, &p.TenantID, &p.PeriodStart, &p.PeriodEnd, &p.Status,
		&p.TriggerType, &p.SourceName, &p.Currency, &p.UpstreamCount,
		&p.UpstreamUnparsed, &p.LocalCount, &p.TokenDiff, &amountDiff,
		&p.DiffCount, &p.LastError, &p.CreatedAt, &p.CompletedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("查询对账周期详情失败: %w", err)
	}
	p.AmountDiffFen = fenFromNumeric(amountDiff)

	detail := &ReconciliationDetail{
		Period:    p,
		Snapshots: make([]ReconciliationSnapshot, 0, 8),
		DiffStats: map[string]int{
			DiffTypeLocalMissing:    0,
			DiffTypeUpstreamMissing: 0,
			DiffTypeTokenMismatch:   0,
			DiffTypeAmountMismatch:  0,
		},
	}

	const snapQuery = `
SELECT model_slug, local_count, local_tokens, local_amount,
       upstream_count, upstream_tokens, upstream_amount,
       token_diff, amount_diff, currency
FROM reconciliation_snapshots
WHERE period_id = $1
ORDER BY model_slug`
	snapRows, err := d.pool.Query(ctx, snapQuery, periodID)
	if err != nil {
		return nil, fmt.Errorf("查询对账快照失败: %w", err)
	}
	defer snapRows.Close()
	for snapRows.Next() {
		var snap ReconciliationSnapshot
		var localAmount, upstreamAmount, amountDiffFen float64
		if err := snapRows.Scan(&snap.ModelSlug, &snap.LocalCount,
			&snap.LocalTokens, &localAmount, &snap.UpstreamCount,
			&snap.UpstreamTokens, &upstreamAmount, &snap.TokenDiff,
			&amountDiffFen, &snap.Currency); err != nil {
			return nil, fmt.Errorf("扫描对账快照失败: %w", err)
		}
		snap.LocalAmountFen = fenFromNumeric(localAmount)
		snap.UpstreamAmountFen = fenFromNumeric(upstreamAmount)
		snap.AmountDiffFen = fenFromNumeric(amountDiffFen)
		detail.Snapshots = append(detail.Snapshots, snap)
	}
	if err := snapRows.Err(); err != nil {
		return nil, fmt.Errorf("遍历对账快照失败: %w", err)
	}

	const statQuery = `
SELECT diff_type, count(*)
FROM reconciliation_diffs
WHERE period_id = $1
GROUP BY diff_type`
	statRows, err := d.pool.Query(ctx, statQuery, periodID)
	if err != nil {
		return nil, fmt.Errorf("查询对账差异统计失败: %w", err)
	}
	defer statRows.Close()
	for statRows.Next() {
		var diffType string
		var count int
		if err := statRows.Scan(&diffType, &count); err != nil {
			return nil, fmt.Errorf("扫描对账差异统计失败: %w", err)
		}
		detail.DiffStats[diffType] = count
	}
	if err := statRows.Err(); err != nil {
		return nil, fmt.Errorf("遍历对账差异统计失败: %w", err)
	}
	return detail, nil
}

// ListReconciliationDiffs 分页查询对账差异明细。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - periodID: [int64] 对账周期 ID
//   - tenantID: [int64] 租户 ID，0 表示不限
//   - diffType: [string] 差异类型，空表示不限
//   - modelSlug: [string] 模型标识，空表示不限
//   - page: [int] 页码，从 1 开始
//   - pageSize: [int] 每页条数
//
// 返回说明：
//   - [*DiffPage] 分页结果
//   - [error] 执行失败时的错误
func (d *DB) ListReconciliationDiffs(
	ctx context.Context,
	periodID, tenantID int64,
	diffType, modelSlug string,
	page, pageSize int,
) (*DiffPage, error) {
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 || pageSize > 200 {
		pageSize = 20
	}
	offset := (page - 1) * pageSize

	const countQuery = `
SELECT count(*)
FROM reconciliation_diffs
WHERE period_id = $1
  AND ($2 = 0 OR tenant_id = $2)
  AND ($3 = '' OR diff_type = $3)
  AND ($4 = '' OR model_slug = $4)`

	var total int
	if err := d.pool.QueryRow(ctx, countQuery, periodID, tenantID,
		diffType, modelSlug).Scan(&total); err != nil {
		return nil, fmt.Errorf("统计对账差异条数失败: %w", err)
	}

	const listQuery = `
SELECT id, diff_type, model_slug, request_id, usage_id,
       local_tokens, local_amount, upstream_tokens, upstream_amount,
       token_diff, amount_diff, currency, detail
FROM reconciliation_diffs
WHERE period_id = $1
  AND ($2 = 0 OR tenant_id = $2)
  AND ($3 = '' OR diff_type = $3)
  AND ($4 = '' OR model_slug = $4)
ORDER BY id
LIMIT $5 OFFSET $6`

	rows, err := d.pool.Query(ctx, listQuery, periodID, tenantID,
		diffType, modelSlug, pageSize, offset)
	if err != nil {
		return nil, fmt.Errorf("查询对账差异明细失败: %w", err)
	}
	defer rows.Close()

	out := &DiffPage{
		Items:    make([]ReconciliationDiff, 0, pageSize),
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	}
	for rows.Next() {
		var diff ReconciliationDiff
		var localAmount, upstreamAmount, amountDiff float64
		if err := rows.Scan(&diff.ID, &diff.DiffType, &diff.ModelSlug,
			&diff.RequestID, &diff.UsageID, &diff.LocalTokens, &localAmount,
			&diff.UpstreamTokens, &upstreamAmount, &diff.TokenDiff,
			&amountDiff, &diff.Currency, &diff.Detail); err != nil {
			return nil, fmt.Errorf("扫描对账差异明细失败: %w", err)
		}
		diff.LocalAmountFen = fenFromNumeric(localAmount)
		diff.UpstreamAmountFen = fenFromNumeric(upstreamAmount)
		diff.AmountDiffFen = fenFromNumeric(amountDiff)
		out.Items = append(out.Items, diff)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历对账差异明细失败: %w", err)
	}
	return out, nil
}
