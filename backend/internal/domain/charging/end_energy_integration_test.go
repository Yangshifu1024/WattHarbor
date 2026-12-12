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

	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

func TestEndEnergyContradictionRequiresMatchingHeartbeat(t *testing.T) {
	start := time.Now().UTC()
	end := Event{DeviceID: "D1", Port: 1, StartedAt: start, EndedAt: start.Add(time.Minute), ChargedSeconds: 60, EnergyWh: 20}
	meter, ok := NewMeasurementsForEnd(start, &end)
	if !ok {
		t.Fatal("合法结束帧应能收集计量")
	}
	heartbeat := Event{Type: "heartbeat", DeviceID: "D1", ReceivedAt: start.Add(30 * time.Second), ChargingPorts: []Reading{{Port: 2, ChargedSeconds: 30, ChargedMWh: 21_000}}}
	if !meter.Push(&heartbeat) || meter.endEnergySuspect {
		t.Fatal("其他端口的电量不能用于判定本订单异常")
	}
	heartbeat.ChargingPorts[0].Port = 1
	if meter.Push(&heartbeat) || !meter.endEnergySuspect {
		t.Fatal("时间匹配的同一端口心跳累计电量高于结束量时应转复核")
	}
}

func TestApplyEndResultSameSecondMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过同秒停机真库测试")
	}
	pool, err := mysql.Connect(t.Context(), dsn, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	ctx, err := mysql.EnsureContext(t.Context(), pool)
	if err != nil {
		t.Fatal(err)
	}
	rollback := errors.New("回滚同秒停机夹具")
	err = db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		key := uuid.NewString()
		orderNo, deviceID := "C"+key, "end-"+key
		deviceEnd := time.Now().UTC().Truncate(time.Second)
		startAt := deviceEnd.Add(275 * time.Millisecond)
		const portID = 920_000_000_000_000_021
		id, err := db.Table("charge_order").InsertGetID(ctx, db.Values{
			"order_no": orderNo, "user_id": 1, "device_id": deviceID, "port_no": 1,
			"business_status": "charging", "payment_status": "paid", "started_at": startAt,
		})
		if err != nil {
			return err
		}
		if err := db.Table("charge_start_receipt").Insert(ctx, db.Values{
			"charge_order_id": id, "command_id": key, "success": true, "port_id": portID,
		}); err != nil {
			return err
		}
		if err := db.Table("active_port_charge").Insert(ctx, db.Values{
			"port_id": portID, "device_id": deviceID, "port_no": 1, "charge_order_id": id, "user_id": 1, "started_at": startAt,
		}); err != nil {
			return err
		}
		reply := EndReply{
			OrderNo: orderNo, DeviceID: deviceID, PortNo: 1, PortID: portID, ChargeOrderID: uint64(id),
			StartCommandID: key, StopCommandID: uuid.NewString(), Meter: EndMeter{EndedAt: deviceEnd},
		}
		stale := reply
		stale.Meter.EndedAt = deviceEnd.Add(-time.Second)
		if _, err := ApplyEndResult(ctx, pool, &stale); !errors.Is(err, ErrConflict) {
			t.Fatalf("前一秒的迟到结束回执应被拒绝，实际 %v", err)
		}
		wrongCommand := reply
		wrongCommand.StartCommandID = uuid.NewString()
		if _, err := ApplyEndResult(ctx, pool, &wrongCommand); !errors.Is(err, ErrConflict) {
			t.Fatalf("同秒但不匹配启动指令的结束回执应被拒绝，实际 %v", err)
		}
		if replayed, err := ApplyEndResult(ctx, pool, &reply); err != nil || replayed {
			t.Fatalf("首次同秒结束应落库，实际 replayed=%v err=%v", replayed, err)
		}
		if replayed, err := ApplyEndResult(ctx, pool, &reply); err != nil || !replayed {
			t.Fatalf("原始设备时间应可幂等重放，实际 replayed=%v err=%v", replayed, err)
		}
		ended, err := db.Table("charge_order").WhereEq("id", id).WhereEq("business_status", "completed").Value[time.Time](ctx, "ended_at")
		if err != nil || !ended.Equal(startAt) {
			t.Fatalf("订单应完成且结束点不得早于启动，实际 %s err=%v", ended, err)
		}
		busy, err := db.Table("active_port_charge").WhereEq("port_id", portID).Exists(ctx)
		if err != nil || busy {
			t.Fatalf("结束后应释放端口，实际占用=%v err=%v", busy, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
}

func TestEndEnergyBillingIntegration(t *testing.T) {
	url := os.Getenv("TEST_MYSQL_URL")
	if url == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过结束电量真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sqlDB, err := mysql.Connect(ctx, url, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlDB.Close() }()
	conn, err := mysql.WrapLaravelDB(sqlDB, db.MySQL)
	if err != nil {
		t.Fatal(err)
	}
	ctx = mysql.AttachContext(ctx, conn)
	rollback := errors.New("回滚结束电量计费测试夹具")
	for _, tc := range []struct {
		name       string
		wh         uint32
		suspect    bool
		legacy     string
		cutoff     *time.Duration
		wantReview bool
	}{
		{name: "次大值正常计费", wh: math.MaxUint16 - 1},
		{name: "协议上限转复核", wh: math.MaxUint16, wantReview: true},
		{name: "低于有效心跳转复核", wh: 40, suspect: true, wantReview: true},
		{name: "旧版本待入账任务转复核", wh: math.MaxUint16, legacy: "staged", wantReview: true},
		{name: "旧人工金额保留历史并重新核实", wh: math.MaxUint16, legacy: "manual_amount", wantReview: true},
		{name: "旧分段通过记录保留历史并重新核实", wh: math.MaxUint16, legacy: "approved", wantReview: true},
		{name: "截止早于启动仍可核实且按零费用结算", wh: math.MaxUint16, cutoff: new(-time.Second), wantReview: true},
		{name: "截止等于启动仍可核实且按零费用结算", wh: math.MaxUint16, cutoff: new(time.Duration(0)), wantReview: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := uuid.NewString()
			orderNo := "C" + key
			err := db.Transaction(ctx, func(ctx context.Context) error {
				start := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
				end := start.Add(time.Hour)
				insert := func(table string, values db.Values) {
					t.Helper()
					if err := db.Table(table).Insert(ctx, values); err != nil {
						t.Fatalf("写入 %s 夹具失败: %v", table, err)
					}
				}
				encode := func(value any) string {
					t.Helper()
					raw, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					return string(raw)
				}
				order, err := db.Table("charge_order").InsertGetID(ctx, db.Values{
					"order_no": orderNo, "user_id": 1, "device_id": "end-energy-test", "port_no": 1,
					"business_status": "completed", "payment_status": "paid", "started_at": start, "ended_at": end,
				})
				if err != nil {
					t.Fatal(err)
				}
				id := uint64(order)
				payID, err := db.Table("payment_order").InsertGetID(ctx, db.Values{
					"order_no": "P" + key, "biz_type": "charge", "biz_id": id, "user_id": 1,
					"pay_method": "wechat", "status": "paid", "paid_cents": 6000, "total_cents": 6000,
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Table("charge_order").WhereEq("id", id).Update(ctx, db.Values{"payment_order_id": payID}); err != nil {
					t.Fatal(err)
				}
				rule := pricing.Rule{RuleID: 1, StationID: 1, Version: 1, Spec: pricing.RuleSpec{
					Mode: pricing.ModeDeviceEnergy, Scheme: &pricing.Scheme{
						Packages: []pricing.Package{{ID: 1, Mode: "energy", PriceCents: 6000}},
						Energy:   &pricing.Energy{ElectricCents: 100},
					},
				}}
				offer := pricing.Offer{ID: 1, StationID: 1, Name: "电量包", PackageID: 1, Mode: "energy", EnergyWh: 65_000, PriceCents: 6000}
				insert("charge_order_pricing", db.Values{
					"charge_order_id": id, "payment_intent_id": key, "user_id": 1, "port_code": "end-energy-test",
					"pricing_snapshot": encode(map[string]any{"rule": rule, "offer": offer}),
				})
				insert("charge_end_receipt", db.Values{
					"charge_order_id": id, "stop_command_id": key,
					"meter_json": encode(EndMeter{ChargedWh: tc.wh, ChargedSeconds: 3600, EndedAt: end, EnergySuspect: tc.suspect}),
				})
				insert("charge_billing_job", db.Values{"charge_order_id": id})
				if tc.cutoff != nil {
					insert("charge_billing_cutoff", db.Values{
						"charge_order_id": id, "cutoff_at": start.Add(*tc.cutoff), "reason": "user_stop",
					})
				}
				if tc.legacy != "" {
					old, err := ReadOriginalSourceCtx(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					old.SuspectEndEnergyWh = nil
					insert("manual_fee_review", db.Values{
						"charge_order_id": id, "order_no": orderNo, "reason": meterReviewReason,
						"energy_wh": tc.wh, "created_month": "2026-12", "source_json": encode(old),
					})
					items, _, err := ListMeterReviews(ctx, sqlDB, paging.Page{Number: 1, Size: 10}, "pending", orderNo, scope.DataScope{Unrestricted: true})
					var shown struct {
						SuspectEndEnergyWh *uint32 `json:"suspect_end_energy_wh"`
					}
					if err != nil || len(items) != 1 || items[0].Reason != endEnergyReviewReason ||
						json.Unmarshal(items[0].Source, &shown) != nil || shown.SuspectEndEnergyWh == nil ||
						*shown.SuspectEndEnergyWh != tc.wh {
						t.Fatalf("已有待审任务应从原始结束回执展示异常电量: items=%+v err=%v", items, err)
					}
					if tc.legacy == "approved" {
						insert("charge_meter_review", db.Values{
							"request_id": uuid.NewString(), "charge_order_id": id, "original_json": encode(old),
							"corrected_json": encode(old), "reason": "旧版按设备读数核实", "status": "approved",
							"first_reviewer_id": 100, "second_reviewer_id": 101,
						})
					}
					if tc.legacy == "manual_amount" {
						requestID := uuid.NewString()
						insert("charge_manual_settlement", db.Values{
							"charge_order_id": id, "request_id": requestID, "actor_id": 100,
							"electric_cents": 100, "service_cents": 200, "reason": "旧版人工直定费用",
						})
						if err := applyManualSettlementValue(old, sourceManualEntity{RequestID: requestID, ElectricCents: 100, ServiceCents: 200}); err != nil {
							t.Fatal(err)
						}
					}
					fee, err := old.CalculateFee()
					if err != nil {
						t.Fatal(err)
					}
					if err := freezeBillingCalculationCtx(ctx, old, rule, fee); err != nil {
						t.Fatal(err)
					}
					if delivered, err := applyFeeDelivery(ctx, id); err != nil || delivered {
						t.Fatalf("旧任务应转复核并停止入账: delivered=%v err=%v", delivered, err)
					}
				} else if err := prepareOneCtx(ctx, id, 0); err != nil {
					t.Fatal(err)
				}

				checkCount := func(table string, want int) {
					t.Helper()
					n, err := db.Table(table).WhereEq("charge_order_id", id).Count(ctx)
					if err != nil || n != want {
						t.Fatalf("%s 应有 %d 条，实际 %d: %v", table, want, n, err)
					}
				}
				if tc.wantReview {
					checkCount("charge_fee_receipt", 0)
					checkCount("fee_delivery", 0)
					checkCount("manual_fee_review", 1)
					raw, err := db.Table("manual_fee_review").WhereEq("charge_order_id", id).Value[[]byte](ctx, "source_json")
					var queued Source
					if err != nil || json.Unmarshal(raw, &queued) != nil || queued.SuspectEndEnergyWh == nil ||
						*queued.SuspectEndEnergyWh != tc.wh {
						t.Fatalf("待审快照应包含原始异常电量: source=%s err=%v", raw, err)
					}
					status, err := lockBillingJobStatusCtx(ctx, id)
					if err != nil || status != "manual_review" {
						t.Fatalf("异常结束电量应进入复核: status=%q err=%v", status, err)
					}
					if _, _, err := ResolveManualAmountCtx(ctx, ManualAmount{
						ChargeOrderID: id, RequestID: uuid.NewString(), ActorID: 1, ElectricCents: 6000, Reason: "测试跳过实测",
					}); !errors.Is(err, ErrConflict) {
						t.Fatalf("异常电量不能跳过实测复核: %v", err)
					}
					first, err := db.Table("admin_user").InsertGetID(ctx, db.Values{
						"username": key + "-finance", "role_id": 4, "password_hash": "测试占位符",
					})
					if err != nil {
						t.Fatal(err)
					}
					proposal, _, err := ProposeMeterReviewCtx(ctx, id, uint64(first), Proposal{
						RequestID: uuid.NewString(), Reason: "实际电表核对",
						ProposedSegments: []pricing.MeterSegment{{StartedAt: start, EndedAt: end, EnergyWh: 70_000}},
					})
					if err != nil {
						t.Fatal(err)
					}
					approve := true
					if _, err := DecideMeterReviewCtx(ctx, id, uint64(first)+1, Decision{ReviewID: proposal.ID, Approve: &approve}); err != nil {
						t.Fatal(err)
					}
					corrected, err := ReadSourceCtx(ctx, id)
					if err != nil || corrected.Meter.ChargedWh != 70_000 || corrected.SuspectEndEnergyWh != nil {
						t.Fatalf("确认后应重放人工核实电量: %+v %v", corrected, err)
					}
					fee, err := corrected.CalculateFee()
					expectedFee := int64(6000)
					if tc.cutoff != nil {
						expectedFee = 0
					}
					if err != nil || fee.TotalCents != expectedFee {
						t.Fatalf("应使用核实值并保留预付封顶: %+v %v", fee, err)
					}
					if err := prepareOneCtx(ctx, id, 2); err != nil {
						t.Fatal(err)
					}
					if delivered, err := applyFeeDelivery(ctx, id); err != nil || !delivered {
						t.Fatalf("核实后应完成费用入账: delivered=%v err=%v", delivered, err)
					}
					checkCount("charge_fee_receipt", 1)
					if tc.cutoff != nil {
						refundCents, err := db.Table("refund_record").WhereEq("payment_order_id", payID).
							WhereEq("status", "pending").Value[int64](ctx, "refund_cents")
						if err != nil || refundCents != 6000 {
							t.Fatalf("零费用核实后应排期退回全部预付，实际 %d，错误 %v", refundCents, err)
						}
					}
					if tc.legacy == "approved" {
						checkCount("charge_meter_review", 2)
					}
					if tc.legacy == "manual_amount" {
						checkCount("charge_manual_settlement", 1)
					}
					energy, err := db.Table("charge_order").WhereEq("id", id).Value[string](ctx, "charged_kwh")
					if err != nil || energy != "70.0000" {
						t.Fatalf("账单读取的订单电量应更新: energy=%q err=%v", energy, err)
					}
				} else {
					checkCount("fee_delivery", 1)
					checkCount("manual_fee_review", 0)
					if delivered, err := applyFeeDelivery(ctx, id); err != nil || !delivered {
						t.Fatalf("次大值应正常入账: delivered=%v err=%v", delivered, err)
					}
					checkCount("charge_fee_receipt", 1)
				}
				return rollback
			})
			if !errors.Is(err, rollback) {
				t.Fatalf("结算测试事务异常: %v", err)
			}
			count, err := db.Table("charge_order").WhereEq("order_no", orderNo).Count(ctx)
			if err != nil || count != 0 {
				t.Fatalf("结算夹具回滚失败: count=%d err=%v", count, err)
			}
		})
	}
}
