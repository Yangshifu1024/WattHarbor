// Package wallet 提供用户钱包加锁、余额入账/扣款、钱包退款分摊预占及频次风控审核/解冻逻辑。
package wallet

import (
	"context"
	"errors"

	"go.laravel.com/db"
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

type walletAccountEntity struct {
	ID      uint64 `db:"id"`
	Balance int64  `db:"balance_cents"`
	Frozen  int64  `db:"frozen_cents"`
	Status  string `db:"status"`
}

type movementEntity struct {
	number    string
	kind      string
	reference string
	reason    string
}

// LockCtx 在 ctx 携带的数据库事务中锁定用户钱包行（FOR UPDATE），保证同一用户资金变更串行化。
func LockCtx(ctx context.Context, userID uint64) (*LockedWallet, error) {
	row, err := db.Table("wallet_account").
		Select("id", "balance_cents", "frozen_cents").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("user_id", userID).
		WhereNull("deleted_at").
		LockForUpdate().
		First[walletAccountEntity](ctx)
	if err != nil {
		return nil, err
	}
	return &LockedWallet{
		ID:      row.ID,
		UserID:  userID,
		Balance: row.Balance,
		Frozen:  row.Frozen,
		Status:  row.Status,
	}, nil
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

func (w *LockedWallet) calcReserveRefund(cents int64) (int64, error) {
	if cents <= 0 || w.Frozen < 0 || cents > w.Available() {
		return 0, ErrInvalidBalance
	}
	frozen := w.Frozen + cents
	if frozen < w.Frozen {
		return 0, ErrInvalidBalance
	}
	return frozen, nil
}

// ReserveRefundCtx 在 ctx 事务中预占可用余额；进渠道前账面余额不变。
func (w *LockedWallet) ReserveRefundCtx(ctx context.Context, cents int64) error {
	frozen, err := w.calcReserveRefund(cents)
	if err != nil {
		return err
	}
	if _, err := db.Table("wallet_account").WhereEq("id", w.ID).Update(ctx, db.Values{
		"frozen_cents": frozen,
		"version":      db.Raw("version + 1"),
	}); err != nil {
		return err
	}
	w.Frozen = frozen
	return nil
}

func (w *LockedWallet) calcFinishChannelRefund(cents int64, succeededRefundNo string) (int64, int64, error) {
	if cents <= 0 || w.Frozen < cents || w.Balance < w.Frozen {
		return 0, 0, ErrInvalidBalance
	}
	balance := w.Balance
	if succeededRefundNo != "" {
		balance -= cents
	}
	frozen := w.Frozen - cents
	return balance, frozen, nil
}

// FinishChannelRefundCtx 在 ctx 事务中完成渠道退款入账或解除预占。
func (w *LockedWallet) FinishChannelRefundCtx(ctx context.Context, cents int64, succeededRefundNo string) error {
	balance, frozen, err := w.calcFinishChannelRefund(cents, succeededRefundNo)
	if err != nil {
		return err
	}
	if _, err := db.Table("wallet_account").WhereEq("id", w.ID).Update(ctx, db.Values{
		"balance_cents": balance,
		"frozen_cents":  frozen,
		"version":       db.Raw("version + 1"),
	}); err != nil {
		return err
	}
	if succeededRefundNo != "" {
		if err := db.Table("wallet_txn").Insert(ctx, db.Values{
			"txn_no":              "RF" + succeededRefundNo,
			"user_id":             w.UserID,
			"wallet_account_id":   w.ID,
			"direction":           "out",
			"amount_cents":        cents,
			"balance_after_cents": balance,
			"biz_type":            "refund",
			"biz_ref":             succeededRefundNo,
			"note":                "provider refund succeeded",
		}); err != nil {
			return err
		}
	}
	w.Balance = balance
	w.Frozen = frozen
	return nil
}

// RefundCtx 在 ctx 事务中以稳定退款号将资金退回用户钱包（冻结金额保持不变）。
func (w *LockedWallet) RefundCtx(ctx context.Context, cents int64, reference, reason string) error {
	if cents <= 0 {
		return ErrInvalidBalance
	}
	return w.recordCtx(ctx, cents, movementEntity{
		number:    reference,
		kind:      "refund",
		reference: reference,
		reason:    reason,
	})
}

// CreditRechargeCtx 在 ctx 事务中写入充值入账流水并返回是否为该用户历史首次充值。
func (w *LockedWallet) CreditRechargeCtx(ctx context.Context, cents int64, requestID, txnNo string) (bool, error) {
	if cents <= 0 {
		return false, ErrInvalidBalance
	}
	hasRecharged, err := db.Table("wallet_txn").
		WhereEq("user_id", w.UserID).
		WhereEq("biz_type", "recharge").
		WhereEq("direction", "in").
		Exists(ctx)
	if err != nil {
		return false, err
	}
	if err := w.recordCtx(ctx, cents, movementEntity{
		number:    txnNo,
		kind:      "recharge",
		reference: requestID,
		reason:    "wechat recharge settled",
	}); err != nil {
		return false, err
	}
	return !hasRecharged, nil
}

// DebitCardCtx 在 ctx 事务中扣除在线刷卡费用并写入流水。
func (w *LockedWallet) DebitCardCtx(ctx context.Context, cents int64, reference, reason string) error {
	return w.debitPayCtx(ctx, cents, reference, reason)
}

// DebitChargeCtx 在 ctx 事务中扣除扫码充电余额支付费用并写入流水。
func (w *LockedWallet) DebitChargeCtx(ctx context.Context, cents int64, reference, reason string) error {
	return w.debitPayCtx(ctx, cents, reference, reason)
}

func (w *LockedWallet) debitPayCtx(ctx context.Context, cents int64, reference, reason string) error {
	if !w.Active() || cents <= 0 || cents > w.Available() {
		return ErrInvalidBalance
	}
	return w.recordCtx(ctx, -cents, movementEntity{
		number:    reference,
		kind:      "pay",
		reference: reference,
		reason:    reason,
	})
}

func (w *LockedWallet) calcRecord(delta int64) (next int64, amount int64, direction string, err error) {
	if w.Balance < 0 || w.Frozen < 0 || w.Frozen > w.Balance {
		return 0, 0, "", ErrInvalidBalance
	}
	next = w.Balance + delta
	if (delta > 0 && next < w.Balance) || (delta < 0 && next > w.Balance) || next < w.Frozen {
		return 0, 0, "", ErrInvalidBalance
	}
	amount = delta
	direction = "in"
	if delta < 0 {
		amount = -delta
		direction = "out"
	}
	return next, amount, direction, nil
}

func (w *LockedWallet) recordCtx(ctx context.Context, delta int64, entry movementEntity) error {
	next, amount, direction, err := w.calcRecord(delta)
	if err != nil {
		return err
	}
	if _, err := db.Table("wallet_account").WhereEq("id", w.ID).Update(ctx, db.Values{
		"balance_cents": next,
		"version":       db.Raw("version + 1"),
	}); err != nil {
		return err
	}
	if err := db.Table("wallet_txn").Insert(ctx, db.Values{
		"txn_no":              entry.number,
		"user_id":             w.UserID,
		"wallet_account_id":   w.ID,
		"direction":           direction,
		"amount_cents":        amount,
		"balance_after_cents": next,
		"biz_type":            entry.kind,
		"biz_ref":             entry.reference,
		"note":                entry.reason,
	}); err != nil {
		return err
	}
	w.Balance = next
	return nil
}
