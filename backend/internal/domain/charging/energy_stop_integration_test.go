package charging

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/platform/mysql"
)

func TestEnergyStopBillingMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过停机结算真库测试")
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
	rollback := errors.New("回滚停机真库测试")
	for _, reason := range []string{"stop_request", "automatic_stop"} {
		for _, tc := range []struct {
			name, offerMode string
			mode            pricing.Mode
			tailEnergy      *uint32
			reportEnergy    uint32
			laterEnergy     uint32
			suspect         bool
			wantReview      bool
		}{
			{name: "设备电量套餐", offerMode: "energy", mode: pricing.ModeDeviceEnergy},
			{name: "平台电量零尾段", offerMode: "amount", mode: pricing.ModeServerEnergy, tailEnergy: new(uint32(0))},
			{name: "平台电量正尾段", offerMode: "amount", mode: pricing.ModeServerEnergy, tailEnergy: new(uint32(150)), wantReview: true},
			{name: "平台电量缺分段", offerMode: "amount", mode: pricing.ModeServerEnergy, wantReview: true},
			{name: "平台零跨段之后还有电量", offerMode: "amount", mode: pricing.ModeServerEnergy, tailEnergy: new(uint32(0)), laterEnergy: 200, wantReview: true},
			{name: "设备电量次大值", offerMode: "energy", mode: pricing.ModeDeviceEnergy, reportEnergy: math.MaxUint16 - 1},
			{name: "设备电量顶满", offerMode: "energy", mode: pricing.ModeDeviceEnergy, reportEnergy: math.MaxUint16, wantReview: true},
			{name: "平台电量顶满", offerMode: "amount", mode: pricing.ModeServerEnergy, reportEnergy: math.MaxUint16, tailEnergy: new(uint32(0)), wantReview: true},
			{name: "设备电量与心跳矛盾", offerMode: "energy", mode: pricing.ModeDeviceEnergy, reportEnergy: 80, suspect: true, wantReview: true},
		} {
			t.Run(reason+"/"+tc.name, func(t *testing.T) {
				key := uuid.NewString()
				orderNo := "C" + key
				err := db.Transaction(ctx, func(ctx context.Context) error {
					now, err := db.SelectOne[time.Time](ctx, "SELECT UTC_TIMESTAMP(3)")
					if err != nil {
						t.Fatal(err)
					}
					start := now.UTC().Truncate(time.Second).Add(-70 * time.Minute)
					end := start.Add(75 * time.Minute)
					plannedCutoff := start.Add(70 * time.Minute)
					save := func(table string, values db.Values) {
						t.Helper()
						if err := db.Table(table).Insert(ctx, values); err != nil {
							t.Fatalf("写入 %s 夹具失败: %v", table, err)
						}
					}
					encode := func(value any) string {
						t.Helper()
						encoded, err := json.Marshal(value)
						if err != nil {
							t.Fatal(err)
						}
						return string(encoded)
					}
					const userID uint64 = 918507155613548772
					order, err := db.Table("charge_order").InsertGetID(ctx, db.Values{
						"order_no": orderNo, "user_id": userID, "device_id": "energy-stop-test", "port_no": 1,
						"business_status": "completed", "payment_status": "paid", "started_at": start, "ended_at": end,
					})
					if err != nil {
						t.Fatal(err)
					}
					id := uint64(order)
					payment, err := db.Table("payment_order").InsertGetID(ctx, db.Values{
						"order_no": "P" + key, "biz_type": "charge", "biz_id": id, "user_id": userID,
						"pay_method": "wechat", "status": "paid", "paid_cents": 300, "total_cents": 300,
					})
					if err != nil {
						t.Fatal(err)
					}
					if _, err := db.Table("charge_order").WhereEq("id", id).Update(ctx, db.Values{"payment_order_id": payment}); err != nil {
						t.Fatal(err)
					}
					scheme := pricing.Scheme{
						Packages: []pricing.Package{{ID: 1, Mode: tc.offerMode, PriceCents: 300}},
						Energy:   &pricing.Energy{ElectricCents: 100},
						Amount: &pricing.Amount{Algorithm: pricing.ModeServerEnergy, Periods: []pricing.Period{
							{EndMinute: 1440, ElectricCents: 100},
						}},
					}
					offer := pricing.Offer{ID: 1, StationID: 1, Name: "计费截止测试", PackageID: 1, Mode: tc.offerMode, PriceCents: 300}
					if tc.mode == pricing.ModeDeviceEnergy {
						offer.EnergyWh = 3000
					}
					rule := pricing.Rule{RuleID: 1, StationID: 1, Version: 1, Spec: pricing.RuleSpec{Mode: tc.mode, Scheme: &scheme}}
					save("charge_order_pricing", db.Values{
						"charge_order_id": id, "payment_intent_id": key, "user_id": userID, "port_code": "energy-stop-test",
						"pricing_snapshot": encode(map[string]any{"rule": rule, "offer": offer}),
					})
					measured := tc.reportEnergy
					if measured == 0 {
						measured = 1000
					}
					meter := EndMeter{EndedAt: end, ChargedWh: measured, ChargedSeconds: 4500, EnergySuspect: tc.suspect}
					if tc.tailEnergy != nil {
						midpoint := start.Add(30 * time.Minute)
						meter.ChargedWh += *tc.tailEnergy
						tailEnd := end
						if tc.laterEnergy > 0 {
							tailEnd = plannedCutoff.Add(2 * time.Minute)
						}
						meter.Segments = []pricing.MeterSegment{
							{StartedAt: start, EndedAt: midpoint, EnergyWh: measured},
							{StartedAt: midpoint, EndedAt: tailEnd, EnergyWh: *tc.tailEnergy},
						}
						if tc.laterEnergy > 0 {
							meter.Segments = append(meter.Segments, pricing.MeterSegment{
								StartedAt: tailEnd, EndedAt: end, EnergyWh: tc.laterEnergy,
							})
							meter.ChargedWh += tc.laterEnergy
						}
					}
					at := &plannedCutoff
					if reason == "stop_request" {
						at = nil // 主动停机由数据库填入当前时间。
					}
					if err := insertCutoffCtx(ctx, id, at, reason, nil, nil); err != nil {
						t.Fatal(err)
					}
					cutoff, err := db.Table("charge_billing_cutoff").WhereEq("charge_order_id", id).
						Value[time.Time](ctx, "cutoff_at")
					if err != nil || !cutoff.After(start) || !cutoff.Before(end) {
						t.Fatalf("停机截止应落在会话期间，实际 %v，错误 %v", cutoff, err)
					}
					save("charge_end_receipt", db.Values{"charge_order_id": id, "stop_command_id": key, "meter_json": encode(meter)})
					save("charge_billing_job", db.Values{"charge_order_id": id})
					if err := prepareOneCtx(ctx, id, 0); err != nil {
						t.Fatal(err)
					}
					if tc.wantReview {
						review, err := db.Table("manual_fee_review").WhereEq("charge_order_id", id).Exists(ctx)
						if err != nil || !review {
							t.Fatalf("不能准确截断电量时应转复核，错误 %v", err)
						}
						if exists, err := db.Table("fee_delivery").WhereEq("charge_order_id", id).Exists(ctx); err != nil || exists {
							t.Fatalf("待复核时不应排期投递，实际 %v，错误 %v", exists, err)
						}
						return rollback
					}
					delivered, err := applyFeeDelivery(ctx, id)
					if err != nil || !delivered {
						t.Fatalf("应结算成功，实际 %v，错误 %v", delivered, err)
					}
					raw, err := db.Table("charge_fee_receipt").WhereEq("charge_order_id", id).Value[[]byte](ctx, "result_json")
					var charge frozenResultEntity
					wantCents := min(int64(measured)/10, 300)
					if err != nil || json.Unmarshal(raw, &charge) != nil || charge.TotalCents != wantCents || charge.Source == nil {
						t.Fatalf("应按计量结算 %d 分，实际 %s，错误 %v", wantCents, raw, err)
					}
					wantEnd := cutoff
					if tc.mode == pricing.ModeDeviceEnergy {
						wantEnd = end
					}
					if charge.Source.Meter.ChargedWh != measured || !charge.Source.Meter.EndedAt.Equal(wantEnd) {
						t.Fatalf("实际结算计量异常: %+v", charge.Source.Meter)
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
}
