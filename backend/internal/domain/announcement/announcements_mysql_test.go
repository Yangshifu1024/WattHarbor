package announcement

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/platform/mysql"
)

func TestStationAnnouncementsFilterBeforePaginationMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过公告分页真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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
	rollback := errors.New("回滚站点公告夹具")
	err = db.Transaction(ctx, func(ctx context.Context) error {
		var target uint64 = 9007199254741009
		start := time.Now().UTC().Add(-time.Hour)
		insert := func(scope string, targets any, at time.Time) uint64 {
			t.Helper()
			id, err := db.Table("announcement").InsertGetID(ctx, db.Values{
				"title": "公告范围回归", "content": "公告范围回归", "scope": scope, "target_ids": targets,
				"start_at": at, "status": "published", "created_by": 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			return uint64(id)
		}
		local := insert("station", `["9007199254741009"]`, start)
		public := insert("global", nil, start.Add(time.Second))
		for range 51 {
			insert("station", `["9007199254741010"]`, start.Add(2*time.Second))
		}
		insert("station", `[9007199254741009]`, start.Add(3*time.Second))
		insert("station", `[["9007199254741009"]]`, start.Add(3*time.Second))
		page, err := ListActiveCtx(ctx, 1, 0, &target)
		if err != nil || len(page) != 1 || page[0].ID != public {
			t.Fatalf("首页应为全局公告 %d，实际 %v，错误 %v", public, page, err)
		}
		page, err = ListActiveCtx(ctx, 1, 1, &target)
		if err != nil || len(page) != 1 || page[0].ID != local {
			t.Fatalf("第二页应为目标站点公告 %d，实际 %v，错误 %v", local, page, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
}
