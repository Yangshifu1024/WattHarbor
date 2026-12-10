package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.laravel.com/db"
	laramysql "go.laravel.com/db/mysql"
	"go.laravel.com/db/sqlite"
)

// RCConnectionName 为 Laravel Go 中注册 READ COMMITTED 隔离级别连接池的命名连接名。
const RCConnectionName = "rc"

// ErrReadCommittedUnavailable 表示没有读已提交连接，或当前事务使用了其他连接。
var ErrReadCommittedUnavailable = errors.New("缺少可用的读已提交连接")

type preopenedDriver struct {
	rrDB    *sql.DB
	rcDB    *sql.DB
	dialect db.Dialect
}

func (d preopenedDriver) Schemes() []string {
	return []string{"mysql", "mariadb", "sqlite"}
}

func (d preopenedDriver) Open(cfg db.Config) (*sql.DB, db.Dialect, error) {
	if strings.Contains(cfg.URL, "wattharbor-rc") {
		if d.rcDB == nil {
			return nil, 0, ErrReadCommittedUnavailable
		}
		return d.rcDB, d.dialect, nil
	}
	if d.rrDB == nil {
		return nil, 0, errors.New("底层数据库连接池不能为空")
	}
	return d.rrDB, d.dialect, nil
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

// NewPreopenedDriver 返回将已配置的 RR 与 RC *sql.DB 连接池接入 go.laravel.com/db 的驱动。
// 默认 URL 返回 rrDB；URL 含 "wattharbor-rc" 时返回 rcDB。
func NewPreopenedDriver(rrDB, rcDB *sql.DB, dialect db.Dialect) db.Driver {
	if dialect == 0 {
		dialect = db.MySQL
	}
	return preopenedDriver{
		rrDB:    rrDB,
		rcDB:    rcDB,
		dialect: dialect,
	}
}

// WrapLaravelDB 将单个受控 *sql.DB 包装为 go.laravel.com/db.DB，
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
		rrDB:    sqlDB,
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

// EnsureContext 确保 ctx 携带可用的 *db.DB 连接或已处于事务中：
// 若 ctx 已经由上层请求/事务/App 绑定了 db，则直接原样返回（不覆盖当前事务）；
// 否则把传入的 sqlDB 包装为 *db.DB 并写入 ctx（用于独立单元测试或未经过 App 的后台入口）。
func EnsureContext(ctx context.Context, sqlDB *sql.DB) (context.Context, error) {
	if HasDB(ctx) {
		return ctx, nil
	}
	if sqlDB == nil {
		return ctx, errors.New("底层数据库连接池不能为空")
	}
	ldb, err := WrapLaravelDB(sqlDB, db.MySQL)
	if err != nil {
		return ctx, err
	}
	return ldb.Context(ctx), nil
}

// HasDB 报告 ctx 当前是否已绑定 *db.DB 连接（直接绑定或经由 Laravel App 作用域）。
func HasDB(ctx context.Context) (ok bool) {
	if ctx == nil {
		return false
	}
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	d := db.From(ctx)
	return d != nil && (d.Pool() != nil || db.InTransaction(ctx))
}

// ReadCommitted 优先选择读已提交连接。仅用于单池或沿用外层事务也能保证正确性的调用。
// 依赖读已提交语义的调用必须使用 RequireReadCommitted。
func ReadCommitted(ctx context.Context) context.Context {
	if ctx == nil || db.InTransaction(ctx) {
		return ctx
	}
	rcCtx, err := namedReadCommitted(ctx)
	if err != nil {
		return ctx
	}
	return rcCtx
}

// RequireReadCommitted 选择读已提交连接或返回显式错误。已有事务只允许复用同一读已提交池。
func RequireReadCommitted(ctx context.Context) (context.Context, error) {
	rcCtx, err := namedReadCommitted(ctx)
	if err != nil {
		return nil, err
	}
	if !db.InTransaction(ctx) {
		return rcCtx, nil
	}
	if db.From(ctx).Pool() != db.From(rcCtx).Pool() {
		return nil, fmt.Errorf("%w，当前事务使用其他连接", ErrReadCommittedUnavailable)
	}
	return ctx, nil
}

func namedReadCommitted(ctx context.Context) (rcCtx context.Context, err error) {
	if ctx == nil {
		return nil, ErrReadCommittedUnavailable
	}
	// Laravel 的命名连接查找在缺少应用作用域或配置时会 panic。
	defer func() {
		if cause := recover(); cause != nil {
			rcCtx = nil
			err = fmt.Errorf("%w: %v", ErrReadCommittedUnavailable, cause)
		}
	}()
	rcCtx = db.Connection(ctx, RCConnectionName)
	if db.From(rcCtx).Pool() == nil {
		return nil, ErrReadCommittedUnavailable
	}
	return rcCtx, nil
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
