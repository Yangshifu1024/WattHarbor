package charging_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/export"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/invoice"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/domain/refund"
	"wattharbor/internal/platform/mysql"
)

func TestInsuranceSettlementInvoiceDashboardAndExportMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过充电保险全链路结算/开票/看板/导出真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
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

	key := uuid.NewString()[:8]
	const (
		userID        uint64 = 906_000_000_000_019_601
		csActor       uint64 = 906_000_000_000_019_602
		finOneID      uint64 = 906_000_000_000_019_603
		finTwoID      uint64 = 906_000_000_000_019_604
		scopeAdminAID uint64 = 906_000_000_000_019_605
		scopeAdminBID uint64 = 906_000_000_000_019_606
	)

	var stationAID, stationBID uint64
	var finRoleID uint64
	var createdOrders []uint64
	var createdPayments []uint64

	if err := pool.QueryRowContext(ctx, "SELECT id FROM role WHERE active_code='customer_finance' LIMIT 1").Scan(&finRoleID); err != nil {
		t.Fatalf("读取财务角色失败: %v", err)
	}
	for _, au := range []struct {
		id   uint64
		name string
	}{{finOneID, "fin1-" + key}, {finTwoID, "fin2-" + key}, {scopeAdminAID, "scA-" + key}, {scopeAdminBID, "scB-" + key}} {
		if _, err := pool.ExecContext(ctx,
			"INSERT INTO admin_user (id, username, role_id, password_hash, status) VALUES (?, ?, ?, 'x', 'active') ON DUPLICATE KEY UPDATE status='active'",
			au.id, au.name, finRoleID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.ExecContext(ctx, "INSERT INTO `user` (id, openid, status) VALUES (?, ?, 'active') ON DUPLICATE KEY UPDATE status='active'", userID, "oi196-"+key); err != nil {
		t.Fatal(err)
	}
	sRes1, err := db.Table("station").InsertGetID(ctx, db.Values{
		"name": "INS196-A-" + key, "longitude": 121.4, "latitude": 31.2, "status": "active", "insurance_enabled": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	stationAID = uint64(sRes1)
	sRes2, err := db.Table("station").InsertGetID(ctx, db.Values{
		"name": "INS196-B-" + key, "longitude": 121.5, "latitude": 31.3, "status": "active", "insurance_enabled": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	stationBID = uint64(sRes2)

	devA := "DEV196A-" + key
	devB := "DEV196B-" + key
	for _, d := range []struct {
		id  string
		sid uint64
	}{{devA, stationAID}, {devB, stationBID}} {
		if err := db.Table("device_meta").Insert(ctx, db.Values{
			"device_id": d.id, "live_device_id": d.id, "station_id": d.sid, "vendor_id": 9196,
			"status": "enabled", "charge_mode": "server_energy", "protocol_adapter": "dc589",
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Cleanup(func() {
		c, cancelCleanup := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelCleanup()
		for _, pid := range createdPayments {
			_, _ = pool.ExecContext(c, "DELETE r FROM refund_review r JOIN refund_record rr ON rr.id=r.refund_record_id WHERE rr.payment_order_id=?", pid)
			_, _ = pool.ExecContext(c, "DELETE r FROM refund_success_receipt r JOIN refund_record rr ON rr.id=r.refund_record_id WHERE rr.payment_order_id=?", pid)
			_, _ = pool.ExecContext(c, "DELETE FROM manual_refund_request WHERE refund_no IN (SELECT refund_no FROM refund_record WHERE payment_order_id=?)", pid)
			_, _ = pool.ExecContext(c, "DELETE FROM refund_record WHERE payment_order_id=?", pid)
			_, _ = pool.ExecContext(c, "DELETE FROM charge_prepay WHERE payment_order_id=?", pid)
			_, _ = pool.ExecContext(c, "DELETE FROM coupon_redemption WHERE biz_type='charge' AND biz_id=?", pid)
		}
		for _, oid := range createdOrders {
			_, _ = pool.ExecContext(c, "DELETE ir FROM invoice_admin_review ir JOIN invoice_request iq ON iq.id=ir.invoice_request_id WHERE iq.biz_type='charge' AND iq.biz_id=?", oid)
			_, _ = pool.ExecContext(c, "DELETE FROM invoice_request WHERE biz_type='charge' AND biz_id=?", oid)
			_, _ = pool.ExecContext(c, "DELETE FROM charge_bill WHERE charge_order_id=?", oid)
			_, _ = pool.ExecContext(c, "DELETE FROM charge_fee_receipt WHERE charge_order_id=?", oid)
			_, _ = pool.ExecContext(c, "DELETE FROM charge_end_receipt WHERE charge_order_id=?", oid)
			_, _ = pool.ExecContext(c, "DELETE FROM charge_start_receipt WHERE charge_order_id=?", oid)
			_, _ = pool.ExecContext(c, "DELETE FROM charge_billing_job WHERE charge_order_id=?", oid)
			_, _ = pool.ExecContext(c, "DELETE FROM fee_delivery WHERE charge_order_id=?", oid)
			_, _ = pool.ExecContext(c, "DELETE FROM fee_receipt WHERE charge_order_id=?", oid)
			_, _ = pool.ExecContext(c, "DELETE FROM fee_calculation WHERE charge_order_id=?", oid)
			_, _ = pool.ExecContext(c, "DELETE FROM charge_event_log WHERE charge_order_id=?", oid)
			_, _ = pool.ExecContext(c, "DELETE FROM charge_order_pricing WHERE charge_order_id=?", oid)
			_, _ = pool.ExecContext(c, "DELETE FROM charge_payment_intent WHERE charge_order_id=?", oid)
			_, _ = pool.ExecContext(c, "DELETE FROM charge_order WHERE id=?", oid)
		}
		for _, pid := range createdPayments {
			_, _ = pool.ExecContext(c, "DELETE FROM payment_order WHERE id=?", pid)
		}
		_, _ = pool.ExecContext(c, "DELETE FROM device_meta WHERE device_id IN (?, ?)", devA, devB)
		_, _ = pool.ExecContext(c, "DELETE FROM admin_data_scope WHERE admin_user_id IN (?, ?)", scopeAdminAID, scopeAdminBID)
		_, _ = pool.ExecContext(c, "DELETE FROM station WHERE id IN (?, ?)", stationAID, stationBID)
		_, _ = pool.ExecContext(c, "DELETE FROM admin_user WHERE id IN (?, ?, ?, ?)", finOneID, finTwoID, scopeAdminAID, scopeAdminBID)
		_, _ = pool.ExecContext(c, "DELETE FROM `user` WHERE id=?", userID)
	})

	scheme := pricing.Scheme{
		Name:   "5元200Wh",
		Amount: &pricing.Amount{Algorithm: pricing.ModeServerRealtimePower, Periods: []pricing.Period{{EndMinute: 1440, Tiers: []pricing.Tier{{MaxWatts: 9990, ElectricCents: 100, ServiceCents: 50}}}}},
		Packages: []pricing.Package{
			{ID: 1, Name: "5元套餐", Mode: "amount", PriceCents: 500, InsuranceFeeCents: 10},
		},
		Policy:  pricing.AmountPolicy{MaxMinutes: 600, ChannelBP: 10_000},
		Display: pricing.Display{ShowFeeSplit: true, ShowFeeOnEnd: true},
	}
	ruleSpec := pricing.Rule{
		RuleID: 1, StationID: stationAID, Version: 1,
		Spec: pricing.RuleSpec{Mode: pricing.ModeServerRealtimePower, Scheme: &scheme},
	}
	offer := pricing.Offer{ID: 101, StationID: stationAID, PackageID: 1, Name: "5元套餐", Mode: "amount", PriceCents: 500, InsuranceFeeCents: 10}

	// 辅助：创建一笔直立已结算账单的订单夹具（避开设备端异步调度，直接测计费回执+账单恢复+退保+开票+看板）。
	createSettledOrder := func(dev string, sid uint64, paid, elec, svc, discount, insFee int64, endedAt time.Time) (orderID uint64, payID uint64, orderNo string) {
		t.Helper()
		suffix := uuid.NewString()[:8]
		orderNo = "C196" + suffix
		startAt := endedAt.Add(-20 * time.Minute)
		oid64, err := db.Table("charge_order").InsertGetID(ctx, db.Values{
			"order_no": orderNo, "user_id": userID, "device_id": dev, "port_no": 1,
			"business_status": "completed", "payment_status": "paid",
			"started_at": startAt, "ended_at": endedAt,
			"electric_cents": elec, "service_cents": svc, "total_cents": elec + svc,
			"discount_cents": discount, "insurance_fee_cents": insFee, "insurance_payout_cents": 200_000,
		})
		if err != nil {
			t.Fatal(err)
		}
		orderID = uint64(oid64)
		createdOrders = append(createdOrders, orderID)

		pid64, err := db.Table("payment_order").InsertGetID(ctx, db.Values{
			"order_no": "P196" + suffix, "biz_type": "charge", "biz_id": orderID, "user_id": userID,
			"pay_method": "wechat", "status": "paid", "total_cents": paid, "paid_cents": paid,
			"discount_cents": discount, "wechat_transaction_id": "SIM196-" + suffix,
		})
		if err != nil {
			t.Fatal(err)
		}
		payID = uint64(pid64)
		createdPayments = append(createdPayments, payID)
		if _, err := db.Table("charge_order").WhereEq("id", orderID).Update(ctx, db.Values{"payment_order_id": payID}); err != nil {
			t.Fatal(err)
		}
		snap, _ := json.Marshal(map[string]any{"rule": ruleSpec, "offer": offer})
		if err := db.Table("charge_payment_intent").Insert(ctx, db.Values{
			"intent_id": uuid.NewString(), "client_request_id": uuid.NewString(), "merchant_order_no": "P196" + suffix,
			"payment_order_id": payID, "user_id": userID, "openid": []byte("oi196"), "device_id": dev, "port_no": 1,
			"port_code": "PC-" + suffix, "station_id": sid, "pricing_rule_id": 1, "pricing_rule_version": 1,
			"pricing_snapshot": string(snap), "estimated_kwh": 0, "estimated_minutes": 60,
			"electric_cents": elec, "service_cents": svc, "total_cents": 500, "discount_cents": discount,
			"charge_mode": 1, "charge_quantity": 500, "status": "paid", "expires_at": endedAt,
			"charge_order_id": orderID, "buy_insurance": insFee > 0, "insurance_fee_cents": insFee, "insurance_payout_cents": 200_000,
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Table("charge_order_pricing").Insert(ctx, db.Values{
			"charge_order_id": orderID, "payment_intent_id": uuid.NewString(), "user_id": userID,
			"port_code": "PC-" + suffix, "pricing_snapshot": string(snap),
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Table("charge_prepay").Insert(ctx, db.Values{
			"payment_order_id": payID, "params_json": `{"provider":"simulation"}`,
		}); err != nil {
			t.Fatal(err)
		}
		resJSON, _ := json.Marshal(map[string]any{
			"electric_cents": elec, "service_cents": svc, "total_cents": elec + svc,
		})
		if err := db.Table("charge_fee_receipt").Insert(ctx, db.Values{
			"charge_order_id": orderID, "calculation_no": "B196" + suffix, "result_json": string(resJSON), "shortfall_cents": 0,
		}); err != nil {
			t.Fatal(err)
		}
		// 触发账单生成（含 0 元充电 + 10 分保费的场景）。
		if _, err := charging.RunBillingBatch(ctx, pool); err != nil {
			t.Fatalf("RunBillingBatch 失败: %v", err)
		}
		return orderID, payID, orderNo
	}

	now := time.Now().UTC().Truncate(time.Second)

	// 1. 0 元充电 + 10 分保费：必须出账 (total=10, prepaid=310) 且若退完 300 充电费后可按 10 分开票。
	zeroOrdID, zeroPayID, zeroOrdNo := createSettledOrder(devA, stationAID, 310, 0, 0, 0, 10, now.Add(-5*time.Minute))
	var zeroBillTotal int64
	if err := pool.QueryRowContext(ctx, "SELECT total_cents FROM charge_bill WHERE charge_order_id=?", zeroOrdID).Scan(&zeroBillTotal); err != nil || zeroBillTotal != 10 {
		t.Fatalf("0元充电+10分保费必须签发 total_cents=10 的账单，实际 %d err=%v", zeroBillTotal, err)
	}
	// 模拟退回 300 分充电差额后只剩 10 分实付
	if _, err := pool.ExecContext(ctx, "UPDATE payment_order SET refunded_cents=300, status='partial_refunded' WHERE id=?", zeroPayID); err != nil {
		t.Fatal(err)
	}
	invZero, err := invoice.ApplyUser(ctx, pool, userID, invoice.Application{
		RequestID: uuid.NewString(), OrderNo: zeroOrdNo, InvoiceType: "normal", Title: "零电费保单",
	})
	if err != nil || invZero.TotalCents != 10 {
		t.Fatalf("0元充电+10分保费应可按10分开票，实际 %+v err=%v", invZero, err)
	}

	// 2. 505 封顶 500 + 200 券 + 10 保费 (paid=310)：核对账单 510、导出、AdminOrder、在途退保阻塞开票、并发竞争。
	capOrdID, capPayID, capOrdNo := createSettledOrder(devA, stationAID, 310, 400, 100, 200, 10, now.Add(-3*time.Minute))
	var capBillElec, capBillSvc, capBillIns, capBillTotal int64
	if err := pool.QueryRowContext(ctx,
		"SELECT electric_cents, service_cents, insurance_fee_cents, total_cents FROM charge_bill WHERE charge_order_id=?", capOrdID,
	).Scan(&capBillElec, &capBillSvc, &capBillIns, &capBillTotal); err != nil {
		t.Fatal(err)
	}
	if capBillElec != 400 || capBillSvc != 100 || capBillIns != 10 || capBillTotal != 510 {
		t.Fatalf("505封顶账单金额不符: elec=%d svc=%d ins=%d tot=%d", capBillElec, capBillSvc, capBillIns, capBillTotal)
	}

	// AdminOrder 可直接反映可退保状态（无需调用退款列表权限）。
	admOrd, err := charging.GetAdminOrderDetail(ctx, pool, nil, capOrdID, nil, scope.DataScope{Unrestricted: true})
	if err != nil || !admOrd.CanRefundPremium || admOrd.InsuranceFeeCents != 10 || admOrd.InsuranceRefundStatus != "none" {
		t.Fatalf("AdminOrder 应允许发起退保，实际 %+v err=%v", admOrd, err)
	}

	// 2a. 发起微信待审退保 -> 在途退保期间开票申请被拒绝 -> 审核驳回 -> 恢复 310 开票，或再申并发竞争互斥
	ds := scope.DataScope{Unrestricted: true}
	var capInvPendingID uint64
	_ = capInvPendingID
	capRefund1, err := refund.CreateInsurancePremiumRefundCtx(ctx, csActor, capOrdID, refund.PremiumRefundRequest{
		RequestID: uuid.NewString(), Reason: "客服发起退保测试",
	}, ds)
	if err != nil || capRefund1.Status != "pending" {
		t.Fatalf("发起退保失败: %+v err=%v", capRefund1, err)
	}
	// 在途期间发票申请被拒绝
	if _, err := invoice.ApplyUser(ctx, pool, userID, invoice.Application{
		RequestID: uuid.NewString(), OrderNo: capOrdNo, InvoiceType: "normal", Title: "在途阻止",
	}); !errors.Is(err, invoice.ErrInsuranceRefundPending) {
		t.Fatalf("退保在途期间开票必须返回 ErrInsuranceRefundPending，实际 %v", err)
	}
	// 财务驳回该退保申请后，可恢复按 310 分申请发票，再测试审批 vs 退保并发竞争！
	if _, err := refund.ReviewManualCtx(ctx, capRefund1.RefundNo, finOneID, false, refund.ReviewRequest{Reason: "退回重核"}, ds); err != nil {
		t.Fatal(err)
	}
	capInv, err := invoice.ApplyUser(ctx, pool, userID, invoice.Application{
		RequestID: uuid.NewString(), OrderNo: capOrdNo, InvoiceType: "normal", Title: "竞争互斥",
	})
	if err != nil || capInv.TotalCents != 310 {
		t.Fatalf("退保驳回后应可按 310 分申请发票，实际 %+v err=%v", capInv, err)
	}
	capInvPendingID = capInv.ID

	// 2b. 并发竞争：用 payment_order 行锁与 performance_schema.data_lock_waits 验证发票审批与单独退保严格串行互斥！
	const lockWaitsSQL = `SELECT COUNT(DISTINCT w.REQUESTING_THREAD_ID)
		FROM performance_schema.data_lock_waits w
		JOIN performance_schema.data_locks l ON l.ENGINE_LOCK_ID=w.REQUESTING_ENGINE_LOCK_ID
		JOIN performance_schema.threads t ON t.THREAD_ID=w.REQUESTING_THREAD_ID
		WHERE l.OBJECT_SCHEMA=DATABASE() AND l.OBJECT_NAME='payment_order' AND l.INDEX_NAME='PRIMARY'
		AND l.LOCK_TYPE='RECORD' AND l.LOCK_DATA=?
		AND REPLACE(t.PROCESSLIST_INFO, CHAR(96), '') REGEXP 'FROM payment_order[[:space:]]'`
	var psTest int
	psErr := pool.QueryRowContext(ctx, lockWaitsSQL, capPayID).Scan(&psTest)
	var denied *driver.MySQLError
	if psErr != nil && (!errors.As(psErr, &denied) || denied.Number != 1142) {
		t.Fatal(psErr)
	}
	if psErr == nil {
		gate, err := pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var dummy uint64
		if err := gate.QueryRowContext(ctx, "SELECT id FROM payment_order WHERE id=? FOR UPDATE", capPayID).Scan(&dummy); err != nil {
			_ = gate.Rollback()
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var invErr, refErr error
		var invRes string
		wg.Add(2)
		go func() {
			defer wg.Done()
			invRes, invErr = invoice.DecideAdmin(ctx, pool, audit.Actor{ID: finOneID, Username: "fin1"}, capInvPendingID, uuid.NewString(), invoice.Decision{
				Approve: true, URL: "https://example.com/196.pdf",
			}, ds)
		}()
		go func() {
			defer wg.Done()
			cTx, err := mysql.EnsureContext(ctx, pool)
			if err != nil {
				refErr = err
				return
			}
			err = db.Transaction(mysql.ReadCommitted(cTx), func(txCtx context.Context) error {
				_, rErr := refund.CreateInsurancePremiumRefundCtx(txCtx, csActor, capOrdID, refund.PremiumRefundRequest{
					RequestID: uuid.NewString(), Reason: "并发退保抢锁",
				}, ds)
				return rErr
			})
			refErr = err
		}()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var waiting int
			if err := pool.QueryRowContext(ctx, lockWaitsSQL, capPayID).Scan(&waiting); err == nil && waiting >= 2 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		var finalWaiting int
		if err := pool.QueryRowContext(ctx, lockWaitsSQL, capPayID).Scan(&finalWaiting); err != nil || finalWaiting < 2 {
			_ = gate.Rollback()
			wg.Wait()
			t.Fatalf("未观察到发票审批与退保在 payment_order 主键上的并发等锁，waiting=%d err=%v", finalWaiting, err)
		}
		_ = gate.Rollback()
		wg.Wait()
		if invErr != nil || invRes != "awaiting_second" {
			t.Fatalf("并发下发票一审应成功或明确胜出，invRes=%q invErr=%v", invRes, invErr)
		}
		if !errors.Is(refErr, refund.ErrInvoiceActive) {
			t.Fatalf("存在非驳回有效发票时并发退保必须被 ErrInvoiceActive 拒绝，实际 %v", refErr)
		}
	}

	// 3. Dashboard 对照（A 站：2 笔已启动各 10 分 + 0 元退保；B 站：启动失败全额退 10 分）与 DataScope 隔离
	failOrdID := func() uint64 {
		suffix := uuid.NewString()[:8]
		oid64, err := db.Table("charge_order").InsertGetID(ctx, db.Values{
			"order_no": "CF196" + suffix, "user_id": userID, "device_id": devB, "port_no": 1,
			"business_status": "failed", "payment_status": "refunded",
			"started_at": nil, "ended_at": nil,
			"insurance_fee_cents": 10, "insurance_payout_cents": 200_000,
		})
		if err != nil {
			t.Fatal(err)
		}
		oid := uint64(oid64)
		createdOrders = append(createdOrders, oid)
		pid64, err := db.Table("payment_order").InsertGetID(ctx, db.Values{
			"order_no": "PF196" + suffix, "biz_type": "charge", "biz_id": oid, "user_id": userID,
			"pay_method": "wechat", "status": "refunded", "total_cents": 310, "paid_cents": 310, "refunded_cents": 310,
		})
		if err != nil {
			t.Fatal(err)
		}
		pid := uint64(pid64)
		createdPayments = append(createdPayments, pid)
		_, _ = db.Table("charge_order").WhereEq("id", oid).Update(ctx, db.Values{"payment_order_id": pid})
		_, _ = db.Table("refund_record").InsertGetID(ctx, db.Values{
			"refund_no": "RF196" + suffix, "payment_order_id": pid, "user_id": userID,
			"biz_type": "charge", "biz_id": oid, "refund_cents": 310, "insurance_fee_cents": 10,
			"status": "success", "execution_policy": "automatic",
		})
		return oid
	}()
	_ = failOrdID

	// 受限到 stationA 的视角：stationA 有 zeroOrd (10分) 和 capOrd (10分)，不受 B 站失败退款影响！
	if _, err := pool.ExecContext(ctx,
		"INSERT INTO admin_data_scope (admin_user_id, scope_type, scope_id, created_by) VALUES (?, 'station', ?, 1), (?, 'station', ?, 1)",
		scopeAdminAID, stationAID, scopeAdminBID, stationBID); err != nil {
		t.Fatal(err)
	}
	dsA, err := scope.Read(ctx, pool, scopeAdminAID)
	if err != nil {
		t.Fatal(err)
	}
	metricsA, err := charging.GetDashboardMetrics(ctx, pool, now, dsA)
	if err != nil {
		t.Fatal(err)
	}
	if metricsA.Insurance.InsuredOrdersCount != 2 || metricsA.Insurance.PremiumIncomeCents != 20 {
		t.Fatalf("站点A净生效保费统计不符（不应受B站失败退款扣减）: %+v", metricsA.Insurance)
	}
	if metricsA.TodaySettledCents != 500 {
		t.Fatalf("TodaySettledCents 不得包含保费（应仅 0 + 500 = 500）: got=%d", metricsA.TodaySettledCents)
	}
	// 站点B仅有启动失败退保单，看板必须为 0 单 0 分
	dsB, err := scope.Read(ctx, pool, scopeAdminBID)
	if err != nil {
		t.Fatal(err)
	}
	metricsB, err := charging.GetDashboardMetrics(ctx, pool, now, dsB)
	if err != nil {
		t.Fatal(err)
	}
	if metricsB.Insurance.InsuredOrdersCount != 0 || metricsB.Insurance.PremiumIncomeCents != 0 {
		t.Fatalf("启动失败退保站点B不得计入净生效保费: %+v", metricsB.Insurance)
	}

	// 若将站点A的一笔已生效保单标记为退保成功，站点A变为 1 单 / 10 分
	if _, err := pool.ExecContext(ctx,
		`INSERT INTO refund_record (refund_no, payment_order_id, user_id, biz_type, biz_id, refund_cents, insurance_fee_cents, status, execution_policy)
		 VALUES (?, ?, ?, 'charge', ?, 10, 10, 'success', 'automatic')`,
		"RIR-"+key, capPayID, userID, capOrdID); err != nil {
		t.Fatal(err)
	}
	metricsAAfter, err := charging.GetDashboardMetrics(ctx, pool, now, dsA)
	if err != nil {
		t.Fatal(err)
	}
	if metricsAAfter.Insurance.InsuredOrdersCount != 1 || metricsAAfter.Insurance.PremiumIncomeCents != 10 {
		t.Fatalf("已生效订单退保成功后应净减 1 单 10 分: %+v", metricsAAfter.Insurance)
	}

	// 4. Export 导出检验：orders 与 bills 均输出 充电保费(分)
	minIDStr := fmt.Sprintf("%d", capOrdID)
	maxIDStr := fmt.Sprintf("%d", capOrdID)
	ordRes, ok := export.FindResource("orders")
	if !ok {
		t.Fatal("缺少 orders 导出资源")
	}
	ordRows, err := export.QueryRecordsCtx(ctx, ordRes, dsA, map[string]any{"min_id": minIDStr, "max_id": maxIDStr}, nil)
	if err != nil || len(ordRows) != 1 {
		t.Fatalf("orders 导出行数不符: len=%d err=%v", len(ordRows), err)
	}
	joinedOrd := strings.Join(ordRows[0], ",")
	if !strings.Contains(joinedOrd, capOrdNo) || !strings.Contains(joinedOrd, ",400,100,10,500,") {
		t.Fatalf("orders 导出未正确包含充电分项+10分保费+500纯充电合计: %s", joinedOrd)
	}

	billRes, ok := export.FindResource("bills")
	if !ok {
		t.Fatal("缺少 bills 导出资源")
	}
	day := now.In(time.FixedZone("Asia/Shanghai", 8*3600)).Format("2006-01-02")
	billRows, err := export.QueryRecordsCtx(ctx, billRes, dsA, map[string]any{"from": day, "to": day}, nil)
	if err != nil {
		t.Fatalf("bills 导出查询失败: %v", err)
	}
	var foundBill bool
	for _, r := range billRows {
		rowText := strings.Join(r, ",")
		if strings.Contains(rowText, fmt.Sprintf("%d", capOrdID)) && strings.Contains(rowText, ",400,100,10,510,") {
			foundBill = true
			break
		}
	}
	if !foundBill {
		t.Fatalf("bills 导出未找到 capOrdID 对应的 400/100/10/510 记录")
	}
	var _ sql.DB
}
