package mysql

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"go.laravel.com/db"
	laramysql "go.laravel.com/db/mysql"
	"go.laravel.com/db/sqlite"
)

type preopenedDriver struct {
	sqlDB   *sql.DB
	dialect db.Dialect
}

func (d preopenedDriver) Schemes() []string {
	return []string{"mysql", "mariadb", "sqlite"}
}

func (d preopenedDriver) Open(_ db.Config) (*sql.DB, db.Dialect, error) {
	if d.sqlDB == nil {
		return nil, 0, errors.New("底层数据库连接池不能为空")
	}
	return d.sqlDB, d.dialect, nil
}

func (d preopenedDriver) Failure(err error) db.Failure {
	if d.dialect == db.SQLite {
		return sqlite.Driver.Failure(err)
	}
	return laramysql.Driver.Failure(err)
}

func (d preopenedDriver) Code(err error) string {
	if d.dialect == db.SQLite {
		return sqlite.Driver.Code(err)
	}
	return laramysql.Driver.Code(err)
}

// WrapLaravelDB 将已校验 TLS、UTC 与隔离级别的 *sql.DB 包装为 go.laravel.com/db.DB，
// 以便 shipfastlabs/grant 等 Laravel Go 生态组件复用同一个受控连接池与错误分类器。
func WrapLaravelDB(sqlDB *sql.DB, dialect db.Dialect) (*db.DB, error) {
	if sqlDB == nil {
		return nil, errors.New("底层数据库连接池不能为空")
	}
	scheme := "mysql://wattharbor"
	if dialect == db.SQLite {
		scheme = "sqlite::memory:"
	} else if dialect == 0 {
		dialect = db.MySQL
	}
	return db.Open(db.Config{
		URL:           scheme,
		TimePrecision: time.Millisecond,
	}, preopenedDriver{
		sqlDB:   sqlDB,
		dialect: dialect,
	})
}

// AttachContext 将 Laravel DB 句柄写入上下文，使 db.From(ctx) 与 grant.For(ctx, id) 可直接工作。
func AttachContext(ctx context.Context, d *db.DB) context.Context {
	if d == nil {
		return ctx
	}
	return d.Context(ctx)
}

// IsUniqueViolation 判断错误是否为底层 MySQL 唯一索引冲突（errno 1062）或 Laravel db 分类结果。
func IsUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	if db.IsUniqueViolation(err) {
		return true
	}
	return laramysql.Driver.Code(err) == "1062" || strings.Contains(err.Error(), "Error 1062")
}
