package mysql

import (
	"context"
	"database/sql"
	"testing"

	laravel "go.laravel.com"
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
