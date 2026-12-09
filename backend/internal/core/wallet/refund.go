package wallet

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"wattharbor/internal/platform/mysql"
)

var (
	// ErrRefundConflict 表示钱包退款请求冲突或原充值可退来源额度不足。
	ErrRefundConflict = errors.New("退款申请或来源额度冲突")
	// ErrRefundInsufficient 表示钱包可用余额不足。
	ErrRefundInsufficient = errors.New("钱包可用余额不足")
	// ErrRefundFrozen 表示钱包当前处于冻结状态。
	ErrRefundFrozen = errors.New("钱包已冻结")
)

// RefundRequest 描述用户提交的钱包退款请求。
type RefundRequest struct {
	RequestID   string `json:"request_id"`
	AmountCents int64  `json:"amount_cents"`
	Reason      string `json:"reason"`
}

// RefundReply 描述钱包退款申请或风控拦截的幂等回执。
type RefundReply struct {
	RequestID   string `json:"request_id"`
	Status      string `json:"status"`
	RefundCents int64  `json:"refund_cents"`
}

type rechargeSource struct {
	id            uint64
	bizID         uint64
	paid          int64
	total         int64
	refunded      int64
	transactionID sql.NullString
}

// RequestRefund 在写事务中按先钱包后来源与退款的顺序持久化钱包退款申请并触发频次风控检查。
func RequestRefund(ctx context.Context, db *sql.DB, userID uint64, input RefundRequest) (RefundReply, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return RefundReply{}, err
	}
	defer func() { _ = tx.Rollback() }()

	w, err := Lock(ctx, tx, userID)
	if err != nil {
		return RefundReply{}, err
	}
	reason := strings.TrimSpace(input.Reason)

	var priorOwner uint64
	var priorCents int64
	var savedReason, respRaw sql.NullString
	err = tx.QueryRowContext(
		ctx,
		"SELECT user_id, amount_cents, reason, response_json FROM wallet_refund_request WHERE request_id = ?",
		input.RequestID,
	).Scan(&priorOwner, &priorCents, &savedReason, &respRaw)
	if err == nil {
		if priorOwner != userID || priorCents != input.AmountCents || savedReason.String != reason || !respRaw.Valid {
			return RefundReply{}, ErrRefundConflict
		}
		var reply RefundReply
		if err := json.Unmarshal([]byte(respRaw.String), &reply); err != nil {
			return RefundReply{}, ErrRefundConflict
		}
		if reply.RequestID != input.RequestID || reply.RefundCents != priorCents {
			return RefundReply{}, ErrRefundConflict
		}
		if err := tx.Commit(); err != nil {
			return RefundReply{}, err
		}
		return reply, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return RefundReply{}, err
	}

	if !w.Active() {
		return RefundReply{}, ErrRefundFrozen
	}
	if w.Available() < input.AmountCents {
		return RefundReply{}, ErrRefundInsufficient
	}

	var reasonParam any
	if reason != "" {
		reasonParam = reason
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO wallet_refund_request (request_id, user_id, amount_cents, reason) VALUES (?, ?, ?, ?)",
		input.RequestID, userID, input.AmountCents, reasonParam,
	); err != nil {
		if mysql.IsUniqueViolation(err) {
			return RefundReply{}, ErrRefundConflict
		}
		return RefundReply{}, err
	}

	var recent int64
	if err := tx.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM wallet_refund_request WHERE user_id = ? AND created_at >= UTC_TIMESTAMP(3) - INTERVAL 5 MINUTE",
		userID,
	).Scan(&recent); err != nil {
		return RefundReply{}, err
	}

	status := "accepted"
	if recent >= 3 {
		if err := freezeForReview(ctx, tx, w, input.RequestID); err != nil {
			return RefundReply{}, err
		}
		status = "manual_review"
	} else {
		if err := ReserveRefundSources(ctx, tx, w, input.RequestID, input.AmountCents, reason); err != nil {
			return RefundReply{}, err
		}
	}

	reply := RefundReply{
		RequestID:   input.RequestID,
		Status:      status,
		RefundCents: input.AmountCents,
	}
	respBytes, err := json.Marshal(reply)
	if err != nil {
		return RefundReply{}, err
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE wallet_refund_request SET response_json = ? WHERE request_id = ?",
		string(respBytes), input.RequestID,
	); err != nil {
		return RefundReply{}, err
	}
	if err := tx.Commit(); err != nil {
		return RefundReply{}, err
	}
	return reply, nil
}

func freezeForReview(ctx context.Context, tx *sql.Tx, w *LockedWallet, reqID string) error {
	res, err := tx.ExecContext(
		ctx,
		"INSERT INTO risk_freeze_log (user_id, trigger_rule, frozen_action, reason) VALUES (?, 'wallet_refund_frequency', 'wallet', 'wallet refund frequency')",
		w.UserID,
	)
	if err != nil {
		return err
	}
	freezeID, err := res.LastInsertId()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO wallet_risk_freeze_link (request_id, freeze_id) VALUES (?, ?)", reqID, freezeID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE wallet_account SET status = 'frozen', version = version + 1 WHERE id = ?", w.ID)
	return err
}

// ReserveRefundSources 在已持钱包锁的前提下分摊原充值渠道单并预占钱包余额。
func ReserveRefundSources(ctx context.Context, tx *sql.Tx, w *LockedWallet, reqID string, cents int64, reason string) error {
	if cents <= 0 || cents > w.Available() {
		return ErrRefundConflict
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM wallet_refund_part WHERE request_id = ?)", reqID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return ErrRefundConflict
	}

	sources, err := lockRefundableSources(ctx, tx, w.UserID)
	if err != nil {
		return err
	}
	left := cents
	for _, pay := range sources {
		if pay.paid != pay.total || pay.paid <= 0 || pay.refunded < 0 || pay.refunded > pay.paid ||
			!pay.transactionID.Valid || pay.transactionID.String == "" {
			continue
		}
		pending, err := reservedRefundForPayment(ctx, tx, pay.id)
		if err != nil {
			return err
		}
		avail := pay.paid - pay.refunded - pending
		if avail <= 0 {
			continue
		}
		amount := min(left, avail)
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", reqID, pay.id)))
		refundNo := "WR" + hex.EncodeToString(sum[:16])

		res, err := tx.ExecContext(
			ctx,
			`INSERT INTO refund_record (refund_no, payment_order_id, user_id, biz_type, biz_id, refund_cents,
			 reason, status, execution_policy, created_month)
			 VALUES (?, ?, ?, 'wallet_recharge', ?, ?, ?, 'pending', 'automatic',
			 UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)`,
			refundNo, pay.id, w.UserID, pay.bizID, amount, reason,
		)
		if err != nil {
			return err
		}
		refundID, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			"INSERT INTO wallet_refund_part (refund_record_id, request_id, wallet_account_id, amount_cents) VALUES (?, ?, ?, ?)",
			refundID, reqID, w.ID, amount,
		); err != nil {
			return err
		}
		left -= amount
		if left == 0 {
			break
		}
	}
	if left != 0 {
		return ErrRefundConflict
	}
	return w.ReserveRefund(ctx, tx, cents)
}

func lockRefundableSources(ctx context.Context, tx *sql.Tx, userID uint64) ([]rechargeSource, error) {
	const refundableCond = " AND biz_type = 'wallet_recharge' AND pay_method = 'wechat' AND status IN ('paid', 'partial_refunded') AND deleted_at IS NULL"
	idRows, err := tx.QueryContext(ctx, "SELECT id FROM payment_order WHERE user_id = ?"+refundableCond+" ORDER BY id", userID)
	if err != nil {
		return nil, err
	}
	var ids []uint64
	for idRows.Next() {
		var id uint64
		if err := idRows.Scan(&id); err != nil {
			_ = idRows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := idRows.Close(); err != nil {
		return nil, err
	}
	if err := idRows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}

	ph := make([]string, len(ids))
	args := make([]any, 0, len(ids)+1)
	for i, id := range ids {
		ph[i] = "?"
		args = append(args, id)
	}
	args = append(args, userID)

	rows, err := tx.QueryContext(
		ctx,
		"SELECT id, biz_id, paid_cents, total_cents, refunded_cents, wechat_transaction_id FROM payment_order FORCE INDEX (PRIMARY) WHERE id IN ("+
			strings.Join(ph, ",")+") AND user_id = ?"+refundableCond+" ORDER BY id FOR UPDATE",
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []rechargeSource
	for rows.Next() {
		var s rechargeSource
		if err := rows.Scan(&s.id, &s.bizID, &s.paid, &s.total, &s.refunded, &s.transactionID); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func reservedRefundForPayment(ctx context.Context, tx *sql.Tx, paymentID uint64) (int64, error) {
	rows, err := tx.QueryContext(
		ctx,
		"SELECT refund_cents FROM refund_record WHERE payment_order_id = ? AND status IN ('pending', 'processing') AND deleted_at IS NULL FOR UPDATE",
		paymentID,
	)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()

	var sum int64
	for rows.Next() {
		var c int64
		if err := rows.Scan(&c); err != nil {
			return 0, err
		}
		if c <= 0 {
			return 0, ErrRefundConflict
		}
		next := sum + c
		if next < sum {
			return 0, ErrRefundConflict
		}
		sum = next
	}
	return sum, rows.Err()
}
