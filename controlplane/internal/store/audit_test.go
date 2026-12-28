package store

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"
)

// TestNormalizeAuditDetail 验证审计详情规整为合法 JSON。
//
// 说明：
//
//	detail 列是 jsonb 类型，纯文本直接写入会报
//	"invalid input syntax for type json"。
//	这个坑真实发生过（价格接口写 "version=1" 时审计写入失败），
//	因此固化成测试。
func TestNormalizeAuditDetail(t *testing.T) {
	cases := []struct {
		// name 是用例名称。
		name string
		// input 是输入文本。
		input string
		// want 是期望的 JSON 文本。
		want string
	}{
		{"空串转为空对象", "", "{}"},
		{"空白转为空对象", "   ", "{}"},
		{"合法对象原样保留", `{"a":1}`, `{"a":1}`},
		{"合法数组原样保留", `[1,2]`, `[1,2]`},
		{"纯文本包装为字符串", "version=1", `"version=1"`},
		{"含引号的文本也能包装", `key="value"`, `"key=\"value\""`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeAuditDetail(tc.input)
			if got != tc.want {
				t.Errorf("规整结果 = %q，期望 %q", got, tc.want)
			}
			// 结果必须是合法 JSON，否则入库仍会失败。
			if !json.Valid([]byte(got)) {
				t.Errorf("规整结果不是合法 JSON: %q", got)
			}
		})
	}
}

// TestWriteAuditLogWithPlainText 验证纯文本详情能成功落库。
func TestWriteAuditLogWithPlainText(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	// 用纯文本详情写审计——这正是价格接口的调用方式。
	err := db.WriteAuditLog(ctx, 0, 1, "测试操作者",
		"price.upsert", "model_price", "test-model-"+suffix,
		"version=1")
	if err != nil {
		t.Fatalf("写入纯文本详情的审计日志失败: %v", err)
	}

	// 断言能读回来，且 detail 是合法 JSON。
	var raw string
	if err := db.pool.QueryRow(ctx,
		`SELECT detail::text FROM audit_logs
         WHERE resource_id = $1 ORDER BY id DESC LIMIT 1`,
		"test-model-"+suffix).Scan(&raw); err != nil {
		t.Fatalf("查询审计日志失败: %v", err)
	}
	if !json.Valid([]byte(raw)) {
		t.Errorf("落库的 detail 不是合法 JSON: %q", raw)
	}

	// 用合法 JSON 详情写审计。
	err = db.WriteAuditLog(ctx, 0, 1, "测试操作者",
		"price.upsert", "model_price", "test-model-json-"+suffix,
		`{"version":2,"input_price":1.5}`)
	if err != nil {
		t.Fatalf("写入 JSON 详情的审计日志失败: %v", err)
	}

	// 断言结构被完整保留。
	var version float64
	if err := db.pool.QueryRow(ctx,
		`SELECT (detail->>'version')::float8 FROM audit_logs
         WHERE resource_id = $1 ORDER BY id DESC LIMIT 1`,
		"test-model-json-"+suffix).Scan(&version); err != nil {
		t.Fatalf("查询审计日志详情失败: %v", err)
	}
	if version != 2 {
		t.Errorf("detail.version = %v，期望 2", version)
	}
}
