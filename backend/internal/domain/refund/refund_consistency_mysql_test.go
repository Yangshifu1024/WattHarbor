package refund

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/platform/mysql"
)

func withRefundConsistencyDB(t *testing.T, test func(context.Context)) {
	t.Helper()
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过退款一致性真库测试")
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
	rollback := errors.New("回滚退款一致性夹具")
	if err := db.Transaction(ctx, func(ctx context.Context) error {
		test(ctx)
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
}

func insertRefundFixture(t *testing.T, ctx context.Context, table string, values db.Values) uint64 {
	t.Helper()
	id, err := db.Table(table).InsertGetID(ctx, values)
	if err != nil {
		t.Fatalf("写入 %s 夹具: %v", table, err)
	}
	return uint64(id)
}

func TestChannelRefundUpdatesIssuedBillOnceMySQL(t *testing.T) {
	withRefundConsistencyDB(t, func(ctx context.Context) {
		const userID = 904000000000000080
		orderID := insertRefundFixture(t, ctx, "charge_order", db.Values{
			"order_no": "C80" + uuid.NewString(), "user_id": userID, "device_id": "D80", "port_no": 1,
			"business_status": "completed", "payment_status": "paid",
		})
		paymentNo, transaction := "P80"+uuid.NewString(), "TX80"+uuid.NewString()
		paymentID := insertRefundFixture(t, ctx, "payment_order", db.Values{
			"order_no": paymentNo, "biz_type": "charge", "biz_id": orderID, "user_id": userID, "pay_method": "wechat",
			"status": "paid", "total_cents": 300, "paid_cents": 300, "wechat_transaction_id": transaction,
		})
		if _, err := db.Table("charge_order").WhereEq("id", orderID).Update(ctx, db.Values{"payment_order_id": paymentID}); err != nil {
			t.Fatal(err)
		}
		billNo := "B80" + uuid.NewString()
		insertRefundFixture(t, ctx, "charge_bill", db.Values{
			"bill_no": billNo, "charge_order_id": orderID, "payment_order_id": paymentID, "user_id": userID,
			"device_id": "D80", "port_no": 1, "total_cents": 150, "prepaid_cents": 300,
		})
		for _, amount := range []int64{100, 50} {
			number, providerID := "R80"+uuid.NewString(), "WR80"+uuid.NewString()
			id := insertRefundFixture(t, ctx, "refund_record", db.Values{
				"refund_no": number, "payment_order_id": paymentID, "user_id": userID, "biz_type": "charge",
				"biz_id": orderID, "refund_cents": amount, "status": "processing",
			})
			ref, err := loadRefundRowCtx(ctx, id, false)
			if err != nil {
				t.Fatal(err)
			}
			c := claimEntity{refund: ref, request: paychannel.RefundRequest{
				RefundNo: number, MerchantOrderNo: paymentNo, TransactionID: transaction, TotalCents: 300, RefundCents: amount,
			}}
			now := time.Now().UTC()
			for range 2 {
				if err := confirmChannelRefundCtx(ctx, c, providerID, now); err != nil {
					t.Fatal(err)
				}
			}
		}
		cents, err := db.Table("charge_bill").WhereEq("bill_no", billNo).Value[int64](ctx, "refund_cents")
		if err != nil || cents != 150 {
			t.Fatalf("两笔渠道退款累计应为 150 分，实际 %d，错误 %v", cents, err)
		}
	})
}

func TestMissingWalletRefundPaymentReleasesOnlyUnattemptedReservationMySQL(t *testing.T) {
	withRefundConsistencyDB(t, func(ctx context.Context) {
		const userID = 904000000000000081
		walletID := insertRefundFixture(t, ctx, "wallet_account", db.Values{
			"user_id": userID, "balance_cents": 300, "frozen_cents": 200,
		})
		for _, status := range []string{"pending", "processing"} {
			attempts := 0
			if status == "processing" {
				attempts = 1
			}
			id := insertRefundFixture(t, ctx, "refund_record", db.Values{
				"refund_no": "R80" + uuid.NewString(), "payment_order_id": 904000000000000089, "user_id": userID,
				"biz_type": "wallet_recharge", "biz_id": 904000000000000088, "refund_cents": 100,
				"status": status, "retry_count": attempts, "execution_policy": "automatic",
				"next_attempt_at": time.Now().UTC().Add(-time.Minute),
			})
			if err := db.Table("wallet_refund_part").Insert(ctx, db.Values{
				"refund_record_id": id, "request_id": uuid.NewString(), "wallet_account_id": walletID, "amount_cents": 100,
			}); err != nil {
				t.Fatal(err)
			}
			_, claimed, err := claimRefundCtx(ctx, id, "wechat")
			if claimed || (status == "pending" && err != nil) || (status == "processing" && !db.IsNotFound(err)) {
				t.Fatalf("异常关联退款不应领取，原状态 %s，领取 %t，错误 %v", status, claimed, err)
			}
			current, err := loadRefundRowCtx(ctx, id, false)
			if err != nil {
				t.Fatal(err)
			}
			paid, err := db.Table("wallet_refund_part").WhereEq("refund_record_id", id).Value[bool](ctx, "settled")
			want := "failed"
			if status == "processing" {
				want = status
			}
			if err != nil || current.status != want || paid != (status == "pending") {
				t.Fatalf("原状态 %s，期望 %s，实际 %s，预占结清 %t，错误 %v", status, want, current.status, paid, err)
			}
		}
		frozen, err := db.Table("wallet_account").WhereEq("id", walletID).Value[int64](ctx, "frozen_cents")
		if err != nil || frozen != 100 {
			t.Fatalf("仅应释放未提交的一笔预占，剩余 %d，错误 %v", frozen, err)
		}
	})
}
