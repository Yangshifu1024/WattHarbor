package announcement

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"go.laravel.com/db"
	_ "modernc.org/sqlite"

	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

func TestInsertCtxAndListAdmin(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	if _, err := sqlDB.Exec(`
		CREATE TABLE announcement (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			title TEXT NOT NULL,
			content TEXT NOT NULL,
			scope TEXT NOT NULL,
			target_ids TEXT NULL,
			start_at DATETIME NOT NULL,
			end_at DATETIME NULL,
			status TEXT NOT NULL,
			created_by INTEGER NOT NULL DEFAULT 0,
			deleted_at DATETIME NULL
		);
	`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	ldb, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatalf("WrapLaravelDB 失败: %v", err)
	}
	ctx := mysql.AttachContext(context.Background(), ldb)

	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	targets := []string{"10", "20"}
	req := PublishRequest{
		Title:     "维护通知",
		Content:   "站点检修",
		Scope:     "station",
		TargetIDs: &targets,
		StartAt:   &start,
		EndAt:     &end,
	}
	validatedStart, err := req.Validate()
	if err != nil {
		t.Fatalf("Validate 失败: %v", err)
	}

	id, err := req.InsertCtx(ctx, 7, validatedStart)
	if err != nil || id == 0 {
		t.Fatalf("InsertCtx 失败: id=%d err=%v", id, err)
	}

	items, total, err := ListAdmin(context.Background(), sqlDB, AdminListRequest{
		Page:   paging.Page{Number: 1, Size: 10},
		Status: "published",
		Scope:  "station",
	})
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("ListAdmin 失败: items=%+v total=%d err=%v", items, total, err)
	}
	if items[0].ID != id || items[0].Title != "维护通知" || string(items[0].TargetIDs) != `["10","20"]` {
		t.Fatalf("ListAdmin 返回字段异常: %+v", items[0])
	}
}
