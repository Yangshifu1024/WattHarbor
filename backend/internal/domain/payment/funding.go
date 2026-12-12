// 本文件提供支付单、退款单与充电订单账本状态的事务内共同写入辅助。

package payment

import (
	"context"

	"go.laravel.com/db"
)

// ChargeRefund 描述充电业务关联的自动退款记录写入字段。
type ChargeRefund struct {
	Number       string
	Payment      uint64
	User         uint64
	Order        uint64
	Cents        int64
	InsuranceFee int64
	Reason       string
	Status       string
}

// RecordChargeRefundCtx 在 ctx 事务内插入充电自动退款记录。
func RecordChargeRefundCtx(ctx context.Context, r ChargeRefund) error {
	return db.Table("refund_record").Insert(ctx, db.Values{
		"refund_no":           r.Number,
		"payment_order_id":    r.Payment,
		"user_id":             r.User,
		"biz_type":            "charge",
		"biz_id":              r.Order,
		"refund_cents":        r.Cents,
		"insurance_fee_cents": r.InsuranceFee,
		"reason":              r.Reason,
		"status":              r.Status,
		"execution_policy":    "automatic",
	})
}

func balanceRefundStatus(refunded, paid int64) string {
	if refunded == paid {
		return "refunded"
	}
	return "partial_refunded"
}

// ConfirmBalanceRefundCtx 在 ctx 事务中同步已成功退款金额以及余额支付单/充电订单状态。
func ConfirmBalanceRefundCtx(ctx context.Context, paymentID, userID, orderID uint64, refunded, paid int64) (bool, error) {
	status := balanceRefundStatus(refunded, paid)
	aff, err := db.Table("payment_order").
		WhereEq("id", paymentID).
		WhereEq("biz_type", "charge").
		WhereEq("biz_id", orderID).
		WhereEq("user_id", userID).
		WhereEq("pay_method", "balance").
		WhereNull("deleted_at").
		Update(ctx, db.Values{
			"refunded_cents": refunded,
			"status":         status,
		})
	if err != nil || aff != 1 {
		return false, err
	}
	if _, err := db.Table("charge_order").
		WhereEq("payment_order_id", paymentID).
		WhereEq("user_id", userID).
		Update(ctx, db.Values{"payment_status": status}); err != nil {
		return false, err
	}
	return true, nil
}
