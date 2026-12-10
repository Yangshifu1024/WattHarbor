package charging

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/platform/mysql"
)

func TestZeroAmountRequiresIndependentFinancialApprovalMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过免单复核真库测试")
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
	rollback := errors.New("回滚免单复核夹具")
	err = db.Transaction(ctx, func(ctx context.Context) error {
		save := func(table string, values db.Values) uint64 {
			t.Helper()
			id, err := db.Table(table).InsertGetID(ctx, values)
			if err != nil {
				t.Fatalf("插入 %s 失败: %v", table, err)
			}
			return uint64(id)
		}
		encode := func(value any) string {
			t.Helper()
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			return string(raw)
		}
		role, err := db.Table("role").WhereEq("active_code", "customer_finance").Value[uint64](ctx, "id")
		if err != nil {
			return err
		}
		actor := save("admin_user", db.Values{"username": "first87-" + uuid.NewString(), "role_id": role, "password_hash": "fixture"})
		reviewer := save("admin_user", db.Values{"username": "second87-" + uuid.NewString(), "role_id": role, "password_hash": "fixture"})
		key := uuid.NewString()
		start := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
		end := start.Add(time.Hour)
		orderID := save("charge_order", db.Values{
			"order_no": "C" + key, "user_id": 87, "device_id": "issue87-meter", "port_no": 1, "started_at": start,
			"ended_at": end, "business_status": "completed", "payment_status": "paid",
		})
		paymentID := save("payment_order", db.Values{"order_no": "P" + key, "biz_type": "charge", "biz_id": orderID,
			"user_id": 87, "pay_method": "wechat", "status": "paid", "total_cents": 600, "paid_cents": 600})
		if _, err := db.Table("charge_order").WhereEq("id", orderID).Update(ctx, db.Values{"payment_order_id": paymentID}); err != nil {
			return err
		}
		rule := pricing.Rule{RuleID: 1, StationID: 1, Version: 1, Spec: pricing.RuleSpec{
			Mode: pricing.ModeDeviceEnergy, Scheme: &pricing.Scheme{
				Packages: []pricing.Package{{ID: 1, Mode: "energy", PriceCents: 600}},
				Energy:   &pricing.Energy{ElectricCents: 100},
			},
		}}
		offer := pricing.Offer{ID: 1, StationID: 1, Name: "电量包", PackageID: 1, Mode: "energy", EnergyWh: 1000, PriceCents: 600}
		save("charge_order_pricing", db.Values{"charge_order_id": orderID, "payment_intent_id": key, "user_id": 87,
			"port_code": "issue87", "pricing_snapshot": encode(map[string]any{"rule": rule, "offer": offer})})
		save("charge_end_receipt", db.Values{"charge_order_id": orderID, "stop_command_id": key,
			"meter_json": encode(EndMeter{ChargedWh: 1000, ChargedSeconds: 3600, EndedAt: end})})
		save("charge_billing_job", db.Values{"charge_order_id": orderID, "status": "manual_review"})
		amount := ManualAmount{ChargeOrderID: orderID, ActorID: actor, RequestID: uuid.NewString(), Reason: "设备故障申请免单"}
		if result, changed, err := ResolveManualAmountCtx(ctx, amount); err != nil || !changed || result.Queued || !result.AwaitingReview {
			t.Fatalf("首次提交只能进入复核: %+v %t %v", result, changed, err)
		}
		if result, changed, err := ResolveManualAmountCtx(ctx, amount); err != nil || changed || !result.AwaitingReview {
			t.Fatalf("重复提案应重放: %+v %t %v", result, changed, err)
		}
		review, err := db.SelectOne[reviewRowEntity](ctx, selectReviewCols+" WHERE request_id=?", amount.RequestID)
		if err != nil {
			return err
		}
		decision := Decision{ReviewID: review.ID, Approve: new(true)}
		if _, err := DecideMeterReviewCtx(ctx, orderID, actor, decision); !errors.Is(err, ErrConflict) {
			t.Fatalf("发起人不能审核免单: %v", err)
		}
		if exists, err := db.Table("charge_manual_settlement").WhereEq("charge_order_id", orderID).Exists(ctx); err != nil || exists {
			t.Fatalf("独立审核前不得生成免单记录: %t %v", exists, err)
		}
		approved, err := DecideMeterReviewCtx(ctx, orderID, reviewer, decision)
		if err != nil || approved == nil || !approved.ZeroAmount {
			t.Fatalf("独立财务可核准免单: %+v %v", approved, err)
		}
		if result, changed, err := ResolveManualAmountCtx(ctx, amount); err != nil || changed || !result.Queued || result.AwaitingReview {
			t.Fatalf("审批后必须重放真实结算状态: %+v %t %v", result, changed, err)
		}
		if err := prepareOneCtx(ctx, orderID, 1); err != nil {
			return err
		}
		if delivered, err := applyFeeDelivery(ctx, orderID); err != nil || !delivered {
			t.Fatalf("核准的免单应可完成结算: %t %v", delivered, err)
		}
		refunded, err := db.Table("refund_record").WhereEq("payment_order_id", paymentID).Value[int64](ctx, "refund_cents")
		if err != nil || refunded != 600 {
			t.Fatalf("免单批准后应排期退回全部实付 600 分: %d %v", refunded, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
}
