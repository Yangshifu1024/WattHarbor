package mysql

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	_ "modernc.org/sqlite"

	grant "github.com/shipfastlabs/grant/src/go"

	"wattharbor/internal/domain/identity/rbac"
)

func TestWrapLaravelDBWorksWithGrant(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开内存 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	if _, err := sqlDB.Exec(`
		CREATE TABLE role_assignments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			role TEXT NOT NULL,
			scopeable_type TEXT NULL,
			scopeable_id INTEGER NULL
		);
	`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	laraDB, err := WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatalf("WrapLaravelDB 失败: %v", err)
	}

	app, err := laravel.New(laravel.Options{
		DB:       laraDB,
		Packages: []laravel.Package{grant.New(grant.Config{Roles: rbac.All()})},
	})
	if err != nil {
		t.Fatalf("初始化 Laravel App 失败: %v", err)
	}
	defer func() { _ = app.Close() }()

	ctx := AttachContext(app.Context(context.Background()), laraDB)
	if err := grant.For(ctx, 101).SyncRoles(rbac.CustomerAdmin); err != nil {
		t.Fatalf("SyncRoles 失败: %v", err)
	}
	ok, err := grant.For(ctx, 101).Can(rbac.PermAdminUserCreate)
	if err != nil || !ok {
		t.Fatalf("期望拥有 admin_user.create 权限，ok=%v err=%v", ok, err)
	}
}

func TestDualPoolPreopenedDriverAndReadCommittedFallback(t *testing.T) {
	rrDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 RR SQLite 失败: %v", err)
	}
	defer func() { _ = rrDB.Close() }()
	rcDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 RC SQLite 失败: %v", err)
	}
	defer func() { _ = rcDB.Close() }()

	if _, err := rrDB.Exec(`CREATE TABLE marker (pool TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := rrDB.Exec(`INSERT INTO marker (pool) VALUES ('rr')`); err != nil {
		t.Fatal(err)
	}
	if _, err := rcDB.Exec(`CREATE TABLE marker (pool TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := rcDB.Exec(`INSERT INTO marker (pool) VALUES ('rc')`); err != nil {
		t.Fatal(err)
	}

	app, err := laravel.New(laravel.Options{
		Env: config.NewEnv(map[string]string{
			"APP_ENV":     "testing",
			"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			"LOG_CHANNEL": "stderr",
		}),
		Drivers: []db.Driver{NewPreopenedDriver(rrDB, rcDB, db.SQLite)},
		Configure: func(cfg *config.Config, _ *config.Env) {
			cfg.Database.URL = "sqlite::memory:"
			cfg.Database.TimePrecision = time.Millisecond
			cfg.Database.Connections = map[string]config.Connection{
				RCConnectionName: {
					URL:           "sqlite:wattharbor-rc",
					TimePrecision: time.Millisecond,
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("初始化双连接 Laravel App 失败: %v", err)
	}
	defer func() { _ = app.Close() }()

	ctx := app.Context(context.Background())
	if !HasDB(ctx) {
		t.Fatal("HasDB 应返回 true")
	}
	gotDefault, err := db.Table("marker").Value[string](ctx, "pool")
	if err != nil || gotDefault != "rr" {
		t.Fatalf("默认连接查询异常: got=%q err=%v", gotDefault, err)
	}
	gotRC, err := db.Table("marker").Value[string](ReadCommitted(ctx), "pool")
	if err != nil || gotRC != "rc" {
		t.Fatalf("RC 连接查询异常: got=%q err=%v", gotRC, err)
	}

	// 未配置 "rc" 的单池环境中，ReadCommitted 应平滑回退而不 panic。
	singleDB, err := WrapLaravelDB(rrDB, db.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	singleCtx := AttachContext(context.Background(), singleDB)
	gotSingle, err := db.Table("marker").Value[string](ReadCommitted(singleCtx), "pool")
	if err != nil || gotSingle != "rr" {
		t.Fatalf("单池回退异常: got=%q err=%v", gotSingle, err)
	}
	if _, err := RequireReadCommitted(singleCtx); !errors.Is(err, ErrReadCommittedUnavailable) {
		t.Fatalf("强制读已提交不得回退到单池，实际 %v", err)
	}
	if _, _, err := (preopenedDriver{rrDB: rrDB, dialect: db.SQLite}).Open(db.Config{URL: "sqlite:wattharbor-rc"}); !errors.Is(err, ErrReadCommittedUnavailable) {
		t.Fatalf("请求不存在的预打开读已提交池应失败，实际 %v", err)
	}
}

func TestRequireReadCommittedMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过事务隔离真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	connect := func(isolation Isolation) *sql.DB {
		t.Helper()
		pool, err := Connect(ctx, dsn, DefaultPoolLimits(), isolation)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		return pool
	}
	rrPool := connect(IsolationRepeatableRead)
	rcPool := connect(IsolationReadCommitted)
	app, err := laravel.New(laravel.Options{
		Drivers: []db.Driver{NewPreopenedDriver(rrPool, rcPool, db.MySQL)},
		Configure: func(cfg *config.Config, _ *config.Env) {
			cfg.Database.URL = "mysql://wattharbor"
			cfg.Database.Connections = map[string]config.Connection{
				RCConnectionName: {URL: "mysql://wattharbor-rc"},
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	ctx = app.Context(ctx)
	readIsolation := func(tx context.Context) (string, error) {
		var isolation string
		err := db.From(tx).QueryRowContext(tx, "SELECT @@transaction_isolation").Scan(&isolation)
		return isolation, err
	}
	rr, err := db.TransactionValue(ctx, func(tx context.Context) (string, error) {
		if _, err := RequireReadCommitted(tx); !errors.Is(err, ErrReadCommittedUnavailable) {
			t.Errorf("不得替换活动 RR 事务，实际 %v", err)
		}
		return readIsolation(tx)
	})
	if err != nil || rr != "REPEATABLE-READ" {
		t.Fatalf("默认事务隔离应为 RR，实际 %q，错误 %v", rr, err)
	}
	rcCtx, err := RequireReadCommitted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := db.TransactionValue(rcCtx, func(tx context.Context) (string, error) {
		nested, err := RequireReadCommitted(tx)
		if err != nil {
			return "", err
		}
		if db.From(tx) != db.From(nested) || !db.InTransaction(nested) {
			t.Error("应继续复用活动 RC 事务")
		}
		return readIsolation(nested)
	})
	if err != nil || rc != "READ-COMMITTED" {
		t.Fatalf("命名事务隔离应为 RC，实际 %q，错误 %v", rc, err)
	}
	standalone, err := WrapLaravelDB(rrPool, db.MySQL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RequireReadCommitted(standalone.Context(context.Background())); !errors.Is(err, ErrReadCommittedUnavailable) {
		t.Fatalf("单池真库不应静默切到 RR，实际 %v", err)
	}
}
