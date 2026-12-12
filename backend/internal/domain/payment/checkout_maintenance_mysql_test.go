package payment

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/platform/mysql"
)

func maintenanceTestDB(t *testing.T, listener db.Listener) (context.Context, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少隔离 MySQL")
	}
	pool, err := mysql.Connect(t.Context(), dsn, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	conn, err := db.Open(db.Config{URL: "mysql://wattharbor", TimePrecision: time.Millisecond, Listener: listener}, mysql.NewPreopenedDriver(pool, nil, db.MySQL))
	if err != nil {
		t.Fatal(err)
	}
	return conn.Context(t.Context()), pool
}

// checkoutRuleFixture 为直调下单事务的测试准备可通过二次校验的独立站点和方案。
func checkoutRuleFixture(t *testing.T, ctx context.Context) (stationID, ruleID uint64) {
	t.Helper()
	scheme := pricing.Scheme{
		Name:     "真库下单测试方案",
		Packages: []pricing.Package{{ID: 1, Name: "测试套餐", Mode: "duration", Minutes: 10, PriceCents: 500}},
	}
	spec, err := pricing.FirstPackageSpec(&scheme)
	if err != nil {
		t.Fatal(err)
	}
	sid, err := db.Table("station").InsertGetID(ctx, db.Values{
		"name": "下单夹具-" + uuid.NewString(), "longitude": 121.4, "latitude": 31.2, "status": "active",
	})
	if err != nil {
		t.Fatal(err)
	}
	rid, err := db.Table("pricing_rule").InsertGetID(ctx, db.Values{
		"station_id": sid, "name": scheme.Name, "spec_json": spec,
	})
	if err != nil {
		t.Fatal(err)
	}
	return uint64(sid), uint64(rid)
}

func TestCheckoutExpiryBudgetMySQL(t *testing.T) {
	var queries []string
	ctx, _ := maintenanceTestDB(t, func(_ context.Context, q db.ExecutedQuery) { queries = append(queries, q.SQL) })
	rollback := errors.New("回滚积压夹具")
	err := db.Transaction(ctx, func(ctx context.Context) error {
		const user = 904000000000000187
		stationID, ruleID := checkoutRuleFixture(t, ctx)
		offerID := ruleID*100 + 1
		if err := db.Table("user").Insert(ctx, db.Values{"id": user, "openid": uuid.NewString()}); err != nil {
			return err
		}
		coupon, err := db.Table("coupon").InsertGetID(ctx, db.Values{"name": "分页选券夹具", "discount_type": "amount", "discount_value_cents": 200})
		if err != nil {
			return err
		}
		var grants []uint64
		expires := time.Now().UTC().Add(time.Hour)
		for range 101 {
			id, err := db.Table("coupon_grant").InsertGetID(ctx, db.Values{"coupon_id": coupon, "user_id": user, "grant_source": "manual", "expired_at": expires})
			if err != nil {
				return err
			}
			grants = append(grants, uint64(id))
		}
		selected := grants[100]
		items, err := ListForCheckoutCtx(ctx, user, 500, selected)
		if err != nil {
			return err
		}
		if len(items) != 101 || items[100].GrantID != selected || !items[100].Usable || items[100].DiscountCents != 200 || items[100].PayableCents != 300 {
			t.Fatalf("第 101 张选券报价错误，候选数 %d", len(items))
		}
		if rows, err := ListForCheckoutCtx(ctx, user+1, 500, selected); err != nil || len(rows) != 0 {
			t.Fatalf("选券归属错误 %v", err)
		}
		var intents []checkoutIntentEntity
		reserve := func(port string, grant uint64) (checkoutIntentEntity, error) {
			quote := &pricing.CheckoutQuote{Port: device.DiscoveryPort{PortID: port, DeviceID: "test-187", PortNo: 1},
				Estimate: pricing.Estimate{TotalCents: 500, ElectricCents: 500, EstimatedMinutes: 10, ChargeMode: 1, ChargeQuantity: 1}, Station: stationID, RuleID: ruleID, Version: 1,
				Offer:    pricing.Offer{ID: offerID},
				Snapshot: fmt.Appendf(nil, `{"estimate":{"total_cents":500},"offer":{"id":%d}}`, offerID)}
			req := CheckoutRequest{ClientRequestID: uuid.NewString(), PortID: port, OfferID: offerID, CouponGrantID: grant}
			return reserveOrReplayCheckoutIntentCtx(ctx, user, req, quote)
		}
		for i := range expiryBatchSize + 5 {
			grant := grants[i]
			if i == expiryBatchSize+4 {
				grant = selected
			}
			intent, err := reserve(fmt.Sprintf("port-187-%d", i), grant)
			if err != nil {
				return err
			}
			intents = append(intents, intent)
		}
		if intents[len(intents)-1].discount != 200 {
			t.Fatal("正式预占与第 101 张券的报价不一致")
		}
		for i, intent := range intents {
			_, err := db.Table("charge_payment_intent").WhereEq("intent_id", intent.id).Update(ctx, db.Values{"expires_at": time.Unix(1_000_000_000+int64(i), 0).UTC()})
			if err != nil {
				return err
			}
		}
		// 模拟发放记录已转交另一意图，旧意图被清理时不得改动新绑定。
		newBinding := uuid.NewString()
		if _, err := db.Table("coupon_grant").WhereEq("id", grants[0]).Update(ctx, db.Values{"reserved_intent_id": newBinding}); err != nil {
			return err
		}
		measure := func(label string, limit int) {
			t.Helper()
			maxParams := 0
			for _, q := range queries {
				maxParams = max(maxParams, strings.Count(q, "?"))
			}
			t.Logf("%s：%d 条 SQL，单语句最多 %d 个绑定参数", label, len(queries), maxParams)
			if len(queries) > limit || maxParams > expiryBatchSize+4 {
				t.Fatalf("%s 超出预算", label)
			}
		}
		err = db.Transaction(ctx, func(ctx context.Context) error {
			queries = nil
			if err := releaseCheckoutExpiredCtx(ctx, user, "", selected); err != nil {
				return err
			}
			if _, err := ListForCheckoutCtx(ctx, user, 500, selected); err != nil {
				return err
			}
			measure("报价选券与清理", 10)
			return rollback
		})
		if !errors.Is(err, rollback) {
			return err
		}
		queries = nil
		replay, err := reserve(intents[expiryBatchSize+3].portID, selected)
		if err != nil {
			return err
		}
		measure("预占下单含清理", 24)
		if replay.discount != 200 {
			return errors.New("目标券未释放")
		}
		count, err := db.Table("charge_payment_intent").WhereEq("user_id", user).WhereEq("status", "expired").Count(ctx)
		if err != nil || count != expiryBatchSize+2 {
			t.Fatalf("单次下单应该释放 34 条意图，实际 %d，%v", count, err)
		}
		if err := sweepExpiredCtx(ctx); err != nil {
			return err
		}
		count, err = db.Table("charge_payment_intent").WhereEq("user_id", user).WhereEq("status", "expired").Count(ctx)
		if err != nil || count != len(intents) {
			t.Fatalf("后台未清完剩余意图 %d，%v", count, err)
		}
		binding, err := db.Table("coupon_grant").WhereEq("id", grants[0]).Value[string](ctx, "reserved_intent_id")
		if err != nil || binding != newBinding {
			t.Fatalf("清理改动了新绑定 %q，%v", binding, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
}

type queryPaymentFunc func(context.Context, string) (paychannel.PaymentQueryReply, error)

func (f queryPaymentFunc) QueryPayment(ctx context.Context, orderNo string) (paychannel.PaymentQueryReply, error) {
	return f(ctx, orderNo)
}

func TestRecoverWalletPaymentMySQL(t *testing.T) {
	ctx, pool := maintenanceTestDB(t, nil)
	const user = 904000000000000188
	openID, requestID := uuid.NewString(), uuid.NewString()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO user (id,openid) VALUES (?,?)", user, openID)
	defer exec("DELETE FROM user WHERE id=?", user)
	res, err := reserveRechargePaymentCtx(ctx, user, RechargeRequest{RequestID: requestID, AmountCents: 500})
	if err != nil {
		t.Fatal(err)
	}
	defer exec("DELETE FROM wallet_account WHERE user_id=?", user)
	defer exec("DELETE FROM payment_order WHERE id=?", res.pay.ID)
	defer exec("DELETE FROM wallet_recharge_request WHERE request_id=?", requestID)
	exec(`INSERT INTO charge_prepay (payment_order_id,params_json,next_query_at) VALUES (?,JSON_OBJECT('provider','wechat_direct'),UTC_TIMESTAMP(3))`, res.pay.ID)
	defer exec("DELETE FROM charge_prepay WHERE payment_order_id=?", res.pay.ID)
	v := paychannel.VerifiedPayment{Provider: "wechat_direct", Merchant: "merchant", App: "app", OrderNo: res.pay.OrderNo, Transaction: uuid.NewString(), OpenID: openID, Cents: 500, At: time.Unix(1_000_000_000, 0).UTC()}
	digest := VerifiedPaymentDigest(v)
	defer exec("DELETE FROM payment_callback_idempotent WHERE wechat_transaction_id=?", v.Transaction)
	defer exec("DELETE FROM event_outbox WHERE event_id=?", "W"+digest[:32])
	defer exec("DELETE FROM wallet_txn WHERE txn_no=?", "RC"+strings.ToUpper(digest[:32]))
	row := recoveryPaymentEntity{ID: res.pay.ID, OrderNo: res.pay.OrderNo, Pending: true}
	due := func() {
		exec("UPDATE charge_prepay SET next_query_at=UTC_TIMESTAMP(3) WHERE payment_order_id=?", row.ID)
	}
	var balance int64
	readBalance := func(want int64) {
		t.Helper()
		if err := pool.QueryRowContext(ctx, "SELECT balance_cents FROM wallet_account WHERE user_id=?", user).Scan(&balance); err != nil || balance != want {
			t.Fatalf("余额 %d，期望 %d，错误 %v", balance, want, err)
		}
	}
	for _, tc := range []string{"等待", "暂不可用", "金额错误", "付款人错误"} {
		due()
		err := recoverPayment(ctx, pool, queryPaymentFunc(func(context.Context, string) (paychannel.PaymentQueryReply, error) {
			vv := v
			switch tc {
			case "等待":
				return paychannel.PaymentQueryReply{}, nil
			case "暂不可用":
				return paychannel.PaymentQueryReply{}, errors.New("渠道暂不可用")
			case "金额错误":
				vv.Cents++
			case "付款人错误":
				vv.OpenID = "other"
			}
			return paychannel.PaymentQueryReply{Payment: &vv}, nil
		}), row)
		if (err != nil) != (tc != "等待") {
			t.Fatalf("%s 结果错误 %v", tc, err)
		}
		readBalance(0)
	}
	due()
	// 在可回滚事务中模拟只收到查单结果，对照下面通知先到的并发顺序。
	rollback := errors.New("回滚单独查单")
	err = db.Transaction(ctx, func(tx context.Context) error {
		if err := recoverDuePayments(tx, pool, queryPaymentFunc(func(_ context.Context, no string) (paychannel.PaymentQueryReply, error) {
			if no != v.OrderNo {
				return paychannel.PaymentQueryReply{}, nil
			}
			return paychannel.PaymentQueryReply{Payment: &v}, nil
		})); err != nil {
			return err
		}
		amount, err := db.Table("wallet_account").WhereEq("user_id", user).Value[int64](tx, "balance_cents")
		if err != nil || amount != 500 {
			t.Fatalf("缺通知时查单应独立入账，余额 %d，%v", amount, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- recoverPayment(ctx, pool, queryPaymentFunc(func(ctx context.Context, s string) (paychannel.PaymentQueryReply, error) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return paychannel.PaymentQueryReply{}, ctx.Err()
			}
			return paychannel.PaymentQueryReply{Payment: &v}, nil
		}), row)
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("未开始渠道查询 %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("查单未开始")
	}
	// 一个查单尚在等待渠道时，另一实例不能再次领取。迟到通知应能独立完成入账。
	err = recoverPayment(ctx, pool, queryPaymentFunc(func(context.Context, string) (paychannel.PaymentQueryReply, error) {
		return paychannel.PaymentQueryReply{}, errors.New("重复领取")
	}), row)
	notify := v
	notify.NotifyID = "late-notification"
	reply, notifyErr := ApplyVerifiedPayment(ctx, pool, notify)
	close(release)
	queryErr := <-done
	if err != nil || notifyErr != nil || reply.Replayed || queryErr != nil {
		t.Fatalf("并发到账 %v，回调 %+v %v，查单 %v", err, reply, notifyErr, queryErr)
	}
	readBalance(500)
	var count int
	if err := pool.QueryRowContext(ctx, "SELECT COUNT(*) FROM wallet_txn WHERE user_id=?", user).Scan(&count); err != nil || count != 1 {
		t.Fatalf("充值流水 %d，%v", count, err)
	}
	var stopped bool
	if err := pool.QueryRowContext(ctx, "SELECT next_query_at IS NULL FROM charge_prepay WHERE payment_order_id=?", row.ID).Scan(&stopped); err != nil || !stopped {
		t.Fatalf("查单任务未结束 %v", err)
	}
}
