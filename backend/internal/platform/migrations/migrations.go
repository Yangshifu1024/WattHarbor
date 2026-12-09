// Package migrations 基于 pressly/goose/v3 执行 WattHarbor 单库 wattharbor 的顺序 SQL 迁移，
// 并通过 MySQL 会话级 GET_LOCK 防止多实例并发迁移。
package migrations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/pressly/goose/v3"

	"wattharbor/internal/platform/mysql"
	repomigrations "wattharbor/migrations"
)

const targetSchema = "wattharbor"

// NewProvider 构造基于 Goose MySQL 方言的迁移执行器；fsys 为空时默认使用编译内嵌的迁移 SQL。
func NewProvider(db *sql.DB, fsys fs.FS) (*goose.Provider, error) {
	if db == nil {
		return nil, errors.New("MySQL 连接池未初始化")
	}
	if fsys == nil {
		fsys = repomigrations.FS
	}
	return goose.NewProvider(goose.DialectMySQL, db, fsys)
}

// Run 从环境变量 DATABASE_URL 读取单库连接串，在独立会话持有 MySQL 迁移锁后通过 Goose 执行待应用迁移。
// migrationsDir 为空时使用二进制内嵌 SQL，非空时从指定目录加载。
func Run(ctx context.Context, caPath, migrationsDir string) error {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dsn == "" {
		return errors.New("缺少环境变量 DATABASE_URL")
	}
	var fsys fs.FS = repomigrations.FS
	if strings.TrimSpace(migrationsDir) != "" {
		fsys = os.DirFS(migrationsDir)
	}

	runCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	db, err := mysql.ConnectForMigration(runCtx, dsn, caPath)
	if err != nil {
		return fmt.Errorf("%s 迁移连接失败: %w", targetSchema, err)
	}
	defer func() { _ = db.Close() }()

	lockConn, err := db.Conn(runCtx)
	if err != nil {
		return fmt.Errorf("获取迁移锁连接失败: %w", err)
	}
	// 关闭物理连接即自动释放会话级 GET_LOCK，即使上一步发生上下文取消也不归还连接池。
	defer func() { _ = lockConn.Close() }()

	var selected sql.NullString
	if err := lockConn.QueryRowContext(runCtx, "SELECT DATABASE()").Scan(&selected); err != nil {
		return fmt.Errorf("查询当前数据库名失败: %w", err)
	}
	if !selected.Valid || selected.String != targetSchema {
		return fmt.Errorf("数据库 URL 指向 %q，预期 %q", selected.String, targetSchema)
	}

	var acquired sql.NullInt64
	if err := lockConn.QueryRowContext(runCtx, "SELECT GET_LOCK('wattharbor:migrate:wattharbor', 5)").Scan(&acquired); err != nil {
		return fmt.Errorf("申请迁移锁失败: %w", err)
	}
	if !acquired.Valid || acquired.Int64 != 1 {
		return errors.New("无法取得数据库迁移锁")
	}

	provider, err := NewProvider(db, fsys)
	if err != nil {
		return fmt.Errorf("初始化 Goose 迁移器失败: %w", err)
	}
	results, err := provider.Up(runCtx)
	if err != nil {
		return fmt.Errorf("%s 迁移失败: %w", targetSchema, err)
	}
	fmt.Printf("%s 迁移已完成（本次应用 %d 个版本）\n", targetSchema, len(results))
	return nil
}
