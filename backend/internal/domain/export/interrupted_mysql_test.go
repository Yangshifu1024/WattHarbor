package export

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"wattharbor/internal/platform/mysql"
)

func TestInterruptedExportExpiresMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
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
	pending := create("pending", past)
	running := create("running", past)
	fresh := create("pending", time.Now().Add(time.Hour))
	target := filepath.Join(dir.Path(), "v1", running+".csv.partial")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cleanupBatch(ctx, pool, dir); err != nil {
		t.Fatal(err)
	}
	if statusOf(pending) != "expired" || statusOf(running) != "expired" || statusOf(fresh) != "pending" {
		t.Fatal("过期状态不正确")
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("遗留临时文件未清理", err)
	}
}
