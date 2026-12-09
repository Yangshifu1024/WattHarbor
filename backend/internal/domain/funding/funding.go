// Package funding 提供支付单、退款单与充电订单账本状态的事务内共同写入辅助。
package funding

import (
	"context"
	"database/sql"
)

// ChargeRefund 描述充电业务关联的自动退款记录写入字段。
type ChargeRefund struct {
	Number  string
	Payment uint64
	User    uint64
	Order   uint64
	Cents   int64
	Reason  string
	Status  string
}

// RecordChargeRefund 在已持有支付行锁的事务内插入充电自动退款记录，沿用 UTC 月分区。
func RecordChargeRefund(ctx context.Context, tx *sql.Tx, r ChargeRefund) error {
	_, err := tx.ExecContext(
		ctx,
		`INSERT INTO refund_record (refund_no, payment_order_id, user_id, biz_type, biz_id, refund_cents,
		 reason, status, execution_policy, created_month)
		 VALUES (?, ?, ?, 'charge', ?, ?, ?, ?, 'automatic', UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)`,
		r.Number, r.Payment, r.User, r.Order, r.Cents, r.Reason, r.Status,
	)
	return err
}

// ConfirmBalanceRefund 在钱包账本已写回后，同步已成功退款金额以及余额支付单/充电订单状态。
func ConfirmBalanceRefund(ctx context.Context, tx *sql.Tx, paymentID, userID, orderID uint64, refunded, paid int64) (bool, error) {
	status := "partial_refunded"
	if refunded == paid {
		status = "refunded"
	}
	res, err := tx.ExecContext(
		ctx,
		`UPDATE payment_order SET refunded_cents = ?, status = ?
		 WHERE id = ? AND biz_type = 'charge' AND biz_id = ? AND user_id = ? AND pay_method = 'balance' AND deleted_at IS NULL`,
		refunded, status, paymentID, orderID, userID,
	)
	if err != nil {
		return false, err
	}
	aff, err := res.RowsAffected()
	if err != nil || aff != 1 {
		return false, err
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE charge_order SET payment_status = ? WHERE payment_order_id = ? AND user_id = ?",
		status, paymentID, userID,
	); err != nil {
		return false, err
	}
	return true, nil
}
