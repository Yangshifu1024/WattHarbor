// 命令 migrate 按 Goose 记录执行各数据库的初始化 SQL，默认处理 gateway、central 和 worker 三个库。
package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	"wattharbor/internal/platform/dbconn"
)

var schemas = []string{"gateway_db", "central_db", "worker_db"}

func main() {
	selected := flag.String("schema", "all", "schema name, all, or unified")
	directory := flag.String("dir", "migrations", "migration root directory")
	flag.Parse()
	if err := run(*selected, *directory); err != nil {
		fmt.Fprintln(os.Stderr, "migration failed:", err)
		os.Exit(1)
	}
}

func run(selected, directory string) error {
	if selected == "unified" {
		return migrateUnified(directory)
	}
	if selected != "all" && !contains(schemas, selected) {
		return fmt.Errorf("unknown schema %q", selected)
	}
	if err := goose.SetDialect("mysql"); err != nil {
		return err
	}
	for _, schema := range schemas {
		if selected != "all" && selected != schema {
			continue
		}
		key := "DATABASE_URL_" + strings.ToUpper(strings.TrimSuffix(schema, "_db"))
		raw := os.Getenv(key)
		if raw == "" {
			return fmt.Errorf("%s is required", key)
		}
		dsn, err := dbconn.DSN(raw, false)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		db, err := sql.Open("mysql", dsn)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		err = migrateOne(ctx, db, schema, filepath.Join(directory, schema))
		cancel()
		_ = db.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", schema, err)
		}
		fmt.Println(schema, "migrations applied")
	}
	return nil
}

// migrateOne 核对目标库名和迁移记录，拒绝无 Goose 记录的非空库和不属于当前迁移集的版本。
func migrateOne(ctx context.Context, db *sql.DB, schema, directory string) (err error) {
	if err := db.PingContext(ctx); err != nil {
		return err
	}
	var actualSchema string
	if err := db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&actualSchema); err != nil {
		return err
	}
	if actualSchema != schema {
		return fmt.Errorf("database URL targets %q, expected %q", actualSchema, schema)
	}
	// Goose 使用池内另一条连接。持锁连接覆盖版本检查及全部 DDL。
	db.SetMaxOpenConns(2)
	release, err := acquireMigrationLock(ctx, db)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	var tableCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name <> 'goose_db_version'`).Scan(&tableCount); err != nil {
		return err
	}
	var versionTableCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = 'goose_db_version'`).Scan(&versionTableCount); err != nil {
		return err
	}
	if tableCount > 0 && versionTableCount == 0 {
		return errors.New("schema already contains tables without Goose history; rebuild test database first")
	}
	if versionTableCount > 0 {
		version, err := goose.GetDBVersionContext(ctx, db)
		if err != nil {
			return err
		}
		migrations, err := goose.CollectMigrations(directory, 0, goose.MaxVersion)
		if err != nil {
			return err
		}
		if version != 0 && !slices.ContainsFunc(migrations, func(m *goose.Migration) bool { return m.Version == version }) {
			return fmt.Errorf("unknown migration version %d", version)
		}
	}
	return goose.UpContext(ctx, db, directory)
}

// acquireMigrationLock 使用与 Rust Central 相同的 MySQL 会话锁。
func acquireMigrationLock(ctx context.Context, db *sql.DB) (func() error, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	discard := func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }
	var acquired sql.NullInt64
	if err := conn.QueryRowContext(ctx, `SELECT GET_LOCK(CONCAT('wattharbor:migrate:', DATABASE()), 5)`).Scan(&acquired); err != nil {
		discard()
		_ = conn.Close()
		return nil, fmt.Errorf("acquire migration lock: %w", err)
	}
	if !acquired.Valid || acquired.Int64 != 1 {
		_ = conn.Close()
		return nil, errors.New("migration lock unavailable")
	}
	return func() error {
		// 迁移超时后仍尝试释放，失败则丢弃物理连接，禁止把锁带回池。
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var released sql.NullInt64
		err := conn.QueryRowContext(releaseCtx, `SELECT RELEASE_LOCK(CONCAT('wattharbor:migrate:', DATABASE()))`).Scan(&released)
		if err != nil || !released.Valid || released.Int64 != 1 {
			discard()
			_ = conn.Close()
			return errors.Join(errors.New("release migration lock failed"), err)
		}
		return conn.Close()
	}, nil
}

func contains(items []string, wanted string) bool {
	return slices.Contains(items, wanted)
}
