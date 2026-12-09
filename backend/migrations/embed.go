// Package migrations 内嵌 WattHarbor 单库初始化与后续增量 Goose SQL 迁移文件。
package migrations

import "embed"

// FS 包含编译进二进制的全部 Goose SQL 迁移脚本。
//
//go:embed *.sql
var FS embed.FS
