package charging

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

func TestCouponSurplusRefundUsesCashAndKeepsRedemptionMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过优惠券差额退款真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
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
	rollback := errors.New("回滚用券差额退款夹具")
	err = db.Transaction(ctx, func(ctx context.Context) error {
		const userID, orderID = 904_000_000_000_003_801, 904_000_000_000_003_802
		key := uuid.NewString()
		paymentID, err := db.Table("payment_order").InsertGetID(ctx, db.Values{
			"order_no": "P38" + key, "biz_type": "charge", "biz_id": orderID, "user_id": userID,
			"pay_method": "wechat", "total_cents": 300, "paid_cents": 300, "discount_cents": 200, "status": "paid",
		})
		if err != nil {
			return err
		}
		grant, err := db.Table("coupon_grant").InsertGetID(ctx, db.Values{
			"coupon_id": 1, "user_id": userID, "grant_source": "manual", "status": "used",
			"used_payment_order_id": paymentID, "expired_at": time.Now().UTC().Add(time.Hour),
		})
		if err != nil {
			return err
		}
		pay, err := lockBillingPaymentCtx(ctx, uint64(paymentID), orderID, userID, "wechat")
		if err != nil {
			return err
		}
		cash, err := CashRefundCents(pay.paid, pay.refunded, 410, 200)
		if err != nil {
			return err
		}
		if err := refundSurplusCtx(ctx, &Source{ChargeOrderID: orderID, UserID: userID}, key, pay, cash, nil); err != nil {
			return err
		}
		got, err := db.Table("refund_record").WhereEq("payment_order_id", paymentID).Value[int64](ctx, "refund_cents")
		if err != nil || got != 90 {
			return errors.New("实际应付 210 分、预付 300 分时必须只排期 90 分现金退款")
		}
		status, err := db.Table("coupon_grant").WhereEq("id", grant).Value[string](ctx, "status")
		if err != nil || status != "used" {
			return errors.New("部分现金退款不得退回已核销的优惠券")
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
}
