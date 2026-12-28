package store

import (
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrHasReference 表示被删除的资源仍被其它资源引用。
//
// 说明：
//   - 例如供应商下还挂着部署实例（model_deployments.provider_id 是 RESTRICT）。
//   - 这是业务约束而非服务端故障，调用方应返回 409 并提示用户先清理依赖，
//   - 笼统报 500「服务内部错误」会让用户完全不知道该做什么。
var ErrHasReference = errors.New("该资源仍被其它资源引用")

// isUniqueViolation 判断错误是否为唯一约束冲突。
//
// 参数说明：
//   - err: [error] 原始错误
//
// 返回说明：
//   - [bool] 是否为唯一约束冲突
//
// 说明：
//   pgx v5 的 PgError 通过 errors.As 取出，
//   直接类型断言在包装错误时会失效。
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "23505"
}

// isForeignKeyViolation 判断错误是否为外键约束冲突。
//
// 参数说明：
//   - err: [error] 原始错误
//
// 返回说明：
//   - [bool] 是否为外键约束冲突
func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "23503"
}

// describeError 生成便于排查的错误描述。
//
// 参数说明：
//   - err: [error] 原始错误
//
// 返回说明：
//   - [string] 描述文本
//
// 说明：
//   PostgreSQL 的错误信息里通常带 SQLSTATE，
//   保留它能大幅缩短定位时间。
func describeError(err error) string {
	if err == nil {
		return ""
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return strings.TrimSpace(
			pgErr.Message + " (SQLSTATE=" + pgErr.Code + ")")
	}
	return err.Error()
}
