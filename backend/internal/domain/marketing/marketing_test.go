package marketing

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"go.laravel.com/db"
	_ "modernc.org/sqlite"

	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

func openMarketingTestDB(t *testing.T) (context.Context, *sql.DB) {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	ddls := []string{
		`CREATE TABLE user (id INTEGER PRIMARY KEY, status TEXT NOT NULL, deleted_at TEXT NULL)`,
		`CREATE TABLE coupon (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL,
			discount_type TEXT NOT NULL,
			discount_value_cents INTEGER NULL,
			discount_percent TEXT NULL,
			free_minutes INTEGER NULL,
			min_charge_cents INTEGER NOT NULL,
			valid_hours INTEGER NOT NULL,
			total_quota INTEGER NOT NULL,
			per_user_quota INTEGER NOT NULL,
			status TEXT NOT NULL DEFAULT 'active',
			start_at TEXT NULL,
			end_at TEXT NULL,
			deleted_at TEXT NULL
		)`,
		`CREATE TABLE coupon_activity_rule (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL,
			trigger_type TEXT NOT NULL,
			coupon_id INTEGER NOT NULL,
			inviter_coupon_id INTEGER NULL,
			threshold_cents INTEGER NOT NULL DEFAULT 0,
			max_grants INTEGER NOT NULL DEFAULT 0,
			per_user_limit INTEGER NOT NULL DEFAULT 1,
			status TEXT NOT NULL DEFAULT 'active',
			start_at TEXT NOT NULL,
			end_at TEXT NOT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			deleted_at TEXT NULL
		)`,
		`CREATE TABLE coupon_grant (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			coupon_id INTEGER NOT NULL,
			user_id INTEGER NOT NULL,
			grant_source TEXT NOT NULL,
			activity_rule_id INTEGER NULL,
			status TEXT NOT NULL DEFAULT 'unused',
			expired_at TEXT NOT NULL,
			source_event_id TEXT NULL UNIQUE,
			deleted_at TEXT NULL
		)`,
		`CREATE TABLE coupon_grant_request (
			request_id TEXT PRIMARY KEY,
			coupon_id INTEGER NOT NULL,
			user_id INTEGER NOT NULL,
			coupon_grant_id INTEGER NOT NULL
		)`,
		`INSERT INTO user (id, status) VALUES (1001, 'active')`,
	}
	for _, ddl := range ddls {
		if _, err := sqlDB.Exec(ddl); err != nil {
			t.Fatalf("建表失败: %v", err)
		}
	}
	laraDB, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatalf("WrapLaravelDB 失败: %v", err)
	}
	return mysql.AttachContext(context.Background(), laraDB), sqlDB
}

func TestMarketingCtxFlowAndUserQueries(t *testing.T) {
	ctx, sqlDB := openMarketingTestDB(t)
	now := dbtime.UTCMillis(time.Now())
	start := now.Add(-time.Hour)
	end := now.Add(48 * time.Hour)
	val := int64(200)

	var couponID uint64
	if err := db.Transaction(ctx, func(txCtx context.Context) error {
		var err error
		couponID, err = InsertCouponCtx(txCtx, CouponEntity{
			Name:               "满10减2",
			DiscountType:       "amount",
			DiscountValueCents: &val,
			MinChargeCents:     1000,
			ValidHours:         24,
			TotalQuota:         10,
			PerUserQuota:       2,
			Status:             "active",
			StartAt:            &start,
			EndAt:              &end,
		})
		if err != nil {
			return err
		}
		locked, err := LockCouponCtx(txCtx, couponID)
		if err != nil || locked.Name != "满10减2" {
			return errors.New("LockCouponCtx 异常")
		}
		if err := UpdateCouponNameStatusCtx(txCtx, couponID, "满10减2-改", "active"); err != nil {
			return err
		}
		gid, err := GrantCouponOrReplayCtx(txCtx, couponID, 1001, "req-manual-1")
		if err != nil || gid == 0 {
			return err
		}
		gidReplay, err := GrantCouponOrReplayCtx(txCtx, couponID, 1001, "req-manual-1")
		if err != nil || gidReplay != gid {
			return errors.New("人工发券幂等重放失败")
		}
		actID, err := InsertActivityCtx(txCtx, ActivityWriteRequest{
			Name:           "首充活动",
			TriggerType:    "first_recharge",
			CouponID:       couponID,
			ThresholdCents: 0,
			MaxGrants:      5,
			PerUserLimit:   2,
			Status:         "active",
			StartAt:        start,
			EndAt:          end,
		})
		if err != nil || actID == 0 {
			return err
		}
		if _, err := LockActivityCtx(txCtx, actID); err != nil {
			return err
		}
		usable, err := LockCouponUsabilityCtx(txCtx, []uint64{couponID})
		if err != nil || !usable[couponID] {
			return errors.New("LockCouponUsabilityCtx 异常")
		}
		aff, err := UpdateActivityCtx(txCtx, actID, ActivityWriteRequest{
			Name:           "首充活动V2",
			TriggerType:    "first_recharge",
			CouponID:       couponID,
			ThresholdCents: 0,
			MaxGrants:      5,
			PerUserLimit:   2,
			Status:         "active",
			StartAt:        start,
			EndAt:          end,
		})
		if err != nil || aff != 1 {
			return errors.New("UpdateActivityCtx 异常")
		}
		if err := GrantForCtx(txCtx, "first_recharge", 1001, "recharge:r1", 2000, now); err != nil {
			return err
		}
		// 幂等重放应直接返回 nil 而不重复发券。
		return GrantForCtx(txCtx, "first_recharge", 1001, "recharge:r1", 2000, now)
	}); err != nil {
		t.Fatalf("营销事务流异常: %v", err)
	}

	acts, aTotal, err := ListAdminActivities(ctx, sqlDB, paging.Page{Number: 1, Size: 10}, "active", "V2")
	if err != nil || aTotal != 1 || len(acts) != 1 || acts[0].GrantedCount != 1 {
		t.Fatalf("ListAdminActivities 异常: acts=%+v total=%d err=%v", acts, aTotal, err)
	}

	avail, err := ListUserAvailableCoupons(ctx, sqlDB, 1001)
	if err != nil || len(avail) != 2 {
		t.Fatalf("ListUserAvailableCoupons 异常: avail=%+v err=%v", avail, err)
	}

	cnt, err := CountUserOwnedCoupons(ctx, sqlDB, UserOwnedCouponsRequest{
		UserID:     1001,
		OnlyUsable: true,
		Now:        now,
	})
	if err != nil || cnt != 2 {
		t.Fatalf("CountUserOwnedCoupons 异常: cnt=%d err=%v", cnt, err)
	}
}
