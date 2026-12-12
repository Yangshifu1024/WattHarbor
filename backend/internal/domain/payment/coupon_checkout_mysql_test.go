package payment

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/platform/mysql"
)

func TestCouponCheckoutConcurrencyMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过优惠券下单真库测试")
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
	const waits = `SELECT COUNT(DISTINCT w.REQUESTING_THREAD_ID)
		FROM performance_schema.data_lock_waits w
		JOIN performance_schema.data_locks l ON l.ENGINE_LOCK_ID=w.REQUESTING_ENGINE_LOCK_ID
		JOIN performance_schema.threads t ON t.THREAD_ID=w.REQUESTING_THREAD_ID
		WHERE l.OBJECT_SCHEMA=DATABASE() AND l.OBJECT_NAME='coupon' AND l.INDEX_NAME='PRIMARY'
		AND l.LOCK_TYPE='RECORD' AND l.LOCK_DATA=?
		AND REPLACE(t.PROCESSLIST_INFO, CHAR(96), '') REGEXP 'FROM coupon[[:space:]]'`
	var waiting int
	if err := pool.QueryRowContext(ctx, waits, 0).Scan(&waiting); err != nil {
		var denied *driver.MySQLError
		if errors.As(err, &denied) && denied.Number == 1142 {
			t.Skip("隔离库账号未获 performance_schema 锁观测权限")
		}
		t.Fatal(err)
	}
	for _, sameRequest := range []bool{false, true} {
		t.Run(fmt.Sprintf("同一请求号=%t", sameRequest), func(t *testing.T) {
			fixtureKey := uuid.NewString()
			const userID = 904000000000000038
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := pool.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			insert := func(table string, values db.Values) uint64 {
				t.Helper()
				id, err := db.Table(table).InsertGetID(ctx, values)
				if err != nil {
					t.Fatal(err)
				}
				return uint64(id)
			}
			stationID, ruleID := checkoutRuleFixture(t, ctx)
			defer exec("DELETE FROM station WHERE id=?", stationID)
			defer exec("DELETE FROM pricing_rule WHERE id=?", ruleID)
			offerID := ruleID*100 + 1
			exec("INSERT INTO user (id,openid) VALUES (?,?)", userID, fixtureKey)
			defer exec("DELETE FROM user WHERE id=?", userID)
			couponID := insert("coupon", db.Values{
				"name": "优惠券并发夹具 " + fixtureKey, "discount_type": "amount", "discount_value_cents": 200,
				"valid_hours": 24, "total_quota": 3, "per_user_quota": 1,
			})
			defer exec("DELETE FROM coupon WHERE id=?", couponID)
			grantID := insert("coupon_grant", db.Values{
				"coupon_id": couponID, "user_id": userID, "grant_source": "manual", "expired_at": time.Now().UTC().Add(time.Hour),
			})
			defer exec("DELETE FROM coupon_grant WHERE id=?", grantID)
			defer func() {
				type checkoutFixtureEntity struct {
					IntentID  string `db:"intent_id"`
					PaymentID uint64 `db:"payment_order_id"`
				}
				intents, err := db.Select[checkoutFixtureEntity](ctx, "SELECT intent_id,payment_order_id FROM charge_payment_intent WHERE user_id=? AND coupon_grant_id=?", userID, grantID)
				if err != nil {
					t.Error(err)
					return
				}
				for _, row := range intents {
					exec("DELETE FROM coupon_redemption WHERE biz_type='charge' AND biz_id=?", row.PaymentID)
					exec("DELETE FROM charge_payment_intent WHERE intent_id=?", row.IntentID)
					exec("DELETE FROM payment_order WHERE id=?", row.PaymentID)
				}
			}()
			req := [2]CheckoutRequest{
				{ClientRequestID: uuid.NewString(), PortID: "38-A-" + fixtureKey, OfferID: offerID, CouponGrantID: grantID},
				{ClientRequestID: uuid.NewString(), PortID: "38-B-" + fixtureKey, OfferID: offerID, CouponGrantID: grantID},
			}
			if sameRequest {
				req[1] = req[0]
			}
			quote := func(port string) *pricing.CheckoutQuote {
				return &pricing.CheckoutQuote{
					Port:     device.DiscoveryPort{PortID: port, DeviceID: "38-" + fixtureKey, PortNo: 1},
					Estimate: pricing.Estimate{TotalCents: 500, ElectricCents: 500, EstimatedMinutes: 10, ChargeMode: 1, ChargeQuantity: 1},
					Station:  stationID, RuleID: ruleID, Version: 1, Offer: pricing.Offer{ID: offerID},
					Snapshot: fmt.Appendf(nil, `{"estimate":{"total_cents":500},"offer":{"id":%d}}`, offerID),
				}
			}
			gate, err := pool.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			var workers sync.WaitGroup
			defer func() { _ = gate.Rollback(); workers.Wait() }()
			var locked uint64
			if err := gate.QueryRowContext(ctx, "SELECT id FROM coupon WHERE id=? FOR UPDATE", couponID).Scan(&locked); err != nil {
				t.Fatal(err)
			}
			var replies [2]checkoutIntentEntity
			var errs [2]error
			for index := range req {
				workers.Go(func() {
					replies[index], errs[index] = reserveOrReplayCheckoutIntentCtx(ctx, userID, req[index], quote(req[index].PortID))
				})
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				if err := pool.QueryRowContext(ctx, waits, couponID).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting == 2 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("期望两笔下单等待同一券模板行，实际 %d", waiting)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err := gate.Commit(); err != nil {
				t.Fatal(err)
			}
			workers.Wait()
			winner := replies[0]
			if sameRequest {
				if errs[0] != nil || errs[1] != nil || replies[0].id != replies[1].id || replies[0].paymentID != replies[1].paymentID {
					t.Fatalf("同一请求号应重放同一支付意图，错误 %v", errs)
				}
			} else {
				loser := errs[1]
				if errs[0] != nil {
					winner, loser = replies[1], errs[0]
				}
				var occupied *HoldErr
				if winner.id == "" || !errors.As(loser, &occupied) {
					t.Fatalf("不同请求号应恰好一笔抢占成功，错误 %v", errs)
				}
			}
			mismatch := req[0]
			if winner.portID == req[1].PortID {
				mismatch = req[1]
			}
			mismatch.PortID += "-changed"
			if _, err := reserveOrReplayCheckoutIntentCtx(ctx, userID, mismatch, quote(mismatch.PortID)); !errors.Is(err, ErrConflict) {
				t.Fatalf("同一请求号换端口不应重放: %v", err)
			}
			count, err := db.Table("charge_payment_intent").WhereEq("coupon_grant_id", grantID).Count(ctx)
			if err != nil || count != 1 {
				t.Fatalf("抢占和重放都只能落一条支付意图，实际 %d，错误 %v", count, err)
			}
			if reserved, err := db.Table("coupon_grant").WhereEq("id", grantID).Value[string](ctx, "reserved_intent_id"); err != nil || reserved != winner.id {
				t.Fatalf("优惠券必须关联获胜意图: %q %v", reserved, err)
			}
			var payable int64
			if err := pool.QueryRowContext(ctx, "SELECT total_cents FROM payment_order WHERE id=?", winner.paymentID).Scan(&payable); err != nil || payable != 300 {
				t.Fatalf("500 分减 200 分后应付 300 分，实际 %d，错误 %v", payable, err)
			}
			exec("UPDATE charge_payment_intent SET expires_at=UTC_TIMESTAMP(3)-INTERVAL 1 MINUTE WHERE intent_id=?", winner.id)
			next := req[0]
			next.ClientRequestID = uuid.NewString()
			held, err := reserveOrReplayCheckoutIntentCtx(ctx, userID, next, quote(next.PortID))
			if err != nil || held.id == "" || held.id == winner.id {
				t.Fatalf("支付意图过期后应释放券给新请求，错误 %v", err)
			}
			rollback := errors.New("回滚渠道回执与退款夹具")
			err = db.Transaction(ctx, func(ctx context.Context) error {
				verified := func(intent checkoutIntentEntity) paychannel.VerifiedPayment {
					return paychannel.VerifiedPayment{Provider: "simulation", Merchant: "W38", App: "test38",
						OrderNo: intent.merchant, Transaction: "SIM" + uuid.NewString(), OpenID: fixtureKey, Cents: 300, At: time.Now().UTC()}
				}
				late := verified(winner)
				late.Provider = "wechat_direct"
				if _, err := db.Exec(ctx, `INSERT INTO charge_prepay (payment_order_id,params_json,next_query_at)
                   VALUES (?,JSON_OBJECT('provider','wechat_direct'),UTC_TIMESTAMP(3))`, winner.paymentID); err != nil {
					return err
				}
				row := recoveryPaymentEntity{ID: winner.paymentID, OrderNo: winner.merchant, Pending: true}
				if err := recoverPayment(ctx, pool, queryPaymentFunc(func(context.Context, string) (paychannel.PaymentQueryReply, error) {
					return paychannel.PaymentQueryReply{Payment: &late}, nil
				}), row); err != nil {
					return err
				}
				replay, err := ApplyVerifiedPayment(ctx, pool, late)
				if err != nil || !replay.Replayed || !replay.RefundRequired || replay.ChargeOrderID != nil {
					t.Fatalf("过期意图查单到账后只允许重放退款: %+v, %v", replay, err)
				}
				if reserved, err := db.Table("coupon_grant").WhereEq("id", grantID).Value[string](ctx, "reserved_intent_id"); err != nil || reserved != held.id {
					t.Fatalf("旧回调不能释放新意图的券，当前绑定 %q，错误 %v", reserved, err)
				}
				lateAmount, err := db.Table("refund_record").WhereEq("payment_order_id", winner.paymentID).Value[int64](ctx, "refund_cents")
				if err != nil || lateAmount != 300 {
					t.Fatalf("迟到到账只能退实际收到的 300 分，实际 %d 错误 %v", lateAmount, err)
				}
				paid := verified(held)
				reply, err := ApplyVerifiedPayment(ctx, pool, paid)
				if err != nil || reply.ChargeOrderNo == nil || reply.ChargeOrderID == nil {
					t.Fatalf("新意图应核销并写正式订单: %+v %v", reply, err)
				}
				orderNo := *reply.ChargeOrderNo
				if replay, err := ApplyVerifiedPayment(ctx, pool, paid); err != nil || !replay.Replayed {
					t.Fatalf("重放回调应幂等: %+v %v", replay, err)
				}
				couponStatus := func(want string) {
					t.Helper()
					status, err := db.Table("coupon_grant").WhereEq("id", grantID).Value[string](ctx, "status")
					if err != nil || status != want {
						t.Fatalf("券状态应为 %s，实际 %s，错误 %v", want, status, err)
					}
				}
				couponStatus("used")
				wrong, err := RestoreFullRefundCtx(ctx, held.paymentID, userID, "其他订单号")
				if wrong || !errors.Is(err, ErrRestoreConflict) {
					t.Fatalf("订单号不匹配不能退券: %t %v", wrong, err)
				}
				couponStatus("used")
				restored, err := RestoreFullRefundCtx(ctx, held.paymentID, userID, orderNo)
				if err != nil || !restored {
					t.Fatalf("异常全退应原路退回已核销优惠券: %t %v", restored, err)
				}
				couponStatus("unused")
				if restored, err := RestoreFullRefundCtx(ctx, held.paymentID, userID, orderNo); err != nil || restored {
					t.Fatalf("已退回的券不能重复恢复: %t %v", restored, err)
				}
				third := next
				third.ClientRequestID = uuid.NewString()
				third.PortID += "-C"
				reused, err := reserveOrReplayCheckoutIntentCtx(ctx, userID, third, quote(third.PortID))
				if err != nil || reused.id == "" || reused.id == held.id {
					t.Fatalf("已退回的券应允许再下单预占: %v", err)
				}
				couponStatus("reserved")
				return rollback
			})
			if !errors.Is(err, rollback) {
				t.Fatal(err)
			}
		})
	}
}
