// 本文件实现对账定时调度规则的数据访问层。
//
// 说明：
//
//	调度规则只描述「何时对账哪个账期、账单从哪取」，
//	不存储账单内容——账单必须来自外部来源，
//	严禁用本地 usage_records 聚合出的数据当账单（那是自对账，没有意义）。
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ReconciliationSchedule 是一条对账定时调度规则。
type ReconciliationSchedule struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// TenantID 是租户 ID，0 表示平台级调度。
	TenantID int64 `json:"tenant_id"`
	// Name 是规则名称。
	Name string `json:"name"`
	// PeriodOffsetDays 是账期往前偏移几个月，0 表示上个月，1 表示上上个月。
	PeriodOffsetDays int `json:"period_offset_days"`
	// DayOfMonth 是每月触发的日子（1-28）。
	DayOfMonth int `json:"day_of_month"`
	// RunHour 是触发时刻（0-23）。
	RunHour int `json:"run_hour"`
	// BillSourceURL 是外部账单下载地址，空表示不自动取账单。
	BillSourceURL string `json:"bill_source_url"`
	// BillSourceFile 是本地账单文件路径，空表示不自动取账单。
	BillSourceFile string `json:"bill_source_file"`
	// SourceName 是账单来源标识。
	SourceName string `json:"source_name"`
	// Currency 是结算币种。
	Currency string `json:"currency"`
	// Enabled 是启用状态。
	Enabled bool `json:"enabled"`
	// LastRunAt 是上次触发时间。
	LastRunAt *time.Time `json:"last_run_at"`
	// NextRunAt 是下次触发时间。
	NextRunAt *time.Time `json:"next_run_at"`
	// LastStatus 是上次执行结果：success / failed / skipped。
	LastStatus string `json:"last_status"`
	// LastError 是上次失败原因。
	LastError string `json:"last_error"`
	// CreatedAt 是创建时间。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 是最后修改时间。
	UpdatedAt time.Time `json:"updated_at"`
}

// 调度规则的列顺序（查询与插入共用，保证一致）。
const scheduleColumns = `
id, tenant_id, name, period_offset_days, day_of_month, run_hour,
bill_source_url, bill_source_file, source_name, currency,
enabled, last_run_at, next_run_at, last_status, last_error,
created_at, updated_at`

// CreateReconciliationSchedule 创建一条调度规则。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - s: [*ReconciliationSchedule] 待创建的规则
//
// 返回说明：
//   - [int64] 新建规则的 ID
//   - [error] 执行失败时的错误
func (d *DB) CreateReconciliationSchedule(
	ctx context.Context, s *ReconciliationSchedule,
) (int64, error) {
	const insert = `
INSERT INTO reconciliation_schedules (
    tenant_id, name, period_offset_days, day_of_month, run_hour,
    bill_source_url, bill_source_file, source_name, currency,
    enabled, next_run_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING id`

	var id int64
	err := d.pool.QueryRow(ctx, insert,
		s.TenantID, s.Name, s.PeriodOffsetDays, s.DayOfMonth, s.RunHour,
		s.BillSourceURL, s.BillSourceFile, s.SourceName, s.Currency,
		s.Enabled, s.NextRunAt,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("创建对账调度规则失败: %w", err)
	}
	return id, nil
}

// ListReconciliationSchedules 列出调度规则。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID，0 表示不限
//
// 返回说明：
//   - [[]ReconciliationSchedule] 规则列表
//   - [error] 执行失败时的错误
func (d *DB) ListReconciliationSchedules(
	ctx context.Context, tenantID int64,
) ([]ReconciliationSchedule, error) {
	const listQuery = `
SELECT ` + scheduleColumns + `
FROM reconciliation_schedules
WHERE ($1 = 0 OR tenant_id IS NULL OR tenant_id = $1)
ORDER BY id`

	rows, err := d.pool.Query(ctx, listQuery, tenantID)
	if err != nil {
		return nil, fmt.Errorf("查询对账调度规则失败: %w", err)
	}
	defer rows.Close()

	out := make([]ReconciliationSchedule, 0, 8)
	for rows.Next() {
		var s ReconciliationSchedule
		if err := rows.Scan(&s.ID, &s.TenantID, &s.Name, &s.PeriodOffsetDays,
			&s.DayOfMonth, &s.RunHour, &s.BillSourceURL, &s.BillSourceFile,
			&s.SourceName, &s.Currency, &s.Enabled, &s.LastRunAt,
			&s.NextRunAt, &s.LastStatus, &s.LastError,
			&s.CreatedAt, &s.UpdatedAt); err != nil {
			return nil, fmt.Errorf("扫描对账调度规则失败: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历对账调度规则失败: %w", err)
	}
	return out, nil
}

// GetReconciliationSchedule 按 ID 查询调度规则。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 规则 ID
//
// 返回说明：
//   - [*ReconciliationSchedule] 规则详情
//   - [error] 执行失败时的错误；不存在时返回 ErrNotFound
func (d *DB) GetReconciliationSchedule(
	ctx context.Context, id int64,
) (*ReconciliationSchedule, error) {
	const query = `
SELECT ` + scheduleColumns + `
FROM reconciliation_schedules
WHERE id = $1`

	var s ReconciliationSchedule
	err := d.pool.QueryRow(ctx, query, id).Scan(&s.ID, &s.TenantID, &s.Name,
		&s.PeriodOffsetDays, &s.DayOfMonth, &s.RunHour, &s.BillSourceURL,
		&s.BillSourceFile, &s.SourceName, &s.Currency, &s.Enabled,
		&s.LastRunAt, &s.NextRunAt, &s.LastStatus, &s.LastError,
		&s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("查询对账调度规则失败: %w", err)
	}
	return &s, nil
}

// UpdateReconciliationSchedule 更新调度规则。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - s: [*ReconciliationSchedule] 待更新的规则（按 ID 定位）
//
// 返回说明：
//   - [error] 执行失败时的错误
func (d *DB) UpdateReconciliationSchedule(
	ctx context.Context, s *ReconciliationSchedule,
) error {
	const update = `
UPDATE reconciliation_schedules
SET name = $2,
    period_offset_days = $3,
    day_of_month = $4,
    run_hour = $5,
    bill_source_url = $6,
    bill_source_file = $7,
    source_name = $8,
    currency = $9,
    enabled = $10,
    next_run_at = $11,
    last_run_at = $12,
    last_status = $13,
    last_error = $14,
    updated_at = now()
WHERE id = $1`

	_, err := d.pool.Exec(ctx, update,
		s.ID, s.Name, s.PeriodOffsetDays, s.DayOfMonth, s.RunHour,
		s.BillSourceURL, s.BillSourceFile, s.SourceName, s.Currency,
		s.Enabled, s.NextRunAt, s.LastRunAt, s.LastStatus, s.LastError)
	if err != nil {
		return fmt.Errorf("更新对账调度规则失败: %w", err)
	}
	return nil
}

// UpdateReconciliationScheduleSettings 更新调度规则的配置项。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - s: [*ReconciliationSchedule] 待更新的规则（按 ID 定位）
//
// 返回说明：
//   - [error] 执行失败时的错误
//
// 说明：
//
//	只写「配置类」字段，不碰 last_run_at / last_status / last_error。
//
// WHY 需要这个方法：
//
//	管理端编辑规则时，会先读出当前规则再回写。
//	若把读出来的 last_* 字段一并写回，
//	就形成「读-改-写」竞争——
//	调度器刚跑完把 last_status 写成 success，
//	管理端基于更早的读快照回写，会把 success 覆盖成空值。
//	表现为「明明跑成功了，界面上却显示没有执行记录」。
//
//	调度器的执行结果由 UpdateReconciliationScheduleResult 独立写入，
//	管理端不参与，两条路径互不干扰。
//
//	与 UpdateReconciliationSchedule 的区别：
//	后者是无条件覆盖写（含 last_* 与 next_run_at），
//	保留给需要完整替换语义的场景。
func (d *DB) UpdateReconciliationScheduleSettings(
	ctx context.Context, s *ReconciliationSchedule,
) error {
	const update = `
UPDATE reconciliation_schedules
SET name = $2,
    period_offset_days = $3,
    day_of_month = $4,
    run_hour = $5,
    bill_source_url = $6,
    bill_source_file = $7,
    source_name = $8,
    currency = $9,
    enabled = $10,
    next_run_at = $11,
    updated_at = now()
WHERE id = $1`

	if _, err := d.pool.Exec(ctx, update,
		s.ID, s.Name, s.PeriodOffsetDays, s.DayOfMonth, s.RunHour,
		s.BillSourceURL, s.BillSourceFile, s.SourceName, s.Currency,
		s.Enabled, s.NextRunAt); err != nil {
		return fmt.Errorf("更新对账调度规则配置失败: %w", err)
	}
	return nil
}

// AdvanceReconciliationSchedule 推进调度规则的下次运行时间。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 规则 ID
//   - expectedNextRunAt: [*time.Time] 调用方读到的 next_run_at 原值
//   - nextRunAt: [*time.Time] 新的下次运行时间
//   - lastRunAt: [*time.Time] 本次运行时间
//   - lastStatus: [string] 本次运行状态
//   - lastError: [string] 本次运行错误信息
//
// 返回说明：
//   - [bool] true 表示本次成功推进；false 表示规则已被他人推进
//   - [error] 执行失败时的错误
//
// 说明：
//
//	这是调度器的「乐观锁」写入，与通用更新分开。
//
// WHY 需要条件更新：
//
//	UpdateReconciliationSchedule 是无条件覆盖写，
//	两个执行者读到同样的 next_run_at、各自算出新值后先后写入，
//	后者会覆盖前者——
//	数据上「结果正确」，但外部账单已经被下载了两次。
//
//	加上 `WHERE next_run_at = $expected` 后，
//	只有第一个写入者能让受影响行数为 1，
//	第二个写入者拿到 0 行，据此知道自己该跳过。
//
//	这与调度器的领导者锁构成两层防护：
//	  - 领导者锁保证「同一时刻只有一个副本在跑」（减少无谓开销）；
//	  - 乐观锁保证「同一条规则不会被执行两次」（结果正确性）。
//
//	只靠领导者锁是不够的：
//	leader 崩溃后锁被释放，新 leader 接手时，
//	上一任可能刚好已经把 next_run_at 推走了但账单还没对完。
//	此时乐观锁让新 leader 发现「这条已被推进过」而跳过。
func (d *DB) AdvanceReconciliationSchedule(
	ctx context.Context,
	id int64,
	expectedNextRunAt *time.Time,
	nextRunAt *time.Time,
	lastRunAt *time.Time,
	lastStatus string,
	lastError string,
) (bool, error) {
	const update = `
UPDATE reconciliation_schedules
SET next_run_at = $3,
    last_run_at = $4,
    last_status = $5,
    last_error = $6,
    updated_at = now()
WHERE id = $1
  AND next_run_at IS NOT DISTINCT FROM $2`

	tag, err := d.pool.Exec(ctx, update,
		id, expectedNextRunAt, nextRunAt, lastRunAt, lastStatus, lastError)
	if err != nil {
		return false, fmt.Errorf("推进对账调度规则失败: %w", err)
	}
	// 受影响行数为 0 = next_run_at 已被他人改动，本执行者应放弃。
	return tag.RowsAffected() > 0, nil
}

// UpdateReconciliationScheduleResult 回写调度规则的执行结果。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 规则 ID
//   - lastRunAt: [*time.Time] 本次运行时间
//   - lastStatus: [string] 执行状态（success / failed / skipped）
//   - lastError: [string] 错误信息，成功时为空
//
// 返回说明：
//   - [error] 执行失败时的错误
//
// 说明：
//
//	与 UpdateReconciliationSchedule 分开的原因：
//	通用更新会连带写 next_run_at，
//	而调度流程里 next_run_at 已由乐观锁推进单独写入，
//	这里再写一次会用陈旧值覆盖掉别人的推进结果。
//
//	本方法只更新「执行结果」相关字段，不碰 next_run_at。
func (d *DB) UpdateReconciliationScheduleResult(
	ctx context.Context,
	id int64,
	lastRunAt *time.Time,
	lastStatus string,
	lastError string,
) error {
	const update = `
UPDATE reconciliation_schedules
SET last_run_at = $2,
    last_status = $3,
    last_error = $4,
    updated_at = now()
WHERE id = $1`

	if _, err := d.pool.Exec(ctx, update,
		id, lastRunAt, lastStatus, lastError); err != nil {
		return fmt.Errorf("回写对账调度执行结果失败: %w", err)
	}
	return nil
}

// DeleteReconciliationSchedule 删除调度规则。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 规则 ID
//
// 返回说明：
//   - [error] 执行失败时的错误
func (d *DB) DeleteReconciliationSchedule(
	ctx context.Context, id int64,
) error {
	const del = `DELETE FROM reconciliation_schedules WHERE id = $1`
	if _, err := d.pool.Exec(ctx, del, id); err != nil {
		return fmt.Errorf("删除对账调度规则失败: %w", err)
	}
	return nil
}

// WriteReconciliationArtifact 登记一条导出产物记录。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID
//   - periodID: [int64] 对账周期 ID
//   - section: [string] 导出区块
//   - filePath: [string] 产物文件路径
//   - rowCount: [int] 导出行数
//   - fileSize: [int64] 文件字节数
//   - operator: [string] 触发者
//
// 返回说明：
//   - [error] 执行失败时的错误
func (d *DB) WriteReconciliationArtifact(
	ctx context.Context,
	tenantID, periodID int64,
	section, filePath string,
	rowCount int,
	fileSize int64,
	operator string,
) error {
	const insert = `
INSERT INTO reconciliation_export_artifacts (
    tenant_id, period_id, section, file_path, row_count, file_size, operator
)
VALUES ($1, $2, $3, $4, $5, $6, $7)`

	if _, err := d.pool.Exec(ctx, insert, tenantID, periodID, section,
		filePath, rowCount, fileSize, operator); err != nil {
		return fmt.Errorf("登记对账导出产物失败: %w", err)
	}
	return nil
}
