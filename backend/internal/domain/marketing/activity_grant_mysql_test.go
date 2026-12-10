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

func TestActivityRulesShareTemplateQuotaWithoutSharingOwnQuotaMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过活动发券真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := mysql.Connect(ctx, dsn, mysql.DefaultPoolLimits(), mysql.IsolationRepeatableRead)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	ctx, err = mysql.EnsureContext(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	rollback := errors.New("回滚活动额度夹具")
	err = db.Transaction(ctx, func(ctx context.Context) error {
		now := time.Now().UTC()
		key := uuid.NewString()
		couponID, err := InsertCouponCtx(ctx, CouponEntity{
			Name: "活动发券模板 " + key, DiscountType: "amount", DiscountValueCents: new(int64(20)),
			ValidHours: 1, TotalQuota: 3, PerUserQuota: 2,
		})
		if err != nil {
			return err
		}
		ruleIDs := make([]uint64, 0, 2)
		for _, label := range []string{"甲", "乙"} {
			id, err := InsertActivityCtx(ctx, ActivityWriteRequest{
				Name: "活动 " + label + key, TriggerType: "threshold_redeem", CouponID: couponID, ThresholdCents: 808081,
				MaxGrants: 1, PerUserLimit: 1, Status: "active", StartAt: now.Add(-time.Hour), EndAt: now.Add(time.Hour),
			})
			if err != nil {
				return err
			}
			ruleIDs = append(ruleIDs, id)
		}
		const recipient, other = 904_000_000_000_000_081, 904_000_000_000_000_082
		for _, event := range []string{key, key, key + "-new"} {
			if err := GrantForCtx(ctx, "threshold_redeem", recipient, event, 808081, now); err != nil {
				return err
			}
		}
		for _, id := range ruleIDs {
			total, err := db.Table("coupon_grant").WhereEq("coupon_id", couponID).WhereEq("activity_rule_id", id).Count(ctx)
			if err != nil || total != 1 {
				t.Fatalf("共用模板的每条规则应各发一张，规则 %d 发放 %d，错误 %v", id, total, err)
			}
		}
		if err := db.Table("coupon_grant").Insert(ctx, db.Values{"coupon_id": couponID, "user_id": other,
			"grant_source": "manual", "expired_at": now.Add(time.Hour)}); err != nil {
			return err
		}
		if _, err := db.Table("coupon_activity_rule").WhereIn("id", ruleIDs).Update(ctx, db.Values{"max_grants": 2}); err != nil {
			return err
		}
		if err := GrantForCtx(ctx, "threshold_redeem", other, key, 808081, now); err != nil {
			return err
		}
		total, err := db.Table("coupon_grant").WhereEq("coupon_id", couponID).Count(ctx)
		if err != nil || total != 3 {
			t.Fatalf("人工和活动发放应共享模板总额度，发放 %d，错误 %v", total, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
}
