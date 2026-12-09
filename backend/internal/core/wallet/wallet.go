// Package wallet 提供用户钱包加锁、余额入账/扣款、钱包退款分摊预占及频次风控审核/解冻逻辑。
package wallet

import (
	"context"
	"database/sql"
	"errors"
)

// ErrInvalidBalance 表示钱包余额、预占金额或单次入账/扣款超出账本有效范围。
var ErrInvalidBalance = errors.New("钱包金额超出账本范围")

// LockedWallet 表示已在当前事务中持有 `FOR UPDATE` 行锁的钱包账户句柄。
type LockedWallet struct {
	ID      uint64
	UserID  uint64
	Balance int64
	Frozen  int64
	Status  string
}

type movement struct {
	number    string
	kind      string
	reference string
	reason    string
}

// Lock 在写会话、订单、充值或退款之前锁定用户钱包行，保证同一用户的资金变更严格串行。
func Lock(ctx context.Context, tx *sql.Tx, userID uint64) (*LockedWallet, error) {
	var w LockedWallet
	w.UserID = userID
	err := tx.QueryRowContext(
		ctx,
		"SELECT id, balance_cents, frozen_cents, CAST(status AS CHAR) FROM wallet_account WHERE user_id = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
		userID,
	).Scan(&w.ID, &w.Balance, &w.Frozen, &w.Status)
	if err != nil {
		return nil, err
	}
	return &w, nil
}

// Active 判断钱包当前是否处于可用（非冻结）状态。
func (w *LockedWallet) Active() bool {
	return w.Status == "active"
}

// Available 返回可用于刷卡扣款或退款申请的可用余额（分）。
func (w *LockedWallet) Available() int64 {
	avail := w.Balance - w.Frozen
	if avail < 0 {
		return 0
	}
	return avail
}

// ReserveRefund 在整笔钱包退款分摊成功后预占可用余额；进渠道前账面余额不变。
func (w *LockedWallet) ReserveRefund(ctx context.Context, tx *sql.Tx, cents int64) error {
	if cents <= 0 || w.Frozen < 0 || cents > w.Available() {
		return ErrInvalidBalance
	}
	frozen := w.Frozen + cents
	if frozen < w.Frozen {
		return ErrInvalidBalance
	}
	if _, err := tx.ExecContext(ctx, "UPDATE wallet_account SET frozen_cents = ?, version = version + 1 WHERE id = ?", frozen, w.ID); err != nil {
		return err
	}
	w.Frozen = frozen
	return nil
}

// FinishChannelRefund 在渠道退款成功时同时冲减预占和账面余额并记流水；渠道关闭时仅解除预占。
func (w *LockedWallet) FinishChannelRefund(ctx context.Context, tx *sql.Tx, cents int64, succeededRefundNo string) error {
	if cents <= 0 || w.Frozen < cents || w.Balance < w.Frozen {
		return ErrInvalidBalance
	}
	balance := w.Balance
	if succeededRefundNo != "" {
		balance -= cents
	}
	frozen := w.Frozen - cents
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE wallet_account SET balance_cents = ?, frozen_cents = ?, version = version + 1 WHERE id = ?",
		balance, frozen, w.ID,
	); err != nil {
		return err
	}
	if succeededRefundNo != "" {
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO wallet_txn (txn_no, user_id, wallet_account_id, direction, amount_cents, balance_after_cents, biz_type, biz_ref, note, created_month)
			 VALUES (?, ?, ?, 'out', ?, ?, 'refund', ?, 'provider refund succeeded', UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)`,
			"RF"+succeededRefundNo, w.UserID, w.ID, cents, balance, succeededRefundNo,
		); err != nil {
			return err
		}
	}
	w.Balance = balance
	w.Frozen = frozen
	return nil
}

// Refund 以稳定退款号将资金退回用户钱包（即便钱包处于冻结态仍允许接收退款，冻结金额保持不变）。
func (w *LockedWallet) Refund(ctx context.Context, tx *sql.Tx, cents int64, reference, reason string) error {
	if cents <= 0 {
		return ErrInvalidBalance
	}
	return w.record(ctx, tx, cents, movement{
		number:    reference,
		kind:      "refund",
		reference: reference,
		reason:    reason,
	})
}

// CreditRecharge 在充值支付回调入账事务内写入钱包并判定是否为该用户历史首次充值入账。
func (w *LockedWallet) CreditRecharge(ctx context.Context, tx *sql.Tx, cents int64, requestID, txnNo string) (bool, error) {
	if cents <= 0 {
		return false, ErrInvalidBalance
	}
	var hasRecharged bool
	if err := tx.QueryRowContext(
		ctx,
		"SELECT EXISTS (SELECT 1 FROM wallet_txn WHERE user_id = ? AND biz_type = 'recharge' AND direction = 'in')",
		w.UserID,
	).Scan(&hasRecharged); err != nil {
		return false, err
	}
	if err := w.record(ctx, tx, cents, movement{
		number:    txnNo,
		kind:      "recharge",
		reference: requestID,
		reason:    "wechat recharge settled",
	}); err != nil {
		return false, err
	}
	return !hasRecharged, nil
}

// DebitCard 在同一钱包行锁事务中扣除在线刷卡费用并写入流水。
func (w *LockedWallet) DebitCard(ctx context.Context, tx *sql.Tx, cents int64, reference, reason string) error {
	if !w.Active() || cents <= 0 || cents > w.Available() {
		return ErrInvalidBalance
	}
	return w.record(ctx, tx, -cents, movement{
		number:    reference,
		kind:      "pay",
		reference: reference,
		reason:    reason,
	})
}

func (w *LockedWallet) record(ctx context.Context, tx *sql.Tx, delta int64, entry movement) error {
	if w.Balance < 0 || w.Frozen < 0 || w.Frozen > w.Balance {
		return ErrInvalidBalance
	}
	next := w.Balance + delta
	if (delta > 0 && next < w.Balance) || (delta < 0 && next > w.Balance) || next < w.Frozen {
		return ErrInvalidBalance
	}
	amount := delta
	direction := "in"
	if delta < 0 {
		amount = -delta
		direction = "out"
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE wallet_account SET balance_cents = ?, version = version + 1 WHERE id = ?",
		next, w.ID,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO wallet_txn (txn_no, user_id, wallet_account_id, direction, amount_cents, balance_after_cents, biz_type, biz_ref, note, created_month)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)`,
		entry.number, w.UserID, w.ID, direction, amount, next, entry.kind, entry.reference, entry.reason,
	); err != nil {
		return err
	}
	w.Balance = next
	return nil
}
