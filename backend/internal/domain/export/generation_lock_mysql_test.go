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

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/platform/mysql"
)

// 文件生成阶段在另一连接取得共用角色锁并撤销测试账号；发布必须复核认证版本。
func TestGenerationAllowsConcurrentRevocationMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := mysql.Connect(ctx, dsn, mysql.DefaultPoolLimits(), mysql.IsolationRepeatableRead)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	user, err := pool.ExecContext(ctx, "INSERT INTO admin_user(username,password_hash,role_id) VALUES(?, 'test',1)", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	actor, err := user.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, err := pool.Exec("DELETE FROM admin_user WHERE id=?", actor)
		if err != nil {
			t.Error(err)
		}
	}()
	number := "EXP" + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", ""))
	taskRow, err := pool.ExecContext(ctx, "INSERT INTO export_task(task_no,resource,requested_by,expires_at) VALUES (?,'stations',?,UTC_TIMESTAMP(3)+INTERVAL 1 DAY)", number, actor)
	if err != nil {
		t.Fatal(err)
	}
	id, err := taskRow.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, err := pool.Exec("DELETE FROM export_task WHERE id=?", id)
		if err != nil {
			t.Error(err)
		}
	}()
	ctx, err = mysql.EnsureContext(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	task, err := GetTaskByIDCtx(ctx, uint64(id), false)
	if err != nil {
		t.Fatal(err)
	}
	res, _ := FindResource("stations")
	dir := NewDirectory(t.TempDir())
	owned, files, revoked := false, false, false
	write := func(doc *Document, ctx context.Context, stage *Directory) (string, error) {
		var role int
		lockCtx, release := context.WithTimeout(ctx, 3*time.Second)
		defer release()
		if err := pool.QueryRowContext(lockCtx, "SELECT id FROM role WHERE active_code='customer_admin' FOR UPDATE").Scan(&role); err != nil {
			t.Fatalf("生成文件时仍持有角色锁: %v", err)
		}
		if _, err := pool.ExecContext(ctx, "UPDATE admin_user SET auth_version=auth_version+1 WHERE id=?", actor); err != nil {
			t.Fatal(err)
		}
		revoked = true
		return doc.Write(ctx, stage)
	}
	err = generateExportFile(ctx, dir, &identity.AdminProfile{ID: uint64(actor)}, task, res, &owned, &files, write)
	if !revoked || !errors.Is(err, identity.ErrCredentials) || files {
		t.Fatalf("撤权后发布结果 err=%v files=%t", err, files)
	}
	if _, err := os.Stat(filepath.Join(dir.Path(), "v1", number+".csv")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("撤权后产物可见: %v", err)
	}
	// 当前登录版本可重新生成和下载。撤销该版本后同一份已完成产物不能再交付。
	active := &identity.AdminProfile{ID: uint64(actor), AuthVersion: 1}
	if err := generateExportFile(ctx, dir, active, task, res, &owned, &files, (*Document).Write); err != nil {
		t.Fatal(err)
	}
	opened, err := OpenForDownload(ctx, pool, dir, active, uint64(id))
	if err != nil {
		t.Fatal(err)
	}
	if err := opened.File.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, "UPDATE admin_user SET auth_version=auth_version+1 WHERE id=?", actor); err != nil {
		t.Fatal(err)
	}
	if denied, err := OpenForDownload(ctx, pool, dir, active, uint64(id)); denied != nil || !errors.Is(err, identity.ErrCredentials) {
		t.Fatalf("撤权后仍能下载已完成产物: %v", err)
	}
}
