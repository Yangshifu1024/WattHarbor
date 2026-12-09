package mysql

import (
	"context"
	"database/sql"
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
}
