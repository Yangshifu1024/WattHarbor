package adminapi

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/platform/mysql"
)

func TestAdministrativeScopeAndRoleSerializeMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过并发撤权与范围测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, err := mysql.Connect(ctx, dsn, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	ctx, err = mysql.EnsureContext(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	const waits = `SELECT COUNT(*) FROM performance_schema.data_lock_waits w
		JOIN performance_schema.data_locks l ON l.ENGINE_LOCK_ID=w.REQUESTING_ENGINE_LOCK_ID
		JOIN performance_schema.threads t ON t.THREAD_ID=w.REQUESTING_THREAD_ID
		WHERE l.OBJECT_SCHEMA=DATABASE() AND l.OBJECT_NAME='admin_user' AND l.INDEX_NAME='PRIMARY'
		AND l.LOCK_TYPE='RECORD' AND l.LOCK_DATA=?
		AND REPLACE(t.PROCESSLIST_INFO,CHAR(96),'') REGEXP ?`
	var n int
	if err := pool.QueryRowContext(ctx, waits, 0, "").Scan(&n); err != nil {
		var denied *driver.MySQLError
		if errors.As(err, &denied) && denied.Number == 1142 {
			t.Skip("隔离库账号未获 performance_schema 锁观测权限")
		}
		t.Fatal(err)
	}
	waitFor := func(t *testing.T, id uint64, statement string) {
		t.Helper()
		until := time.Now().Add(4 * time.Second)
		for {
			if err := pool.QueryRowContext(ctx, waits, id, statement).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n > 0 {
				return
			}
			if time.Now().After(until) {
				t.Fatalf("预期 %s 等待管理员主键 %d", statement, id)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	financeID, err := db.Table("role").WhereEq("active_code", string(rbac.CustomerFinance)).Value[uint64](ctx, "id")
	if err != nil {
		t.Fatal(err)
	}
	csID, err := db.Table("role").WhereEq("active_code", string(rbac.CustomerCS)).Value[uint64](ctx, "id")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := db.Table("admin_user").InsertGetID(ctx, db.Values{"username": "issue79-" + uuid.NewString(),
		"password_hash": "fixture", "role_id": financeID, "auth_version": 1})
	if err != nil {
		t.Fatal(err)
	}
	remove := func(table string, id int64) {
		t.Helper()
		if _, err := pool.ExecContext(ctx, "DELETE FROM "+table+" WHERE id=?", id); err != nil {
			t.Error(err)
		}
	}
	defer remove("admin_user", actor)

	t.Run("首次缩小范围等待当前写事务", func(t *testing.T) {
		gate, err := pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var workers sync.WaitGroup
		var inserted sql.Result
		var insertErr error
		defer func() {
			_ = gate.Rollback()
			workers.Wait()
			if inserted != nil {
				if id, err := inserted.LastInsertId(); err == nil {
					remove("admin_data_scope", id)
				}
			}
		}()
		var id uint64
		if err := gate.QueryRowContext(ctx, "SELECT id FROM admin_user WHERE id=? FOR UPDATE", actor).Scan(&id); err != nil {
			t.Fatal(err)
		}
		workers.Go(func() {
			inserted, insertErr = pool.ExecContext(ctx,
				"INSERT INTO admin_data_scope (admin_user_id,scope_type,scope_id,created_by) VALUES (?,'station',79,?)", actor, actor)
		})
		waitFor(t, uint64(actor), "INSERT INTO admin_data_scope[[:space:]]")
		if err := gate.Commit(); err != nil {
			t.Fatal(err)
		}
		workers.Wait()
		if insertErr != nil || inserted == nil {
			t.Fatalf("原事务结束后应完成范围变更: %v", insertErr)
		}
	})

	t.Run("在途旧角色在持锁复核中被拒绝", func(t *testing.T) {
		gate, err := pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var workers sync.WaitGroup
		defer func() { _ = gate.Rollback(); workers.Wait() }()
		if _, err := gate.ExecContext(ctx, "UPDATE admin_user SET role_id=? WHERE id=?", csID, actor); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		stale := &identity.AdminProfile{ID: uint64(actor), RoleID: financeID, Role: string(rbac.CustomerFinance), AuthVersion: 1}
		workers.Go(func() {
			done <- db.Transaction(ctx, func(ctx context.Context) error {
				_, err := identity.LockManagementProfileCtx(ctx, stale, rbac.PermInvoiceReview)
				return err
			})
		})
		waitFor(t, uint64(actor), "FROM admin_user[[:space:]]")
		if err := gate.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, identity.ErrPermission) {
			t.Fatalf("锁内应按已撤销的权限拒绝审核，实际 %v", err)
		}
	})
}
