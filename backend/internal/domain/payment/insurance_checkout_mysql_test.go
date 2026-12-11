package payment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/insurance"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

func TestInsuranceCheckoutPriceChangeReplayAndCouponMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过充电保险下单与防改价真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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

	// 保存并在结束时恢复全局保险设置。
	origGlobal, err := insurance.ReadGlobal(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancelCleanup := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelCleanup()
		c, err := mysql.EnsureContext(c, pool)
		if err == nil {
			_ = db.Transaction(c, func(tx context.Context) error {
				_, _, err := insurance.UpdateGlobalCtx(tx, 1, insurance.UpdateInsuranceSettingRequest{
					Enabled:     &origGlobal.Enabled,
					PayoutCents: &origGlobal.PayoutCents,
				})
				return err
			})
		}
	})

	key := uuid.NewString()[:10]
	const (
		userID uint64 = 904_000_000_000_019_401
		devID         = "INS194DEV01"
	)
	portA := "194-A-" + key
	portB := "194-B-" + key
	portC := "194-C-" + key

	// 虚拟 Gateway 仅响应 /api/v1/internal/scan/resolve
	var stationID uint64
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/internal/scan/resolve" {
			http.NotFound(w, r)
			return
		}
		code := r.URL.Query().Get("code")
		var portNo uint8 = 1
		switch code {
		case portB:
			portNo = 2
		case portC:
			portNo = 3
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "message": "ok",
			"data": map[string]any{
				"kind": "port", "device_id": devID, "device_status": "enabled", "station_id": stationID,
				"port": map[string]any{"port_id": code, "device_id": devID, "port_no": portNo, "port_status": "idle", "online": true},
			},
		})
	}))
	defer gwSrv.Close()
	gw, err := serviceclient.New(gwSrv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := paychannel.OpenProvider(ctx, paychannel.ModeSimulation, "local-simulation", paychannel.WechatConfig{})
	if err != nil {
		t.Fatal(err)
	}

	// 插入隔离测试夹具并逐主键清理。
	sid64, err := db.Table("station").InsertGetID(ctx, db.Values{
		"name": "INS194-" + key, "longitude": 121.4, "latitude": 31.2, "status": "active", "insurance_enabled": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	stationID = uint64(sid64)
	if err := db.Table("device_meta").Insert(ctx, db.Values{
		"device_id": devID, "live_device_id": devID, "station_id": stationID, "status": "enabled",
		"charge_mode": "server_energy", "protocol_adapter": "dc589",
	}); err != nil {
		t.Fatal(err)
	}
	scheme := pricing.Scheme{
		Name:   "INS194Scheme",
		Amount: &pricing.Amount{Algorithm: pricing.ModeServerRealtimePower, Periods: []pricing.Period{{EndMinute: 1440, Tiers: []pricing.Tier{{MaxWatts: 9990, ElectricCents: 100, ServiceCents: 50}}}}},
		Packages: []pricing.Package{
			{ID: 1, Name: "5元套餐", Mode: "amount", PriceCents: 500, InsuranceFeeCents: 10},
		},
		Policy: pricing.AmountPolicy{MaxMinutes: 600, ChannelBP: 10_000},
	}
	schemeRaw, _ := json.Marshal(scheme)
	ruleID64, err := db.Table("pricing_rule").InsertGetID(ctx, db.Values{
		"name": "INS194Rule", "station_id": stationID, "device_id": devID, "version": 1, "status": "active",
		"spec_json": string(schemeRaw), "channel": "default",
	})
	if err != nil {
		t.Fatal(err)
	}
	ruleID := uint64(ruleID64)
	offerID := ruleID*100 + 1

	_, err = pool.ExecContext(ctx, "INSERT INTO `user` (id, openid, status) VALUES (?, ?, 'active') ON DUPLICATE KEY UPDATE status='active'", userID, "oi194-"+key)
	if err != nil {
		t.Fatal(err)
	}
	walletID64, err := db.Table("wallet_account").InsertGetID(ctx, db.Values{
		"user_id": userID, "balance_cents": 10_000, "status": "active",
	})
	if err != nil {
		t.Fatal(err)
	}
	walletID := uint64(walletID64)

	fullCpnID64, _ := db.Table("coupon").InsertGetID(ctx, db.Values{
		"name": "500全额券-" + key, "discount_type": "amount", "discount_value_cents": 500,
		"min_charge_cents": 500, "valid_hours": 24, "total_quota": 5, "per_user_quota": 5,
	})
	partCpnID64, _ := db.Table("coupon").InsertGetID(ctx, db.Values{
		"name": "200满减券-" + key, "discount_type": "amount", "discount_value_cents": 200,
		"min_charge_cents": 500, "valid_hours": 24, "total_quota": 5, "per_user_quota": 5,
	})
	expTime := time.Now().UTC().Add(2 * time.Hour)
	fullGrantID64, _ := db.Table("coupon_grant").InsertGetID(ctx, db.Values{
		"coupon_id": fullCpnID64, "user_id": userID, "grant_source": "manual", "expired_at": expTime,
	})
	partGrantID64, _ := db.Table("coupon_grant").InsertGetID(ctx, db.Values{
		"coupon_id": partCpnID64, "user_id": userID, "grant_source": "manual", "expired_at": expTime,
	})

	t.Cleanup(func() {
		c, cancelCleanup := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelCleanup()
		_, _ = pool.ExecContext(c, "DELETE r FROM refund_record r JOIN payment_order p ON p.id=r.payment_order_id WHERE p.user_id=?", userID)
		_, _ = pool.ExecContext(c, "DELETE cr FROM coupon_redemption cr JOIN payment_order p ON p.id=cr.biz_id WHERE cr.user_id=?", userID)
		_, _ = pool.ExecContext(c, "DELETE l FROM charge_event_log l JOIN charge_order o ON o.id=l.charge_order_id WHERE o.user_id=?", userID)
		_, _ = pool.ExecContext(c, "DELETE op FROM charge_order_pricing op JOIN charge_order o ON o.id=op.charge_order_id WHERE o.user_id=?", userID)
		_, _ = pool.ExecContext(c, "DELETE ob FROM outbox_event ob WHERE JSON_EXTRACT(payload, '$.user_id') = ?", userID)
		_, _ = pool.ExecContext(c, "DELETE FROM charge_payment_intent WHERE user_id=?", userID)
		_, _ = pool.ExecContext(c, "DELETE FROM charge_order WHERE user_id=?", userID)
		_, _ = pool.ExecContext(c, "DELETE FROM charge_prepay WHERE payment_order_id IN (SELECT id FROM payment_order WHERE user_id=?)", userID)
		_, _ = pool.ExecContext(c, "DELETE FROM payment_callback_idempotent WHERE wechat_transaction_id LIKE ?", "WX194-"+key+"%")
		_, _ = pool.ExecContext(c, "DELETE FROM payment_order WHERE user_id=?", userID)
		_, _ = pool.ExecContext(c, "DELETE FROM coupon_grant WHERE id IN (?, ?)", fullGrantID64, partGrantID64)
		_, _ = pool.ExecContext(c, "DELETE FROM coupon WHERE id IN (?, ?)", fullCpnID64, partCpnID64)
		_, _ = pool.ExecContext(c, "DELETE FROM wallet_ledger WHERE wallet_account_id=?", walletID)
		_, _ = pool.ExecContext(c, "DELETE FROM wallet_account WHERE id=?", walletID)
		_, _ = pool.ExecContext(c, "DELETE FROM `user` WHERE id=?", userID)
		_, _ = pool.ExecContext(c, "DELETE FROM pricing_rule WHERE id=?", ruleID)
		_, _ = pool.ExecContext(c, "DELETE FROM device_meta WHERE device_id=?", devID)
		_, _ = pool.ExecContext(c, "DELETE FROM station WHERE id=?", stationID)
	})

	// 1. 核对全额券放宽规则 vs 不投保保留 1 分充电实付。
	qInsFull, err := QuoteCheckout(ctx, pool, gw, userID, CheckoutRequest{
		PortID: portA, OfferID: offerID, CouponGrantID: uint64(fullGrantID64), BuyInsurance: true,
	})
	if err != nil || qInsFull.DiscountCents != 500 || qInsFull.InsuranceFeeCents != 10 || qInsFull.PayableCents != 10 {
		t.Fatalf("投保+500元券应抵扣500保留10分保费，实际 %+v err=%v", qInsFull, err)
	}
	qNoInsFull, err := QuoteCheckout(ctx, pool, gw, userID, CheckoutRequest{
		PortID: portA, OfferID: offerID, CouponGrantID: uint64(fullGrantID64), BuyInsurance: false,
	})
	if err != nil || qNoInsFull.DiscountCents != 499 || qNoInsFull.InsuranceFeeCents != 0 || qNoInsFull.PayableCents != 1 {
		t.Fatalf("不投保+500元券应保持抵扣499实付1分，实际 %+v err=%v", qNoInsFull, err)
	}

	// 2. 报价 10分/200000分 后，后台改价为 20分/100000分：首次微信与余额提交必须均被拒绝并返回最新报价。
	expFeeOld, expPayoutOld, expPayOld := int64(10), int64(200_000), int64(310)
	if _, err := db.Exec(ctx, "UPDATE insurance_setting SET enabled = 1, payout_cents = 100000 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	scheme.Packages[0].InsuranceFeeCents = 20
	newSpecRaw, _ := json.Marshal(scheme)
	if _, err := db.Exec(ctx, "UPDATE pricing_rule SET spec_json = ? WHERE id = ?", string(newSpecRaw), ruleID); err != nil {
		t.Fatal(err)
	}

	for _, method := range []string{PayMethodWechat, PayMethodBalance} {
		_, err := StartCheckout(ctx, pool, gw, provider, userID, CheckoutRequest{
			ClientRequestID:              uuid.NewString(),
			PortID:                       portA,
			OfferID:                      offerID,
			CouponGrantID:                uint64(partGrantID64),
			PayMethod:                    method,
			BuyInsurance:                 true,
			ExpectedInsuranceFeeCents:    &expFeeOld,
			ExpectedInsurancePayoutCents: &expPayoutOld,
			ExpectedPayableCents:         &expPayOld,
		})
		var changed *QuoteChangedError
		if !errors.As(err, &changed) {
			t.Fatalf("%s 后台改价后首次提交应返回 QuoteChangedError，实际 %v", method, err)
		}
		if changed.Quote.InsuranceFeeCents != 20 || changed.Quote.InsurancePayoutCents != 100_000 || changed.Quote.PayableCents != 320 {
			t.Fatalf("%s 最新报价不符: %+v", method, changed.Quote)
		}
	}

	// 3. 按最新报价创建微信 & 余额意图，改价/关开关后重放保持冻结快照，翻转 buy_insurance 返回 ErrConflict。
	fee20, payout100k, pay320 := int64(20), int64(100_000), int64(320)
	wxReqID := uuid.NewString()
	wxStart, err := StartCheckout(ctx, pool, gw, provider, userID, CheckoutRequest{
		ClientRequestID:              wxReqID,
		PortID:                       portA,
		OfferID:                      offerID,
		CouponGrantID:                uint64(partGrantID64),
		PayMethod:                    PayMethodWechat,
		BuyInsurance:                 true,
		ExpectedInsuranceFeeCents:    &fee20,
		ExpectedInsurancePayoutCents: &payout100k,
		ExpectedPayableCents:         &pay320,
	})
	if err != nil || wxStart.InsuranceFeeCents != 20 || wxStart.InsurancePayoutCents != 100_000 || wxStart.PayableCents != 320 {
		t.Fatalf("微信下单失败: %+v err=%v", wxStart, err)
	}

	balReqID := uuid.NewString()
	balStart, err := StartCheckout(ctx, pool, gw, provider, userID, CheckoutRequest{
		ClientRequestID:              balReqID,
		PortID:                       portB,
		OfferID:                      offerID,
		PayMethod:                    PayMethodBalance,
		BuyInsurance:                 true,
		ExpectedInsuranceFeeCents:    &fee20,
		ExpectedInsurancePayoutCents: &payout100k,
	})
	if err != nil || !balStart.Paid || balStart.InsuranceFeeCents != 20 || balStart.InsurancePayoutCents != 100_000 || balStart.PayableCents != 520 {
		t.Fatalf("余额下单失败: %+v err=%v", balStart, err)
	}

	// 后台再次更改全局关闭且调价，同键同参重放应仍沿用各自原冻结快照！
	if _, err := db.Exec(ctx, "UPDATE insurance_setting SET enabled = 0, payout_cents = 500000 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	wxReplay, err := StartCheckout(ctx, pool, gw, provider, userID, CheckoutRequest{
		ClientRequestID: wxReqID, PortID: portA, OfferID: offerID, CouponGrantID: uint64(partGrantID64),
		PayMethod: PayMethodWechat, BuyInsurance: true,
	})
	if err != nil || wxReplay.IntentID != wxStart.IntentID || wxReplay.InsuranceFeeCents != 20 || wxReplay.InsurancePayoutCents != 100_000 {
		t.Fatalf("微信重放未沿用冻结快照: %+v err=%v", wxReplay, err)
	}
	balReplay, err := StartCheckout(ctx, pool, gw, provider, userID, CheckoutRequest{
		ClientRequestID: balReqID, PortID: portB, OfferID: offerID,
		PayMethod: PayMethodBalance, BuyInsurance: true,
	})
	if err != nil || balReplay.ChargeOrderNo != balStart.ChargeOrderNo || balReplay.InsuranceFeeCents != 20 || balReplay.InsurancePayoutCents != 100_000 {
		t.Fatalf("余额重放未沿用冻结快照: %+v err=%v", balReplay, err)
	}

	// 同 client_request_id 将 buy_insurance 从 true 改为 false 重试必须拒绝。
	if _, err := StartCheckout(ctx, pool, gw, provider, userID, CheckoutRequest{
		ClientRequestID: wxReqID, PortID: portA, OfferID: offerID, CouponGrantID: uint64(partGrantID64),
		PayMethod: PayMethodWechat, BuyInsurance: false,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("微信改 buy_insurance 重试应返回 ErrConflict，实际 %v", err)
	}
	if _, err := StartCheckout(ctx, pool, gw, provider, userID, CheckoutRequest{
		ClientRequestID: balReqID, PortID: portB, OfferID: offerID,
		PayMethod: PayMethodBalance, BuyInsurance: false,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("余额改 buy_insurance 重试应返回 ErrConflict，实际 %v", err)
	}

	// 4. 迟到支付退款应同时记录 insurance_fee_cents 与退回总额。
	if _, err := db.Exec(ctx, "UPDATE charge_payment_intent SET expires_at = ? WHERE intent_id = ?",
		time.Now().UTC().Add(-time.Minute).Format("2006-01-02 15:04:05"), wxStart.IntentID); err != nil {
		t.Fatal(err)
	}
	cbReply, err := ApplyVerifiedPayment(ctx, pool, paychannel.VerifiedPayment{
		Provider: "simulation", Merchant: "local-simulation", App: "local-simulation",
		OrderNo: wxStart.MerchantOrderNo, Transaction: "WX194-" + key + "-LATE",
		OpenID: "oi194-" + key, Cents: 320, At: time.Now().UTC(),
	})
	if err != nil || !cbReply.RefundRequired {
		t.Fatalf("迟到回调应进入退全款流程: %+v err=%v", cbReply, err)
	}
	var gotRefundCents, gotInsFee int64
	if err := pool.QueryRowContext(ctx,
		`SELECT r.refund_cents, r.insurance_fee_cents
		 FROM refund_record r JOIN payment_order p ON p.id=r.payment_order_id
		 WHERE p.order_no=? LIMIT 1`, wxStart.MerchantOrderNo).Scan(&gotRefundCents, &gotInsFee); err != nil {
		t.Fatalf("读取迟到退款记录失败: %v", err)
	}
	if gotRefundCents != 320 || gotInsFee != 20 {
		t.Fatalf("迟到退款金额/保费不符: gotRefund=%d gotInsFee=%d", gotRefundCents, gotInsFee)
	}
	_ = portC
}
