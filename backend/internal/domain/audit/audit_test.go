package audit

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

func TestWriteCtxAndListLogs(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	if _, err := sqlDB.Exec(`
		CREATE TABLE audit_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			actor_id INTEGER NOT NULL,
			actor_name TEXT NULL,
			module TEXT NOT NULL,
			action TEXT NOT NULL,
			target_type TEXT NULL,
			target_id TEXT NULL,
			request_id TEXT NULL,
			before_json TEXT NULL,
			after_json TEXT NULL,
			client_ip TEXT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
	`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	ldb, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatalf("WrapLaravelDB 失败: %v", err)
	}
	ctx := mysql.AttachContext(context.Background(), ldb)

	if err := WriteCtx(ctx, Actor{ID: 1, Username: "admin_100%", ClientIP: "127.0.0.1"}, Change{
		Module:    "station",
		Action:    "create",
		TargetID:  42,
		RequestID: "req-1",
		Before:    nil,
		After:     map[string]any{"name": "S1"},
	}); err != nil {
		t.Fatalf("WriteCtx 失败: %v", err)
	}
	if err := AppendCtx(ctx, Actor{ID: 2, Username: "admin_other", ClientIP: "127.0.0.2"}, Change{
		Module:    "announcement",
		Action:    "create",
		TargetID:  8,
		RequestID: "req-2",
		Before:    nil,
		After:     map[string]any{"title": "A1"},
	}); err != nil {
		t.Fatalf("AppendCtx 失败: %v", err)
	}

	// 验证 ctx 查询及 LIKE 特殊字符转义。
	items, total, err := ListLogsCtx(ctx, paging.Page{Number: 1, Size: 10}, LogQueryRequest{
		Module: "station",
		Actor:  "100%",
	})
	if err != nil || total != 1 || len(items) != 1 || items[0].ActorName != "admin_100%" {
		t.Fatalf("ListLogsCtx 筛选失败: items=%+v total=%d err=%v", items, total, err)
	}

	// 验证 *sql.DB 桥接入口与时间范围过滤及非 nil 空切片返回。
	future := time.Now().UTC().Add(time.Hour)
	emptyItems, emptyTotal, err := ListLogs(context.Background(), sqlDB, paging.Page{Number: 1, Size: 10}, LogQueryRequest{
		From: &future,
	})
	if err != nil || emptyTotal != 0 || emptyItems == nil || len(emptyItems) != 0 {
		t.Fatalf("ListLogs 空结果异常: items=%#v total=%d err=%v", emptyItems, emptyTotal, err)
	}
}
