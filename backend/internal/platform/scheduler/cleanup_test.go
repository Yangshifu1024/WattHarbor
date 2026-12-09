package scheduler

import (
	"context"
	"database/sql"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/mysql"
)

func openCleanupTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 内存库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ddls := []string{
		`CREATE TABLE task_execution_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			status TEXT NOT NULL,
			finished_at TEXT
		)`,
		`CREATE TABLE device_session (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			ended_at TEXT
		)`,
		`CREATE TABLE alert_event (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			status TEXT NOT NULL,
			resolved_at TEXT
		)`,
		`CREATE TABLE audit_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at TEXT NOT NULL
		)`,
	}
	for _, ddl := range ddls {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatalf("建表失败: %v", err)
		}
	}
	return db
}

func countTableRows(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("统计 %s 行数失败: %v", table, err)
	}
	return n
}

func TestCleanupHistoryTablesRetentionAndActiveGuards(t *testing.T) {
	db := openCleanupTestDB(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	expired := dbtime.FormatMySQLParam(now.AddDate(0, 0, -91))
	fresh := dbtime.FormatMySQLParam(now.AddDate(0, 0, -89))

	// task_execution_log：过期已终结(3) + 过期但运行中(1) + 未过期已终结(1)
	for _, st := range []string{"success", "failed", "partial"} {
		if _, err := db.Exec("INSERT INTO task_execution_log (status, finished_at) VALUES (?, ?)", st, expired); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("INSERT INTO task_execution_log (status, finished_at) VALUES ('running', ?)", expired); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO task_execution_log (status, finished_at) VALUES ('success', ?)", fresh); err != nil {
		t.Fatal(err)
	}

	// device_session：过期已结束(1) + 在线(ended_at IS NULL)(1) + 未过期已结束(1)
	if _, err := db.Exec("INSERT INTO device_session (ended_at) VALUES (?)", expired); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO device_session (ended_at) VALUES (NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO device_session (ended_at) VALUES (?)", fresh); err != nil {
		t.Fatal(err)
	}

	// alert_event：过期已关闭(2) + 过期但活跃/已确认(2) + 未过期已关闭(1)
	for _, st := range []string{"resolved", "auto_resolved"} {
		if _, err := db.Exec("INSERT INTO alert_event (status, resolved_at) VALUES (?, ?)", st, expired); err != nil {
			t.Fatal(err)
		}
	}
	for _, st := range []string{"active", "acknowledged"} {
		if _, err := db.Exec("INSERT INTO alert_event (status, resolved_at) VALUES (?, ?)", st, expired); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("INSERT INTO alert_event (status, resolved_at) VALUES ('resolved', ?)", fresh); err != nil {
		t.Fatal(err)
	}

	// audit_log：过期(2) + 未过期(1)
	if _, err := db.Exec("INSERT INTO audit_log (created_at) VALUES (?), (?)", expired, expired); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO audit_log (created_at) VALUES (?)", fresh); err != nil {
		t.Fatal(err)
	}

	dbCtx, err := mysql.EnsureContext(context.Background(), db)
	if err != nil {
		t.Fatalf("构造 db 上下文失败: %v", err)
	}
	deleted, err := cleanupHistoryTables(dbCtx, now, 90, 100, 10)
	if err != nil {
		t.Fatalf("cleanupHistoryTables 失败: %v", err)
	}
	if deleted != 8 {
		t.Fatalf("删除总数 = %d, want 8", deleted)
	}

	if got := countTableRows(t, db, "task_execution_log"); got != 2 {
		t.Fatalf("task_execution_log 剩余 = %d, want 2", got)
	}
	if got := countTableRows(t, db, "device_session"); got != 2 {
		t.Fatalf("device_session 剩余 = %d, want 2", got)
	}
	if got := countTableRows(t, db, "alert_event"); got != 3 {
		t.Fatalf("alert_event 剩余 = %d, want 3", got)
	}
	if got := countTableRows(t, db, "audit_log"); got != 1 {
		t.Fatalf("audit_log 剩余 = %d, want 1", got)
	}
}

func TestCleanupHistoryTablesRespectsBatchCap(t *testing.T) {
	db := openCleanupTestDB(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	expired := dbtime.FormatMySQLParam(now.AddDate(0, 0, -100))

	for range 7 {
		if _, err := db.Exec("INSERT INTO audit_log (created_at) VALUES (?)", expired); err != nil {
			t.Fatal(err)
		}
	}

	dbCtx, err := mysql.EnsureContext(context.Background(), db)
	if err != nil {
		t.Fatalf("构造 db 上下文失败: %v", err)
	}
	// batchSize=2, maxBatches=2 -> 第一轮最多删除 4 条
	deleted, err := cleanupHistoryTables(dbCtx, now, 90, 2, 2)
	if err != nil {
		t.Fatalf("第 1 轮清理失败: %v", err)
	}
	if deleted != 4 {
		t.Fatalf("第 1 轮删除 = %d, want 4", deleted)
	}
	if got := countTableRows(t, db, "audit_log"); got != 3 {
		t.Fatalf("第 1 轮后剩余 = %d, want 3", got)
	}

	// 第二轮把剩余 3 条清完
	deleted, err = cleanupHistoryTables(dbCtx, now, 90, 2, 2)
	if err != nil {
		t.Fatalf("第 2 轮清理失败: %v", err)
	}
	if deleted != 3 {
		t.Fatalf("第 2 轮删除 = %d, want 3", deleted)
	}
	if got := countTableRows(t, db, "audit_log"); got != 0 {
		t.Fatalf("第 2 轮后剩余 = %d, want 0", got)
	}
}
