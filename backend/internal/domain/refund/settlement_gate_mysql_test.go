package refund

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

func TestRefundSettlementWaitDoesNotConsumeAttemptMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过退款结算闸门真库测试")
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
	rollback := errors.New("回滚退款等待夹具")
	err = db.Transaction(ctx, func(ctx context.Context) error {
		save := func(table string, values db.Values) uint64 {
			t.Helper()
			id, err := db.Table(table).InsertGetID(ctx, values)
			if err != nil {
				t.Fatalf("插入 %s 失败: %v", table, err)
			}
			return uint64(id)
		}
		key := uuid.NewString()
		now := time.Now().UTC()
		order := save("charge_order", db.Values{"order_no": "C" + key, "user_id": 87, "port_no": 1, "device_id": "issue87",
			"business_status": "completed", "payment_status": "paid", "started_at": now.Add(-time.Hour), "ended_at": now})
		payment := save("payment_order", db.Values{"order_no": "P" + key, "user_id": 87, "biz_type": "charge", "biz_id": order,
			"pay_method": "wechat", "status": "paid", "paid_cents": 100, "total_cents": 100, "wechat_transaction_id": "W" + key})
		if err := db.Table("charge_prepay").Insert(ctx, db.Values{"payment_order_id": payment, "params_json": `{"provider":"wechat"}`}); err != nil {
			return err
		}
		for _, state := range []struct {
			status   string
			attempts uint32
		}{{"pending", 0}, {"processing", 7}} {
			number := "R" + uuid.NewString()
			id := save("refund_record", db.Values{"refund_no": number, "payment_order_id": payment, "user_id": 87, "biz_type": "charge",
				"biz_id": order, "refund_cents": 20, "execution_policy": "automatic", "status": state.status, "retry_count": state.attempts})
			claim, eligible, err := claimRefundCtx(ctx, id, "wechat")
			unknown := state.status == "processing"
			if err != nil || eligible != unknown || (unknown && (!claim.queryOnly || claim.request.RefundNo != number)) {
				t.Fatalf("等待结算只允许按原单号查询已尝试的退款，实际 %+v %t %v", claim, eligible, err)
			}
			saved, err := loadRefundRowCtx(ctx, id, true)
			if err != nil || saved.attempts != state.attempts || saved.ready || saved.status != state.status {
				t.Fatalf("等待时不能消耗尝试次数或改状态: %+v %v", saved, err)
			}
			seconds, err := db.SelectOne[int64](ctx,
				"SELECT TIMESTAMPDIFF(SECOND,UTC_TIMESTAMP(3),next_attempt_at) FROM refund_record WHERE id=?", id)
			if err != nil || seconds < 50 || seconds > 60 {
				t.Fatalf("等待结算只应延后一分钟，实际 %d 秒，错误 %v", seconds, err)
			}
			if unknown {
				if err := db.Table("charge_fee_receipt").Insert(ctx, db.Values{
					"charge_order_id": order, "calculation_no": "B" + key, "result_json": "{}",
				}); err != nil {
					return err
				}
				if _, err := db.Table("refund_record").WhereEq("id", id).Update(ctx, db.Values{"next_attempt_at": now.Add(-time.Minute)}); err != nil {
					return err
				}
				after, ok, err := claimRefundCtx(ctx, id, "wechat")
				if err != nil || !ok || after.queryOnly || after.request.RefundNo != number {
					t.Fatalf("结算后应以原单号继续正常领取: %+v %t %v", after, ok, err)
				}
			}
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
}
