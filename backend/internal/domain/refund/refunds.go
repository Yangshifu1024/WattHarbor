// Package refund 实现自动/人工退款队列扫描、渠道对账与提交、双签人工退款审核及退款视图。
package refund

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"wattharbor/internal/domain/wallet"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/outbox"
)

var (
	// ErrConflict 表示退款单状态、支付单可退余额或渠道回执校验冲突。
	ErrConflict = errors.New("退款、渠道回执或支付不一致")
	// ErrUnsettled 表示实充已完成订单尚未生成费用回执，暂不可发起退款。
	ErrUnsettled = errors.New("充电费用尚未结算")
)

type refundIdentity struct {
	number  string
	payment uint64
	userID  uint64
	bizType string
	bizID   uint64
	cents   int64
}

type refundEntity struct {
	id       uint64
	identity refundIdentity
	policy   string
	status   string
	ready    bool
	attempts uint32
}

type paymentEntity struct {
	number      string
	userID      uint64
	bizID       uint64
	kind        string
	method      string
	transaction sql.NullString
	status      string
	total       int64
	paid        int64
	refunded    int64
}

type claim struct {
	refund  refundEntity
	request paychannel.RefundRequest
}

// Worker 执行待处理自动退款批次并与支付渠道对齐终态。
type Worker struct {
	db       *sql.DB
	provider *paychannel.Provider
}

// NewWorker 构造渠道退款执行器（provider 为 nil 时处于禁用空转状态）。
func NewWorker(db *sql.DB, provider *paychannel.Provider) *Worker {
	return &Worker{db: db, provider: provider}
}

// Enabled 返回是否配置了可用的退款执行渠道。
func (w *Worker) Enabled() bool {
	return w != nil && w.provider != nil
}

// Run 按秒定时扫描待执行退款，直至上下文取消并更新诊断快照。
func (w *Worker) Run(ctx context.Context, scanners *diagnostics.Scanners) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			return
		}
		runOnce := func() error {
			_, err := w.Batch(ctx)
			return err
		}
		var err error
		if scanners != nil {
			err = scanners.Run("refund dispatch", runOnce)
		} else {
			err = runOnce()
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("退款批次等待重试", "error", err)
		}
	}
}

// Batch 在 20 秒时间预算内领取最多 20 条到期自动退款并执行渠道提交或对账。
func (w *Worker) Batch(ctx context.Context) (int, error) {
	if !w.Enabled() {
		return 0, nil
	}
	batchCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	ids, err := dueRefundIDs(batchCtx, w.db)
	if err != nil {
		return 0, fmt.Errorf("读取待执行退款: %w", err)
	}
	completed := 0
	var firstErr error
	for _, id := range ids {
		if batchCtx.Err() != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("退款批次超时: %w", batchCtx.Err())
			}
			break
		}
		processed, err := w.executeOne(batchCtx, id)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if processed {
			completed++
		}
	}
	return completed, firstErr
}

func (w *Worker) executeOne(ctx context.Context, id uint64) (bool, error) {
	c, ok, err := claimRefund(ctx, w.db, id, w.provider.Name())
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			_ = markMissingReference(ctx, w.db, id)
			return false, errors.New("退款依赖的支付单或钱包记录已不存在")
		}
		if errors.Is(err, ErrConflict) {
			_ = deferConflictRefund(ctx, w.db, id)
		}
		return false, err
	}
	if !ok {
		return false, nil
	}

	attemptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	receipt, err := w.provider.QueryRefund(attemptCtx, c.request)
	if err != nil {
		_ = markUnknownOutcome(ctx, w.db, id)
		return false, err
	}
	if receipt == nil {
		if err := requireSettlement(attemptCtx, w.db, c.refund); err != nil {
			return false, err
		}
		created, err := w.provider.CreateRefund(attemptCtx, c.request)
		if err != nil {
			_ = markUnknownOutcome(ctx, w.db, id)
			return false, err
		}
		receipt = &created
	}
	if err := applyReceipt(ctx, w.db, c, *receipt); err != nil {
		return false, err
	}
	return true, nil
}

func dueRefundIDs(ctx context.Context, db *sql.DB) ([]uint64, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT id FROM refund_record WHERE execution_policy = 'automatic' AND biz_type IN ('charge', 'wallet_recharge')
		 AND status IN ('pending', 'processing') AND next_attempt_at <= UTC_TIMESTAMP(3) AND deleted_at IS NULL
		 ORDER BY next_attempt_at, id LIMIT 20`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var ids []uint64
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func deferConflictRefund(ctx context.Context, db *sql.DB, id uint64) error {
	_, err := db.ExecContext(
		ctx,
		`UPDATE refund_record SET next_attempt_at = UTC_TIMESTAMP(3) + INTERVAL 1 MINUTE,
		 failure_reason = '退款领取条件冲突，等待重新核对'
		 WHERE id = ? AND execution_policy = 'automatic' AND status IN ('pending', 'processing')
		 AND deleted_at IS NULL AND next_attempt_at <= UTC_TIMESTAMP(3)`,
		id,
	)
	return err
}

func markMissingReference(ctx context.Context, db *sql.DB, id uint64) error {
	_, err := db.ExecContext(
		ctx,
		"UPDATE refund_record SET status = 'failed', failure_reason = '退款依赖的支付单或钱包记录已不存在' WHERE id = ? AND status IN ('pending', 'processing') AND deleted_at IS NULL",
		id,
	)
	return err
}

func markUnknownOutcome(ctx context.Context, db *sql.DB, id uint64) error {
	_, err := db.ExecContext(
		ctx,
		"UPDATE refund_record SET failure_reason = 'provider result unknown; query scheduled' WHERE id = ? AND status = 'processing'",
		id,
	)
	return err
}

func loadRefundRow(ctx context.Context, tx *sql.Tx, id uint64, lock bool) (refundEntity, error) {
	q := `SELECT refund_no, payment_order_id, user_id, CAST(biz_type AS CHAR) AS biz_type, biz_id, refund_cents,
		 CAST(execution_policy AS CHAR) AS policy, CAST(status AS CHAR) AS status, retry_count,
		 next_attempt_at <= UTC_TIMESTAMP(3) AS ready FROM refund_record WHERE id = ?`
	if lock {
		q += " LIMIT 1 FOR UPDATE"
	} else {
		q += " AND deleted_at IS NULL LIMIT 1"
	}
	var r refundEntity
	r.id = id
	err := tx.QueryRowContext(ctx, q, id).Scan(
		&r.identity.number, &r.identity.payment, &r.identity.userID,
		&r.identity.bizType, &r.identity.bizID, &r.identity.cents,
		&r.policy, &r.status, &r.attempts, &r.ready,
	)
	return r, err
}

func loadPaymentRow(ctx context.Context, tx *sql.Tx, id uint64, includeDeleted bool) (paymentEntity, error) {
	q := `SELECT order_no, user_id, biz_id, CAST(biz_type AS CHAR) AS biz_type, CAST(pay_method AS CHAR) AS pay_method,
		 wechat_transaction_id, CAST(status AS CHAR) AS status, total_cents, paid_cents, refunded_cents
		 FROM payment_order WHERE id = ?`
	if !includeDeleted {
		q += " AND deleted_at IS NULL"
	}
	q += " LIMIT 1 FOR UPDATE"
	var p paymentEntity
	err := tx.QueryRowContext(ctx, q, id).Scan(
		&p.number, &p.userID, &p.bizID, &p.kind, &p.method,
		&p.transaction, &p.status, &p.total, &p.paid, &p.refunded,
	)
	return p, err
}

func lockRefundWallet(ctx context.Context, tx *sql.Tx, ref refundEntity) (*wallet.LockedWallet, error) {
	if ref.identity.bizType != "wallet_recharge" {
		return nil, nil
	}
	var wID uint64
	var cents int64
	if err := tx.QueryRowContext(ctx, "SELECT wallet_account_id, amount_cents FROM wallet_refund_part WHERE refund_record_id = ?", ref.id).Scan(&wID, &cents); err != nil {
		return nil, err
	}
	w, err := wallet.Lock(ctx, tx, ref.identity.userID)
	if err != nil {
		return nil, err
	}
	if cents != ref.identity.cents || wID != w.ID {
		return nil, ErrConflict
	}
	return w, nil
}

func claimRefund(ctx context.Context, db *sql.DB, id uint64, providerName string) (claim, bool, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return claim{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	initial, err := loadRefundRow(ctx, tx, id, false)
	if err != nil {
		return claim{}, false, err
	}
	if _, err := lockRefundWallet(ctx, tx, initial); err != nil {
		return claim{}, false, err
	}
	pay, err := loadPaymentRow(ctx, tx, initial.identity.payment, false)
	if err != nil {
		return claim{}, false, err
	}
	ref, err := loadRefundRow(ctx, tx, id, true)
	if err != nil {
		return claim{}, false, err
	}
	if ref.status == "success" || !ref.ready {
		return claim{}, false, nil
	}
	if initial.identity != ref.identity ||
		ref.policy != "automatic" ||
		(ref.status != "pending" && ref.status != "processing") ||
		(ref.identity.bizType != "charge" && ref.identity.bizType != "wallet_recharge") ||
		(pay.status != "paid" && pay.status != "partial_refunded") ||
		!validPaymentForRefund(pay, ref.identity) {
		return claim{}, false, ErrConflict
	}
	if !pay.transaction.Valid || pay.transaction.String == "" ||
		strings.HasPrefix(pay.transaction.String, "SIM") != (providerName == "simulation") {
		return claim{}, false, ErrConflict
	}
	if ref.identity.bizType == "charge" {
		var savedProvider sql.NullString
		if err := tx.QueryRowContext(
			ctx,
			"SELECT JSON_UNQUOTE(JSON_EXTRACT(params_json, '$.provider')) FROM charge_prepay WHERE payment_order_id = ?",
			ref.identity.payment,
		).Scan(&savedProvider); err != nil {
			return claim{}, false, err
		}
		if !savedProvider.Valid || savedProvider.String != providerName {
			return claim{}, false, ErrConflict
		}
	}
	reserved, err := sumReservedRefunds(ctx, tx, ref.identity.payment, &id)
	if err != nil {
		return claim{}, false, err
	}
	if reserved > pay.paid-pay.refunded-ref.identity.cents {
		return claim{}, false, ErrConflict
	}
	req := paychannel.RefundRequest{
		RefundNo:        ref.identity.number,
		MerchantOrderNo: pay.number,
		TransactionID:   pay.transaction.String,
		TotalCents:      pay.total,
		RefundCents:     ref.identity.cents,
	}
	shift := min(ref.attempts, 7)
	backoff := uint32(30) << shift
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE refund_record SET status = 'processing', retry_count = retry_count + 1, next_attempt_at = UTC_TIMESTAMP(3) + INTERVAL ? SECOND WHERE id = ?",
		backoff, id,
	); err != nil {
		return claim{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return claim{}, false, err
	}
	return claim{refund: ref, request: req}, true, nil
}

func validPaymentForRefund(pay paymentEntity, ref refundIdentity) bool {
	return pay.userID == ref.userID &&
		pay.bizID == ref.bizID &&
		pay.kind == ref.bizType &&
		pay.method == "wechat" &&
		pay.paid == pay.total &&
		pay.paid > 0 &&
		pay.refunded >= 0 &&
		pay.refunded <= pay.paid &&
		ref.cents > 0 &&
		ref.cents <= pay.paid-pay.refunded
}

func sumReservedRefunds(ctx context.Context, tx *sql.Tx, paymentID uint64, excluding *uint64) (int64, error) {
	q := "SELECT refund_cents FROM refund_record WHERE status IN ('pending', 'processing') AND deleted_at IS NULL AND payment_order_id = ?"
	args := []any{paymentID}
	if excluding != nil {
		q += " AND id <> ?"
		args = append(args, *excluding)
	}
	q += " FOR UPDATE"
	rows, err := tx.QueryContext(ctx, q, args...)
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
			return 0, ErrConflict
		}
		next := sum + c
		if next < sum {
			return 0, ErrConflict
		}
		sum = next
	}
	return sum, rows.Err()
}

func lockedOrderSettlement(ctx context.Context, tx *sql.Tx, orderID uint64, bizStatus string, started bool) error {
	if started && bizStatus == "completed" {
		var hit uint64
		err := tx.QueryRowContext(ctx, "SELECT charge_order_id FROM charge_fee_receipt WHERE charge_order_id = ? FOR SHARE", orderID).Scan(&hit)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnsettled
		}
		return err
	}
	return nil
}

func requireSettlement(ctx context.Context, db *sql.DB, ref refundEntity) error {
	if ref.identity.bizType != "charge" || ref.identity.bizID == 0 {
		return nil
	}
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := loadPaymentRow(ctx, tx, ref.identity.payment, false); err != nil {
		return err
	}
	var bizStatus string
	var startedAt sql.NullTime
	if err := tx.QueryRowContext(
		ctx,
		"SELECT CAST(business_status AS CHAR), started_at FROM charge_order WHERE id = ? AND deleted_at IS NULL LIMIT 1 FOR SHARE",
		ref.identity.bizID,
	).Scan(&bizStatus, &startedAt); err != nil {
		return err
	}
	settledErr := lockedOrderSettlement(ctx, tx, ref.identity.bizID, bizStatus, startedAt.Valid)
	if err := tx.Commit(); err != nil {
		return err
	}
	if errors.Is(settledErr, ErrUnsettled) {
		_, _ = db.ExecContext(
			ctx,
			"UPDATE refund_record SET failure_reason = '充电费用尚未结算，保留原退款号等待费用回执' WHERE id = ? AND status = 'processing'",
			ref.id,
		)
	}
	return settledErr
}

func applyReceipt(ctx context.Context, db *sql.DB, c claim, receipt paychannel.RefundReceipt) error {
	if receipt.Original != c.request || receipt.RefundID == "" || len(receipt.RefundID) > 64 {
		return ErrConflict
	}
	switch receipt.Status {
	case "PROCESSING":
		return nil
	case "ABNORMAL":
		_, err := db.ExecContext(
			ctx,
			"UPDATE refund_record SET wechat_refund_id = ?, failure_reason = '渠道退款异常，需在商户平台核实；资金保持预占' WHERE id = ? AND status = 'processing'",
			receipt.RefundID, c.refund.id,
		)
		return err
	case "CLOSED":
		return closeChannelRefund(ctx, db, c.refund, receipt.RefundID)
	case "SUCCESS":
		if receipt.SuccessAt == nil {
			return ErrConflict
		}
		return confirmChannelRefund(ctx, db, c, receipt.RefundID, *receipt.SuccessAt)
	default:
		return ErrConflict
	}
}

func closeChannelRefund(ctx context.Context, db *sql.DB, original refundEntity, providerRefundID string) error {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	w, err := lockRefundWallet(ctx, tx, original)
	if err != nil {
		return err
	}
	ref, err := loadRefundRow(ctx, tx, original.id, true)
	if err != nil {
		return err
	}
	if ref.identity != original.identity {
		return ErrConflict
	}
	if ref.status == "failed" {
		return nil
	}
	if ref.status != "processing" {
		return ErrConflict
	}
	if err := finishRefundWallet(ctx, tx, ref, w, false); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE refund_record SET status = 'failed', wechat_refund_id = ?, failure_reason = 'provider refund CLOSED' WHERE id = ?",
		providerRefundID, ref.id,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func finishRefundWallet(ctx context.Context, tx *sql.Tx, ref refundEntity, w *wallet.LockedWallet, succeeded bool) error {
	if w == nil {
		return nil
	}
	var wid uint64
	var cents int64
	var settled bool
	if err := tx.QueryRowContext(
		ctx,
		"SELECT wallet_account_id, amount_cents, settled FROM wallet_refund_part WHERE refund_record_id = ? FOR UPDATE",
		ref.id,
	).Scan(&wid, &cents, &settled); err != nil {
		return err
	}
	if settled || wid != w.ID || cents != ref.identity.cents {
		return ErrConflict
	}
	sucNo := ""
	if succeeded {
		sucNo = ref.identity.number
	}
	if err := w.FinishChannelRefund(ctx, tx, cents, sucNo); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE wallet_refund_part SET settled = TRUE WHERE refund_record_id = ?", ref.id)
	return err
}

func confirmChannelRefund(ctx context.Context, db *sql.DB, c claim, providerRefundID string, at time.Time) error {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	w, err := lockRefundWallet(ctx, tx, c.refund)
	if err != nil {
		return err
	}
	pay, err := loadPaymentRow(ctx, tx, c.refund.identity.payment, true)
	if err != nil {
		return err
	}
	ref, err := loadRefundRow(ctx, tx, c.refund.id, true)
	if err != nil {
		return err
	}
	if ref.identity != c.refund.identity {
		return ErrConflict
	}

	var savedRefundID string
	err = tx.QueryRowContext(ctx, "SELECT wechat_refund_id FROM refund_success_receipt WHERE refund_record_id = ? FOR UPDATE", ref.id).Scan(&savedRefundID)
	if err == nil {
		if ref.status == "success" && savedRefundID == providerRefundID {
			return nil
		}
		return ErrConflict
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	if ref.status != "processing" ||
		!validPaymentForRefund(pay, ref.identity) ||
		pay.total != c.request.TotalCents ||
		pay.number != c.request.MerchantOrderNo ||
		!pay.transaction.Valid || pay.transaction.String != c.request.TransactionID {
		return ErrConflict
	}

	if _, err := tx.ExecContext(ctx, "INSERT INTO refund_success_receipt (refund_record_id, wechat_refund_id) VALUES (?, ?)", ref.id, providerRefundID); err != nil {
		return err
	}
	refunded := pay.refunded + ref.identity.cents
	status := "partial_refunded"
	if refunded == pay.paid {
		status = "refunded"
	}
	if _, err := tx.ExecContext(ctx, "UPDATE payment_order SET refunded_cents = ?, status = ? WHERE id = ?", refunded, status, ref.identity.payment); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE refund_record SET status = 'success', wechat_refund_id = ?, completed_at = ?, failure_reason = NULL WHERE id = ?",
		providerRefundID, dbtime.FormatMySQLParam(at.UTC()), ref.id,
	); err != nil {
		return err
	}
	if err := finishRefundWallet(ctx, tx, ref, w, true); err != nil {
		return err
	}
	// 订单业务履约状态（business_status）与支付资金状态（payment_status）严格正交：
	// 任何自动或人工退款仅同步 payment_status，绝不改写 business_status；
	// payment_status 不设 refunding 枚举，在途退款进度由查询层根据 refund_record 实时派生。
	if ref.identity.bizType == "charge" {
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE charge_order SET payment_status = ? WHERE payment_order_id = ? AND user_id = ?",
			status, ref.identity.payment, ref.identity.userID,
		); err != nil {
			return err
		}
	}
	sum := sha256.Sum256([]byte("refund-success:" + ref.identity.number))
	evID := "RS" + hex.EncodeToString(sum[:16])
	if err := outbox.Enqueue(ctx, tx, evID, "refund_succeeded_stream", map[string]any{
		"event_id":           evID,
		"refund_no":          ref.identity.number,
		"payment_order_id":   ref.identity.payment,
		"charge_order_id":    ref.identity.bizID,
		"user_id":            ref.identity.userID,
		"refund_cents":       ref.identity.cents,
		"provider_refund_id": providerRefundID,
	}); err != nil {
		return err
	}
	return tx.Commit()
}
