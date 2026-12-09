// Package migrations 定义 WattHarbor 单库 wattharbor 的全部 go.laravel.com/schema 表结构迁移与引导数据。
package migrations

import (
	"go.laravel.com/db"
	"go.laravel.com/schema"
)

func stdTable(table *schema.Blueprint, comment string) {
	table.Engine("InnoDB")
	table.Charset("utf8mb4")
	table.Collation("utf8mb4_unicode_ci")
	table.Comment(comment)
}

func collation0900Table(table *schema.Blueprint, comment string) {
	table.Engine("InnoDB")
	table.Charset("utf8mb4")
	table.Collation("utf8mb4_0900_ai_ci")
	table.Comment(comment)
}

func dt3(table *schema.Blueprint, name string) *db.Column {
	return table.DateTime(name).Precision(3)
}
