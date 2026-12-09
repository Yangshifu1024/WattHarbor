package refund

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
)

// ManualRequest 描述管理员针对充电订单发起人工退款的参数。
type ManualRequest struct {
	RequestID   string `json:"request_id"`
	AmountCents int64  `json:"amount_cents"`
	Reason      string `json:"reason"`
}

// Valid 校验手工退款请求号、正分值与原因长度。
func (r ManualRequest) Valid() bool {
	if len(r.RequestID) != 36 {
		return false
	}
	if _, err := uuid.Parse(r.RequestID); err != nil {
		return false
	}
	return r.AmountCents > 0 && ValidReason(r.Reason)
}

// ReviewRequest 描述双签审核/拒绝人工退款的意见载荷。
type ReviewRequest struct {
	ApproveComment string `json:"approve_comment"`
	Reason         string `json:"reason"`
}

// ValidReason 校验原因/审批意见非空且不超过 255 字符。
func ValidReason(text string) bool {
	return strings.TrimSpace(text) != "" && utf8.RuneCountInString(text) <= 255
}

// ManualCreated 描述提交人工退款后的退款单号与是否为首次新建记录标志。
type ManualCreated struct {
	Number      string
	NewRecordID *uint64
}

// CreateManual 在事务中加锁订单、支付单与在途预占，按 request_id 幂等生成人工待审退款记录。
func CreateManual(ctx context.Context, tx *sql.Tx, actorID, orderID uint64, input ManualRequest) (ManualCreated, error) {
	var paymentID sql.NullInt64
	if err := tx.QueryRowContext(
		ctx,
		"SELECT payment_order_id FROM charge_order WHERE id = ? AND deleted_at IS NULL LIMIT 1",
		orderID,
	).Scan(&paymentID); err != nil {
		return ManualCreated{}, err
	}
	if !paymentID.Valid || paymentID.Int64 <= 0 {
		return ManualCreated{}, sql.ErrNoRows
	}
	payID := uint64(paymentID.Int64)
	pay, err := loadPaymentRow(ctx, tx, payID, false)
	if err != nil {
		return ManualCreated{}, err
	}

	payloadObj := map[string]any{
		"actor_id":     actorID,
		"order_id":     orderID,
		"amount_cents": input.AmountCents,
		"reason":       input.Reason,
	}
	payloadRaw, err := json.Marshal(payloadObj)
	if err != nil {
		return ManualCreated{}, err
	}

	var storedPayloadRaw string
	var storedRefundNo sql.NullString
	err = tx.QueryRowContext(
		ctx,
		"SELECT payload_json, refund_no FROM manual_refund_request WHERE request_id = ? FOR UPDATE",
		input.RequestID,
	).Scan(&storedPayloadRaw, &storedRefundNo)
	if err == nil {
		var a, b any
		_ = json.Unmarshal([]byte(storedPayloadRaw), &a)
		_ = json.Unmarshal(payloadRaw, &b)
		na, _ := json.Marshal(a)
		nb, _ := json.Marshal(b)
		if string(na) != string(nb) || !storedRefundNo.Valid {
			return ManualCreated{}, ErrConflict
		}
		return ManualCreated{Number: storedRefundNo.String}, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return ManualCreated{}, err
	}

	var userID uint64
	var bizStatus string
	var startedAt sql.NullTime
	var currentPay sql.NullInt64
	if err := tx.QueryRowContext(
		ctx,
		"SELECT user_id, CAST(business_status AS CHAR), started_at, payment_order_id FROM charge_order WHERE id = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
		orderID,
	).Scan(&userID, &bizStatus, &startedAt, &currentPay); err != nil {
		return ManualCreated{}, err
	}
	if !currentPay.Valid || uint64(currentPay.Int64) != payID ||
		(bizStatus != "completed" && bizStatus != "cancelled" && bizStatus != "failed") ||
		pay.userID != userID ||
		pay.method != "wechat" ||
		(pay.status != "paid" && pay.status != "partial_refunded") ||
		input.AmountCents > pay.paid-pay.refunded {
		return ManualCreated{}, ErrConflict
	}
	if err := lockedOrderSettlement(ctx, tx, orderID, bizStatus, startedAt.Valid); err != nil {
		return ManualCreated{}, err
	}
	reserved, err := sumReservedRefunds(ctx, tx, payID, nil)
	if err != nil {
		return ManualCreated{}, err
	}
	if reserved > pay.paid-pay.refunded-input.AmountCents {
		return ManualCreated{}, ErrConflict
	}

	sum := sha256.Sum256([]byte(input.RequestID))
	number := "MR" + hex.EncodeToString(sum[:16])
	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO refund_record (refund_no, payment_order_id, user_id, biz_type, biz_id, refund_cents,
		 reason, status, execution_policy, next_attempt_at, created_month)
		 VALUES (?, ?, ?, 'charge', ?, ?, ?, 'pending', 'manual_review', UTC_TIMESTAMP(3),
		 UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)`,
		number, payID, userID, orderID, input.AmountCents, input.Reason,
	)
	if err != nil {
		return ManualCreated{}, err
	}
	recID64, err := res.LastInsertId()
	if err != nil {
		return ManualCreated{}, err
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO manual_refund_request (request_id, payload_json, refund_no) VALUES (?, ?, ?)",
		input.RequestID, string(payloadRaw), number,
	); err != nil {
		return ManualCreated{}, err
	}
	recID := uint64(recID64)
	return ManualCreated{Number: number, NewRecordID: &recID}, nil
}

// ReviewManual 执行人工退款双签审批或驳回（一审待二审 -> 二审放行自动执行，且一审须具备审核权限并异于二审）。
func ReviewManual(ctx context.Context, tx *sql.Tx, refundNo string, actorID uint64, approve bool, input ReviewRequest) (uint64, string, error) {
	id, err := findRefundIDByNo(ctx, tx, refundNo, false)
	if err != nil {
		return 0, "", err
	}
	initial, err := loadRefundRow(ctx, tx, id, false)
	if err != nil {
		return 0, "", err
	}
	pay, err := loadPaymentRow(ctx, tx, initial.identity.payment, false)
	if err != nil {
		return 0, "", err
	}
	ref, err := loadRefundRow(ctx, tx, id, true)
	if err != nil {
		return 0, "", err
	}
	if initial.identity != ref.identity || ref.status != "pending" || ref.policy != "manual_review" {
		return 0, "", ErrConflict
	}

	var storedSnapRaw string
	var firstSigner uint64
	var secondSigner sql.NullInt64
	hasReview := false
	err = tx.QueryRowContext(
		ctx,
		"SELECT snapshot_json, first_signer, second_signer FROM refund_review WHERE refund_record_id = ? FOR UPDATE",
		id,
	).Scan(&storedSnapRaw, &firstSigner, &secondSigner)
	if err == nil {
		hasReview = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return 0, "", err
	}

	if !approve {
		if _, err := tx.ExecContext(ctx, "INSERT INTO refund_rejection (refund_record_id, actor_id, reason) VALUES (?, ?, ?)", id, actorID, input.Reason); err != nil {
			return 0, "", err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE refund_record SET status = 'rejected', failure_reason = ? WHERE id = ?", input.Reason, id); err != nil {
			return 0, "", err
		}
		return id, "rejected", nil
	}

	ident := ref.identity
	if pay.method != "wechat" || pay.userID != ident.userID || pay.bizID != ident.bizID || pay.kind != ident.bizType ||
		ident.cents <= 0 || ident.cents > pay.paid-pay.refunded {
		return 0, "", ErrConflict
	}
	if ident.bizType == "charge" {
		var bizStatus string
		var startedAt sql.NullTime
		if err := tx.QueryRowContext(
			ctx,
			"SELECT CAST(business_status AS CHAR), started_at FROM charge_order WHERE id = ? AND deleted_at IS NULL LIMIT 1 FOR SHARE",
			ident.bizID,
		).Scan(&bizStatus, &startedAt); err != nil {
			return 0, "", err
		}
		if err := lockedOrderSettlement(ctx, tx, ident.bizID, bizStatus, startedAt.Valid); err != nil {
			return 0, "", err
		}
	}

	snapObj := map[string]any{
		"refund_no":        ident.number,
		"payment_order_id": ident.payment,
		"user_id":          ident.userID,
		"biz_type":         ident.bizType,
		"biz_id":           ident.bizID,
		"refund_cents":     ident.cents,
	}
	snapBytes, err := json.Marshal(snapObj)
	if err != nil {
		return 0, "", err
	}

	if hasReview {
		var sa, sb any
		_ = json.Unmarshal([]byte(storedSnapRaw), &sa)
		_ = json.Unmarshal(snapBytes, &sb)
		nsa, _ := json.Marshal(sa)
		nsb, _ := json.Marshal(sb)
		if firstSigner == actorID || secondSigner.Valid || string(nsa) != string(nsb) {
			return 0, "", ErrConflict
		}
		okPerm, err := identity.HasFinancePermission(ctx, tx, firstSigner, rbac.PermOrderRefundReview)
		if err != nil {
			return 0, "", err
		}
		if !okPerm {
			return 0, "", ErrConflict
		}
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE refund_review SET second_signer = ?, second_comment = ?, approved_at = UTC_TIMESTAMP(3) WHERE refund_record_id = ?",
			actorID, input.ApproveComment, id,
		); err != nil {
			return 0, "", err
		}
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE refund_record SET execution_policy = 'automatic', next_attempt_at = UTC_TIMESTAMP(3) WHERE id = ?",
			id,
		); err != nil {
			return 0, "", err
		}
		return id, "approved", nil
	}

	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO refund_review (refund_record_id, snapshot_json, first_signer, first_comment) VALUES (?, ?, ?, ?)",
		id, string(snapBytes), actorID, input.ApproveComment,
	); err != nil {
		return 0, "", err
	}
	return id, "awaiting_second", nil
}

// RetryManual 将自动策略的待重试退款单立即排期执行。
func RetryManual(ctx context.Context, tx *sql.Tx, refundNo string) (uint64, error) {
	id, err := findRefundIDByNo(ctx, tx, refundNo, true)
	if err != nil {
		return 0, err
	}
	ref, err := loadRefundRow(ctx, tx, id, true)
	if err != nil {
		return 0, err
	}
	if ref.policy != "automatic" || (ref.status != "pending" && ref.status != "processing") {
		return 0, ErrConflict
	}
	if _, err := tx.ExecContext(ctx, "UPDATE refund_record SET next_attempt_at = UTC_TIMESTAMP(3) WHERE id = ?", id); err != nil {
		return 0, err
	}
	return id, nil
}

func findRefundIDByNo(ctx context.Context, tx *sql.Tx, number string, lock bool) (uint64, error) {
	q := "SELECT id FROM refund_record WHERE refund_no = ? AND deleted_at IS NULL LIMIT 1"
	if lock {
		q += " FOR UPDATE"
	}
	var id uint64
	err := tx.QueryRowContext(ctx, q, number).Scan(&id)
	return id, err
}
