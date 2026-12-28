// Package migrations 内嵌并导出数据库迁移脚本。
//
// 为什么要内嵌（embed）：
//   - 控制面服务编译产物是单个可执行文件，部署时不需要额外拷贝 SQL 目录，
//     避免「二进制与脚本版本不一致」这类难查的问题。
//   - 迁移脚本随代码走版本管理，天然与表结构改动同步评审。
//
// 命名约定：
//   迁移文件名格式为 <序号>_<描述>.sql，如 0001_org_core.sql。
//   序号必须是连续整数，解析器按序号升序执行。
package migrations

import "embed"

// FS 是内嵌的迁移脚本集合。
//
// 说明：
//   目录下的 .sql 文件会被编译进可执行文件，
//   运行时通过 store.Migrator 读取并执行。
//
//go:embed *.sql
var FS embed.FS
