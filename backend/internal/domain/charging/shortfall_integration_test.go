package charging

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/platform/mysql"
)

func TestBillingShortfallReviewMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过计费短缺真库测试")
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
	rollback := errors.New("回滚计费短缺测试夹具")
	for _, tc := range []struct {
		name                             string
		refunded, expectedFinalShortfall int64
		discount                         int64
		oldManualReview                  bool
		badFrozen                        string
	}{
		{name: "剩余实付不足先转复核", refunded: 800, expectedFinalShortfall: 300},
		{name: "短缺且有优惠时按实付发券", refunded: 800, expectedFinalShortfall: 200, discount: 100},
		{name: "已待审的旧投递转为等待财务", oldManualReview: true},
		{name: "错误的冻结身份转复核", badFrozen: "identity"},
		{name: "相邻的大整数用户编号转复核", badFrozen: "user"},
		{name: "缺少计算编号转复核", badFrozen: "calculation"},
		{name: "足额预付仍正常结算"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := uuid.NewString()
			orderNo := "C" + key
			err := db.Transaction(ctx, func(ctx context.Context) error {
				save := func(table string, values db.Values) uint64 {
					t.Helper()
					id, err := db.Table(table).InsertGetID(ctx, values)
					if err != nil {
						t.Fatalf("写入 %s 夹具失败: %v", table, err)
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
				start := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
				end := start.Add(time.Hour)
				const userID = 918507155613548760
				id := save("charge_order", db.Values{
					"order_no": orderNo, "user_id": userID, "device_id": "I60-DEVICE", "port_no": 1,
					"business_status": "completed", "payment_status": "paid", "started_at": start, "ended_at": end,
					"discount_cents": tc.discount,
				})
				payStatus := "paid"
				if tc.refunded > 0 {
					payStatus = "partial_refunded"
				}
				payID := save("payment_order", db.Values{
					"order_no": "P" + key, "biz_type": "charge", "biz_id": id, "user_id": userID,
					"pay_method": "wechat", "status": payStatus, "paid_cents": 1000,
					"total_cents": 1000, "refunded_cents": tc.refunded,
				})
				if _, err := db.Table("charge_order").WhereEq("id", id).
					Update(ctx, db.Values{"payment_order_id": payID, "payment_status": payStatus}); err != nil {
					t.Fatal(err)
				}
				rule := pricing.Rule{RuleID: 1, StationID: 1, Version: 1, Spec: pricing.RuleSpec{
					Mode: pricing.ModeDeviceEnergy, Scheme: &pricing.Scheme{
						Packages: []pricing.Package{{ID: 1, Mode: "energy", PriceCents: 1000}},
						Energy:   &pricing.Energy{ElectricCents: 100},
					},
				}}
				offer := pricing.Offer{ID: 1, StationID: 1, Name: "短缺测试电量包", PackageID: 1, Mode: "energy", EnergyWh: 10000, PriceCents: 1000}
				save("charge_order_pricing", db.Values{
					"charge_order_id": id, "payment_intent_id": key, "user_id": userID, "port_code": "energy-shortfall-test",
					"pricing_snapshot": encode(map[string]any{"rule": rule, "offer": offer}),
				})
				save("charge_end_receipt", db.Values{
					"charge_order_id": id, "stop_command_id": key,
					"meter_json": encode(EndMeter{EndedAt: end, ChargedWh: 5000, ChargedSeconds: 3600}),
				})
				save("charge_billing_job", db.Values{"charge_order_id": id})
				if err := prepareOneCtx(ctx, id, 0); err != nil {
					t.Fatal(err)
				}
				var lowThreshold, highThreshold uint64
				if tc.discount > 0 {
					addCoupon := func(cents int64) uint64 {
						couponID := save("coupon", db.Values{"name": "短缺测试优惠券", "discount_type": "amount", "discount_value_cents": 1})
						first := time.Now().UTC().Add(-time.Hour)
						save("coupon_activity_rule", db.Values{
							"name": "短缺发券门槛", "trigger_type": "threshold_redeem", "coupon_id": couponID,
							"threshold_cents": cents, "start_at": first, "end_at": first.Add(2 * time.Hour),
						})
						return couponID
					}
					lowThreshold, highThreshold = addCoupon(200), addCoupon(250)
				}
				switch tc.badFrozen {
				case "identity":
					if _, err := db.Exec(ctx, `UPDATE fee_delivery SET payload_json=JSON_SET(payload_json,
						'$.source.charge_order_id', ?) WHERE charge_order_id=?`, id+1, id); err != nil {
						t.Fatal(err)
					}
				case "user":
					raw, err := db.Table("fee_receipt").WhereEq("charge_order_id", id).Value[[]byte](ctx, "source_json")
					if err != nil {
						t.Fatal(err)
					}
					var changed Source
					if err := json.Unmarshal(raw, &changed); err != nil {
						t.Fatal(err)
					}
					changed.UserID++
					if err := freezeBillingCalculationCtx(ctx, &changed, rule, pricing.Fee{}); !errors.Is(err, ErrConflict) {
						t.Fatalf("仅大整数用户编号不同的重复冻结应返回冲突: %v", err)
					}
					if _, err := db.Exec(ctx, `UPDATE fee_delivery SET payload_json=JSON_SET(payload_json,
                        '$.source.user_id', CAST(? AS UNSIGNED)) WHERE charge_order_id=?`, userID+1, id); err != nil {
						t.Fatal(err)
					}
				case "calculation":
					if _, err := db.Table("fee_receipt").WhereEq("charge_order_id", id).
						Update(ctx, db.Values{"calculation_id": nil}); err != nil {
						t.Fatal(err)
					}
				}
				if tc.oldManualReview {
					if _, err := db.Table("charge_billing_job").WhereEq("charge_order_id", id).
						Update(ctx, db.Values{"status": "manual_review"}); err != nil {
						t.Fatal(err)
					}
				}
				checkCount := func(table string, want int) {
					t.Helper()
					count, err := db.Table(table).WhereEq("charge_order_id", id).Count(ctx)
					if err != nil || count != want {
						t.Fatalf("%s 应有 %d 条，实际 %d: %v", table, want, count, err)
					}
				}
				waitingReview := tc.refunded > 0 || tc.oldManualReview || tc.badFrozen != ""
				if written, err := applyFeeDelivery(ctx, id); err != nil || written == waitingReview {
					t.Fatalf("投递结果异常，期待等待复核 %v，实际已入账 %v，错误 %v", waitingReview, written, err)
				}
				if waitingReview {
					checkCount("charge_fee_receipt", 0)
					checkCount("fee_delivery", 0)
					if _, err := feeDeliveryRunCtx(ctx); err != nil {
						t.Fatalf("等待财务核实时扫描不应重试旧投递: %v", err)
					}
					checkCount("charge_fee_receipt", 0)
					checkCount("manual_fee_review", 1)
					reason, err := db.Table("manual_fee_review").WhereEq("charge_order_id", id).
						WhereEq("status", "pending").Value[string](ctx, "reason")
					if err != nil || (tc.refunded > 0 && !strings.Contains(reason, "剩余实付 200 分")) {
						t.Fatalf("财务应看到待复核原因，实际 %q，错误 %v", reason, err)
					}
					queued, _, err := ResolveManualAmountCtx(ctx, ManualAmount{
						ChargeOrderID: id, RequestID: uuid.NewString(), ActorID: 99,
						ElectricCents: 500, Reason: "财务核定费用为 500 分",
					})
					if err != nil || !queued.Queued {
						t.Fatalf("财务核定后应重新排期，实际 %v，错误 %v", queued, err)
					}
					if err := prepareOneCtx(ctx, id, 2); err != nil {
						t.Fatal(err)
					}
					if written, err := applyFeeDelivery(ctx, id); err != nil || !written {
						t.Fatalf("核定费用应入账，实际 %v，错误 %v", written, err)
					}
				}
				if written, err := applyFeeDelivery(ctx, id); err != nil || written {
					t.Fatalf("重复处理应复用完成结果，实际 %v，错误 %v", written, err)
				}
				shortfall, err := db.Table("charge_fee_receipt").WhereEq("charge_order_id", id).Value[int64](ctx, "shortfall_cents")
				if err != nil || shortfall != tc.expectedFinalShortfall {
					t.Fatalf("费用回执短缺应为 %d 分，实际 %d，错误 %v", tc.expectedFinalShortfall, shortfall, err)
				}
				if err := issueBillCtx(ctx, id); err != nil {
					t.Fatal(err)
				}
				shortfall, err = db.Table("charge_bill").WhereEq("charge_order_id", id).Value[int64](ctx, "shortfall_cents")
				if err != nil || shortfall != tc.expectedFinalShortfall {
					t.Fatalf("账单短缺应为 %d 分，实际 %d，错误 %v", tc.expectedFinalShortfall, shortfall, err)
				}
				refunds := 1
				if tc.expectedFinalShortfall > 0 {
					refunds = 0
				}
				count, err := db.Table("refund_record").WhereEq("payment_order_id", payID).Count(ctx)
				if err != nil || count != refunds {
					t.Fatalf("应形成 %d 笔差额退款，实际 %d，错误 %v", refunds, count, err)
				}
				if refunds == 1 {
					cents, err := db.Table("refund_record").WhereEq("payment_order_id", payID).Value[int64](ctx, "refund_cents")
					if err != nil || cents != 500 {
						t.Fatalf("差额退款应为 500 分，实际 %d，错误 %v", cents, err)
					}
				}
				if tc.discount > 0 {
					coupons, err := db.Table("coupon_grant").WhereEq("user_id", userID).
						WhereIn("coupon_id", []uint64{lowThreshold, highThreshold}).Pluck[uint64](ctx, "coupon_id")
					if err != nil || len(coupons) != 1 || coupons[0] != lowThreshold {
						t.Fatalf("发券门槛应按剩余实付的 200 分，实际 %+v，错误 %v", coupons, err)
					}
				}
				return rollback
			})
			if !errors.Is(err, rollback) {
				t.Fatal(err)
			}
			if exists, err := db.Table("charge_order").WhereEq("order_no", orderNo).Exists(ctx); err != nil || exists {
				t.Fatalf("夹具回滚失败，实际存在 %v，错误 %v", exists, err)
			}
		})
	}
}
