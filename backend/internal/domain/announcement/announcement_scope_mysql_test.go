package announcement

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

func TestScopedAnnouncementsRequireEveryTargetMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过后台公告范围真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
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
	rollback := errors.New("回滚公告范围夹具")
	err = db.Transaction(ctx, func(ctx context.Context) error {
		const actor, allowed = 9007199254741040, 9007199254741041
		if err := db.Table("admin_user").Insert(ctx, db.Values{
			"id": actor, "username": "announcement-scope-test", "password_hash": "synthetic-test",
		}); err != nil {
			return err
		}
		err := db.Table("admin_data_scope").Insert(ctx, db.Values{"admin_user_id": actor, "scope_type": "station", "scope_id": allowed, "created_by": actor})
		if err != nil {
			return err
		}
		ds, err := scope.ReadCtx(ctx, actor)
		if err != nil {
			return err
		}
		now := time.Now().UTC().Add(-time.Hour)
		local := PublishRequest{Title: "范围内", Content: "站点公告", Scope: "station", TargetIDs: new([]string{"9007199254741041"})}
		localID, err := local.InsertCtx(ctx, actor, now)
		if err != nil {
			return err
		}
		mixed := PublishRequest{Title: "部分越界", Content: "站点公告", Scope: "station",
			TargetIDs: new([]string{"9007199254741041", "9007199254741042"})}
		mixedID, err := mixed.InsertCtx(ctx, actor, now)
		if err != nil {
			return err
		}
		for _, visible := range []scope.DataScope{ds, {Unrestricted: true}} {
			items, count, err := ListAdminCtx(ctx, AdminListRequest{Page: paging.Page{Number: 1, Size: 100}, DataScope: visible})
			if err != nil || !slices.ContainsFunc(items, func(a Admin) bool { return a.ID == localID }) {
				t.Fatalf("范围内公告应可见，得到 %d 条，错误 %v", count, err)
			}
			mixedVisible := slices.ContainsFunc(items, func(a Admin) bool { return a.ID == mixedID })
			if mixedVisible != visible.Unrestricted {
				t.Fatalf("公告的所有目标应满足范围，实际越界公告可见=%t", mixedVisible)
			}
		}
		if _, err := LockAdminCtx(ctx, mixedID, ds); !db.IsNotFound(err) {
			t.Fatalf("部分越界的公告不能通过写入口锁取: %v", err)
		}
		if _, err := LockAdminCtx(ctx, localID, ds); err != nil {
			return err
		}
		local.Title = "已编辑"
		if err := UpdateAdminCtx(ctx, localID, &local, now); err != nil {
			return err
		}
		if err := UpdateAdminCtx(ctx, localID, nil, time.Time{}); err != nil {
			return err
		}
		saved, err := LockAdminCtx(ctx, localID, ds)
		if err != nil || saved.Status != "expired" || saved.Title != "已编辑" || saved.CreatedBy != actor {
			t.Fatalf("范围内公告应可编辑、下线并保留创建人: %+v %v", saved, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
}
