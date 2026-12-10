package marketing

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/platform/mysql"
)

func TestManualGrantQuotaMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过人工发券真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := mysql.Connect(ctx, dsn, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	ldb, err := mysql.WrapLaravelDB(pool, db.MySQL)
	if err != nil {
		t.Fatal(err)
	}
	ctx = mysql.AttachContext(ctx, ldb)
	rollback := errors.New("回滚人工发券额度夹具")
	err = db.Transaction(ctx, func(ctx context.Context) error {
		var users []uint64
		for range 3 {
			id, err := db.Table("user").InsertGetID(ctx, db.Values{"openid": []byte(uuid.NewString())})
			if err != nil {
				t.Fatal(err)
			}
			users = append(users, uint64(id))
		}
		one := int64(1)
		couponID, err := InsertCouponCtx(ctx, CouponEntity{
			Name: "人工发券额度验证", DiscountType: "amount", DiscountValueCents: &one,
			ValidHours: 1, TotalQuota: 2, PerUserQuota: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now().UTC().Add(-time.Hour)
		if _, err := InsertActivityCtx(ctx, ActivityWriteRequest{
			Name: "验证活动发放在人工发券中仍占额度", TriggerType: "threshold_redeem", CouponID: couponID,
			ThresholdCents: 100, PerUserLimit: 1, Status: "active", StartAt: start, EndAt: start.Add(2 * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if err := GrantForCtx(ctx, "threshold_redeem", users[0], uuid.NewString(), 100, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Table("coupon_grant").WhereEq("coupon_id", couponID).WhereEq("user_id", users[0]).
			Update(ctx, db.Values{"deleted_at": db.Raw("UTC_TIMESTAMP(3)"), "status": "expired"}); err != nil {
			t.Fatal(err)
		}
		if _, err := GrantCouponOrReplayCtx(ctx, couponID, users[0], uuid.NewString()); !errors.Is(err, ErrManualGrantConflict) {
			t.Fatalf("活动和已归档券仍占个人额度: %v", err)
		}
		key := uuid.NewString()
		issued, err := GrantCouponOrReplayCtx(ctx, couponID, users[1], key)
		if err != nil || issued == 0 {
			t.Fatalf("剩余一张券应发给另一用户: id=%d err=%v", issued, err)
		}
		if replay, err := GrantCouponOrReplayCtx(ctx, couponID, users[1], key); err != nil || replay != issued {
			t.Fatalf("总额度用尽后仍应重放原请求: id=%d err=%v", replay, err)
		}
		if _, err := GrantCouponOrReplayCtx(ctx, couponID, users[2], uuid.NewString()); !errors.Is(err, ErrManualGrantConflict) {
			t.Fatalf("第三人不能超过模板总额度: %v", err)
		}
		if _, err := db.Table("coupon").WhereEq("id", couponID).Update(ctx, db.Values{"total_quota": 0}); err != nil {
			t.Fatal(err)
		}
		if _, err := GrantCouponOrReplayCtx(ctx, couponID, users[2], uuid.NewString()); err != nil {
			t.Fatalf("总额度不限时，未领取的第三人应领到券: %v", err)
		}
		count, err := db.Table("coupon_grant").WhereEq("coupon_id", couponID).Count(ctx)
		if err != nil || count != 3 {
			t.Fatalf("预期仅发三张券，实际 %d，错误 %v", count, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("真库额度测试异常: %v", err)
	}
}
