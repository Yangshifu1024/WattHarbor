// Package migrations 基于 go.laravel.com/db.Migrator 与 go.laravel.com/schema 执行 WattHarbor 单库 wattharbor 的顺序迁移，
// 内置 MySQL 会话级迁移锁。
package migrations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/platform/mysql"
	repomigrations "wattharbor/migrations"
)

const targetSchema = "wattharbor"

// NewMigrator 构造绑定至受控连接池的 Laravel Go 迁移执行器。
// 要求底层连接池 MaxOpenConns >= 2（MySQL GET_LOCK 与建表并行需要）。
func NewMigrator(ldb *db.DB) db.Migrator {
	return db.Migrator{
		DB:         ldb,
		Migrations: repomigrations.All,
	}
}

// Run 从环境变量 DATABASE_URL 读取单库连接串，校验目标库为 wattharbor 后通过 go.laravel.com/db.Migrator 执行待应用迁移。
func Run(ctx context.Context) error {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dsn == "" {
		return errors.New("缺少环境变量 DATABASE_URL")
	}

	runCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	sqlDB, err := mysql.Connect(runCtx, dsn, mysql.PoolLimits{
		MaxConnections: 2,
		MaxLifetime:    15 * time.Minute,
		IdleTimeout:    5 * time.Minute,
	}, mysql.IsolationRepeatableRead)
	if err != nil {
		return fmt.Errorf("%s 迁移连接失败: %w", targetSchema, err)
	}
	defer func() { _ = sqlDB.Close() }()

	var selected sql.NullString
	if err := sqlDB.QueryRowContext(runCtx, "SELECT DATABASE()").Scan(&selected); err != nil {
		return fmt.Errorf("查询当前数据库名失败: %w", err)
	}
	if !selected.Valid || selected.String != targetSchema {
		return fmt.Errorf("数据库 URL 指向 %q，预期 %q", selected.String, targetSchema)
	}

	ldb, err := mysql.WrapLaravelDB(sqlDB, db.MySQL)
	if err != nil {
		return fmt.Errorf("构造迁移器数据库句柄失败: %w", err)
	}

	applied, err := NewMigrator(ldb).Migrate(runCtx)
	if err != nil {
		return fmt.Errorf("%s 迁移失败: %w", targetSchema, err)
	}
	fmt.Printf("%s 迁移已完成（本次应用 %d 个版本）\n", targetSchema, applied)
	return nil
}

// Status 返回当前数据库各迁移版本的执行状态。
func Status(ctx context.Context) ([]db.MigrationStatus, error) {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dsn == "" {
		return nil, errors.New("缺少环境变量 DATABASE_URL")
	}
	sqlDB, err := mysql.Connect(ctx, dsn, mysql.PoolLimits{MaxConnections: 2}, mysql.IsolationRepeatableRead)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sqlDB.Close() }()

	ldb, err := mysql.WrapLaravelDB(sqlDB, db.MySQL)
	if err != nil {
		return nil, err
	}
	return NewMigrator(ldb).Status(ctx)
}
