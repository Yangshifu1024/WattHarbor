package export

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"wattharbor/internal/platform/mysql"
)

func TestCleanupContinuesAfterBadArtifactMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := mysql.Connect(ctx, dsn, mysql.DefaultPoolLimits(), mysql.IsolationRepeatableRead)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	dir := NewDirectory(t.TempDir())
	create := func(status string, expires time.Time) string {
		t.Helper()
		task := "EXP" + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", ""))
		if _, err := pool.ExecContext(ctx, "INSERT INTO export_task (task_no,resource,status,requested_by,expires_at) VALUES (?,'stations',?,1,?)", task, status, expires); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := pool.ExecContext(cleanupCtx, "DELETE FROM export_task WHERE task_no=?", task); err != nil {
				t.Error(err)
			}
		})
		return task
	}
	statusOf := func(task string) string {
		t.Helper()
		var status string
		if err := pool.QueryRowContext(ctx, "SELECT status FROM export_task WHERE task_no=?", task).Scan(&status); err != nil {
			t.Fatal(err)
		}
		return status
	}

	past := time.Now().Add(-time.Hour)
	broken := create("completed", past)
	// 先填满首批：故障项和 999 个有效项。最后创建的任务只能在第二批被扫描到。
	prefix := "EXP" + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", ""))[:28]
	_, err = pool.ExecContext(ctx, `INSERT INTO export_task (task_no,resource,status,requested_by,expires_at)
        WITH RECURSIVE slots(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM slots WHERE n<999)
        SELECT CONCAT(?,LPAD(HEX(n),4,'0')), 'stations','completed',1,? FROM slots`, prefix, past)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec("DELETE FROM export_task WHERE task_no BETWEEN ? AND ?", prefix+"0001", prefix+"03E7"); err != nil {
			t.Error(err)
		}
	})
	good := create("completed", past)
	obstacle := filepath.Join(dir.Path(), "v1", broken+".csv")
	if err := os.MkdirAll(obstacle, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(obstacle, "child"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cleanupBatch(ctx, pool, dir); err == nil {
		t.Fatal("应记录单项清理失败")
	}
	if statusOf(broken) != "completed" || statusOf(good) != "expired" {
		t.Fatal("失败的任务阻塞后续项")
	}
	if err := os.RemoveAll(obstacle); err != nil {
		t.Fatal(err)
	}
	if err := cleanupBatch(ctx, pool, dir); err != nil {
		t.Fatal(err)
	}
	if statusOf(broken) != "expired" {
		t.Fatal("故障解除后未回收")
	}
}
