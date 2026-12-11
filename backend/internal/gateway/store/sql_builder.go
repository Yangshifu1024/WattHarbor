package store

import (
	"context"
	"database/sql"

	"go.laravel.com/db"

	"wattharbor/internal/platform/mysql"
)

// builderSQL 用查询构建器生成语句，再在调用方已有的 *sql.DB 或 *sql.Tx 上执行。
// 事务内的语句不能改走 db.Update，否则会离开当前事务。
func builderSQL(ctx context.Context, sqlDB *sql.DB, q *db.Query) (context.Context, string, []any, error) {
	bound, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return ctx, "", nil, err
	}
	text, args, err := q.ToSQL(bound)
	return bound, text, args, err
}
