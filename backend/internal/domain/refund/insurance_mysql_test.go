package refund

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/platform/mysql"
)

func TestStandaloneInsuranceRefundLifecycleMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过独立退保真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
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

	rollback := errors.New("回滚独立退保夹具")
	err = db.Transaction(ctx, func(ctx context.Context) error {
		save := func(table string, values db.Values) uint64 {
			t.Helper()
			id, err := db.Table(table).InsertGetID(ctx, values)
			if err != nil {
				t.Fatalf("插入 %s 失败: %v", table, err)
			}
			return uint64(id)
		}
		const (
			userID  uint64 = 905_000_000_000_019_501
			actorID uint64 = 905_000_000_000_019_502
			finID   uint64 = 905_000_000_000_019_503
		)
		key := uuid.NewString()[:10]
		now := time.Now().UTC().Truncate(time.Second)
		ds := scope.DataScope{Unrestricted: true}

		if err := db.Table("wallet_account").Insert(ctx, db.Values{
			"user_id": userID, "balance_cents": 500, "status": "active",
		}); err != nil {
			return err
		}

		// A. 微信已结算投保单：500分套餐 + 200分券 + 10分保费 = 310分
		wxOrderID := save("charge_order", db.Values{
			"order_no": "CWX" + key, "user_id": userID, "device_id": "DEVINS195A", "port_no": 1,
			"business_status": "charging", "payment_status": "paid", "started_at": now.Add(-10 * time.Minute),
			"discount_cents": 200, "insurance_fee_cents": 10, "insurance_payout_cents": 200_000,
		})
		wxPayID := save("payment_order", db.Values{
			"order_no": "PWX" + key, "biz_type": "charge", "biz_id": wxOrderID, "user_id": userID,
			"pay_method": "wechat", "status": "paid", "total_cents": 310, "paid_cents": 310, "wechat_transaction_id": "SIM195-" + key,
		})
		if _, err := db.Table("charge_order").WhereEq("id", wxOrderID).Update(ctx, db.Values{"payment_order_id": wxPayID}); err != nil {
			return err
		}
		if err := db.Table("charge_prepay").Insert(ctx, db.Values{"payment_order_id": wxPayID, "params_json": `{"provider":"simulation"}`}); err != nil {
			return err
		}

		// A1. 充电中不可退保
		reqWX1 := PremiumRefundRequest{RequestID: uuid.NewString(), Reason: "用户咨询退保"}
		if _, err := CreateInsurancePremiumRefundCtx(ctx, actorID, wxOrderID, reqWX1, ds); !errors.Is(err, ErrInsuranceNotEligible) {
			t.Fatalf("充电中应返回 ErrInsuranceNotEligible，实际 %v", err)
		}

		// A2. 完成但尚未结算（无 charge_fee_receipt）不可退保
		if _, err := db.Table("charge_order").WhereEq("id", wxOrderID).Update(ctx, db.Values{
			"business_status": "completed", "ended_at": now,
		}); err != nil {
			return err
		}
		if _, err := CreateInsurancePremiumRefundCtx(ctx, actorID, wxOrderID, reqWX1, ds); !errors.Is(err, ErrUnsettled) {
			t.Fatalf("未生成正式费用回执应返回 ErrUnsettled，实际 %v", err)
		}

		// 写入正式费用回执（505 封顶至 500）与已签发账单
		if err := db.Table("charge_fee_receipt").Insert(ctx, db.Values{
			"charge_order_id": wxOrderID, "calculation_no": "BWX" + key,
			"result_json": `{"electric_cents":400,"service_cents":100,"total_cents":500}`, "shortfall_cents": 0,
		}); err != nil {
			return err
		}
		if err := db.Table("charge_bill").Insert(ctx, db.Values{
			"bill_no": "BILLWX" + key, "charge_order_id": wxOrderID, "payment_order_id": wxPayID,
			"user_id": userID, "device_id": "DEVINS195A", "port_no": 1,
			"electric_cents": 400, "service_cents": 100, "insurance_fee_cents": 10, "total_cents": 510,
			"prepaid_cents": 310, "refund_cents": 0, "shortfall_cents": 0, "status": "issued",
		}); err != nil {
			return err
		}

		// A3. 普通人工退款不得侵占 10 分保费桶（最大充电可退 = 310 - 10 = 300）
		if _, err := CreateManualCtx(ctx, actorID, wxOrderID, ManualRequest{
			RequestID: uuid.NewString(), AmountCents: 301, Reason: "尝试超退充电费",
		}, ds); !errors.Is(err, ErrReviewRefundLimit) {
			t.Fatalf("普通人工退款超过充电费桶上限应返回 ErrReviewRefundLimit，实际 %v", err)
		}

		// A4. 提交微信单独退保（进入人工审队列）
		repWX, err := CreateInsurancePremiumRefundCtx(ctx, actorID, wxOrderID, reqWX1, ds)
		if err != nil || !repWX.Created || repWX.PayMethod != "wechat" || repWX.Status != "pending" || repWX.RefundCents != 10 {
			t.Fatalf("创建微信独立退保失败: %+v err=%v", repWX, err)
		}
		// 跨类型复用同 RequestID 调用普通人工退款必须拒绝
		if _, err := CreateManualCtx(ctx, actorID, wxOrderID, ManualRequest{
			RequestID: reqWX1.RequestID, AmountCents: 10, Reason: reqWX1.Reason,
		}, ds); !errors.Is(err, ErrConflict) {
			t.Fatalf("同 RequestID 不得混用退保与普通退款，实际 %v", err)
		}
		// 同参重放返回已创建单据
		repWXReplay, err := CreateInsurancePremiumRefundCtx(ctx, actorID, wxOrderID, reqWX1, ds)
		if err != nil || repWXReplay.Created || repWXReplay.RefundNo != repWX.RefundNo {
			t.Fatalf("微信独立退保重放异常: %+v err=%v", repWXReplay, err)
		}

		// A5. 发起人自己不能审核；换财务审核通过（验证排除自身 id <> currentID）-> 领取 -> ABNORMAL -> CLOSED -> 重申 -> SUCCESS -> 重复回调幂等
		if _, err := ReviewManualCtx(ctx, repWX.RefundNo, actorID, true, ReviewRequest{ApproveComment: "自审"}, ds); !errors.Is(err, ErrReviewCreator) {
			t.Fatalf("发起人不得审核自己的退保: %v", err)
		}
		revApprove, err := ReviewManualCtx(ctx, repWX.RefundNo, finID, true, ReviewRequest{ApproveComment: "财务核准退保"}, ds)
		if err != nil || revApprove.Status != "approved" {
			t.Fatalf("财务审核独立退保失败: %+v err=%v", revApprove, err)
		}
		claim1, ok, err := claimRefundCtx(ctx, *repWX.NewRecordID, "simulation")
		if err != nil || !ok {
			t.Fatalf("领取已核准退保任务失败: ok=%v err=%v", ok, err)
		}
		// ABNORMAL 结果未知仅记录 failure_reason，状态保持 processing
		if err := applyReceiptCtx(ctx, claim1, paychannel.RefundReceipt{
			Original: claim1.request, RefundID: "WXREF-ABN-" + key, Status: "ABNORMAL",
		}); err != nil {
			t.Fatal(err)
		}
		refAfterAbn, err := loadRefundRowCtx(ctx, *repWX.NewRecordID, false)
		if err != nil || refAfterAbn.status != "processing" {
			t.Fatalf("ABNORMAL 后应保持 processing，实际 %+v err=%v", refAfterAbn, err)
		}
		// 渠道终局 CLOSED -> failed，释放唯一索引占用，可重新发起新退保并成功
		if err := applyReceiptCtx(ctx, claim1, paychannel.RefundReceipt{
			Original: claim1.request, RefundID: "WXREF-CLS-" + key, Status: "CLOSED",
		}); err != nil {
			t.Fatal(err)
		}
		refAfterClosed, err := loadRefundRowCtx(ctx, *repWX.NewRecordID, false)
		if err != nil || refAfterClosed.status != "failed" {
			t.Fatalf("CLOSED 后应流转为 failed，实际 %+v err=%v", refAfterClosed, err)
		}

		// 重新提交第二笔独立退保 -> 审核通过 -> SUCCESS -> 重复 SUCCESS 幂等
		reqWX2 := PremiumRefundRequest{RequestID: uuid.NewString(), Reason: "失败后重新申请退保"}
		repWX2, err := CreateInsurancePremiumRefundCtx(ctx, actorID, wxOrderID, reqWX2, ds)
		if err != nil || !repWX2.Created {
			t.Fatalf("终局失败后重新申请退保失败: %+v err=%v", repWX2, err)
		}
		if _, err := ReviewManualCtx(ctx, repWX2.RefundNo, finID, true, ReviewRequest{ApproveComment: "二次核准"}, ds); err != nil {
			t.Fatal(err)
		}
		claim2, ok, err := claimRefundCtx(ctx, *repWX2.NewRecordID, "simulation")
		if err != nil || !ok {
			t.Fatal(err)
		}
		sucTime := now.Add(time.Minute)
		sucReceipt := paychannel.RefundReceipt{
			Original: claim2.request, RefundID: "WXREF-SUC-" + key, Status: "SUCCESS", SuccessAt: &sucTime,
		}
		if err := applyReceiptCtx(ctx, claim2, sucReceipt); err != nil {
			t.Fatal(err)
		}
		// 重复 SUCCESS 回执严格幂等，不重复累计 refunded_cents
		if err := confirmChannelRefundCtx(ctx, claim2, "WXREF-SUC-"+key, sucTime); err != nil {
			t.Fatal(err)
		}
		var wxPayRefunded int64
		var wxBillRefunded int64
		wxPayRefunded, err = db.Table("payment_order").WhereEq("id", wxPayID).Value[int64](ctx, "refunded_cents")
		if err != nil || wxPayRefunded != 10 {
			t.Fatalf("微信退保成功后支付单累计已退应为 10，实际 %d err=%v", wxPayRefunded, err)
		}
		wxBillRefunded, err = db.Table("charge_bill").WhereEq("charge_order_id", wxOrderID).Value[int64](ctx, "refund_cents")
		if err != nil || wxBillRefunded != 10 {
			t.Fatalf("微信退保成功后账单 refund_cents 应同步为 10，实际 %d err=%v", wxBillRefunded, err)
		}

		// B. 余额已结算投保单：直退钱包并同步 charge_bill.refund_cents，存在有效发票时阻止退保
		balOrderID := save("charge_order", db.Values{
			"order_no": "CBAL" + key, "user_id": userID, "device_id": "DEVINS195B", "port_no": 1,
			"business_status": "completed", "payment_status": "paid", "started_at": now.Add(-10 * time.Minute),
			"ended_at": now, "discount_cents": 0, "insurance_fee_cents": 20, "insurance_payout_cents": 200_000,
		})
		balPayID := save("payment_order", db.Values{
			"order_no": "PBAL" + key, "biz_type": "charge", "biz_id": balOrderID, "user_id": userID,
			"pay_method": "balance", "status": "paid", "total_cents": 520, "paid_cents": 520,
		})
		if _, err := db.Table("charge_order").WhereEq("id", balOrderID).Update(ctx, db.Values{"payment_order_id": balPayID}); err != nil {
			return err
		}
		if err := db.Table("charge_fee_receipt").Insert(ctx, db.Values{
			"charge_order_id": balOrderID, "calculation_no": "BBAL" + key,
			"result_json": `{"electric_cents":400,"service_cents":100,"total_cents":500}`, "shortfall_cents": 0,
		}); err != nil {
			return err
		}
		if err := db.Table("charge_bill").Insert(ctx, db.Values{
			"bill_no": "BILLBAL" + key, "charge_order_id": balOrderID, "payment_order_id": balPayID,
			"user_id": userID, "device_id": "DEVINS195B", "port_no": 1,
			"electric_cents": 400, "service_cents": 100, "insurance_fee_cents": 20, "total_cents": 520,
			"prepaid_cents": 520, "refund_cents": 0, "shortfall_cents": 0, "status": "issued",
		}); err != nil {
			return err
		}
		// B1. 若已有有效发票申请则禁止退保；驳回发票后放行
		invID := save("invoice_request", db.Values{
			"invoice_no": "INVBAL" + key, "user_id": userID, "biz_type": "charge", "biz_id": balOrderID,
			"total_cents": 520, "invoice_type": "normal", "title": "抬头", "review_status": "pending",
		})
		reqBal := PremiumRefundRequest{RequestID: uuid.NewString(), Reason: "余额订单退保"}
		if _, err := CreateInsurancePremiumRefundCtx(ctx, actorID, balOrderID, reqBal, ds); !errors.Is(err, ErrInvoiceActive) {
			t.Fatalf("存在有效发票应拒绝退保，实际 %v", err)
		}
		if _, err := db.Table("invoice_request").WhereEq("id", invID).Update(ctx, db.Values{"review_status": "rejected"}); err != nil {
			return err
		}

		// B2. 余额独立退保直退钱包
		repBal, err := CreateInsurancePremiumRefundCtx(ctx, actorID, balOrderID, reqBal, ds)
		if err != nil || !repBal.Created || repBal.PayMethod != "balance" || repBal.Status != "success" || repBal.RefundCents != 20 {
			t.Fatalf("余额独立退保失败: %+v err=%v", repBal, err)
		}
		walletBal, err := db.Table("wallet_account").WhereEq("user_id", userID).Value[int64](ctx, "balance_cents")
		if err != nil || walletBal != 520 {
			t.Fatalf("余额退保后钱包应由 500 变为 520，实际 %d err=%v", walletBal, err)
		}
		billRefundBal, err := db.Table("charge_bill").WhereEq("charge_order_id", balOrderID).Value[int64](ctx, "refund_cents")
		if err != nil || billRefundBal != 20 {
			t.Fatalf("余额退保后账单 refund_cents 应同步为 20，实际 %d err=%v", billRefundBal, err)
		}
		// 余额同键重放
		repBalReplay, err := CreateInsurancePremiumRefundCtx(ctx, actorID, balOrderID, reqBal, ds)
		if err != nil || repBalReplay.Created || repBalReplay.RefundNo != repBal.RefundNo {
			t.Fatalf("余额独立退保重放异常: %+v err=%v", repBalReplay, err)
		}

		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
}
