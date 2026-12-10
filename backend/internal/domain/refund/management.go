package refund

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/charging/orderscope"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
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

type manualRequestRowEntity struct {
	PayloadJSON string         `db:"payload_json"`
	RefundNo    sql.NullString `db:"refund_no"`
}

type manualOrderRowEntity struct {
	UserID         uint64        `db:"user_id"`
	BusinessStatus string        `db:"business_status"`
	StartedAt      sql.NullTime  `db:"started_at"`
	PaymentOrderID sql.NullInt64 `db:"payment_order_id"`
}

type refundReviewRowEntity struct {
	SnapshotJSON string        `db:"snapshot_json"`
	FirstSigner  uint64        `db:"first_signer"`
	SecondSigner sql.NullInt64 `db:"second_signer"`
}

type chargeSettlementRowEntity struct {
	BusinessStatus string       `db:"business_status"`
	StartedAt      sql.NullTime `db:"started_at"`
}

func buildManualPayload(actorID, orderID uint64, input ManualRequest) ([]byte, error) {
	return json.Marshal(map[string]any{
		"actor_id":     actorID,
		"order_id":     orderID,
		"amount_cents": input.AmountCents,
		"reason":       input.Reason,
	})
}

func jsonStringsEqual(aRaw, bRaw []byte) bool {
	var a, b any
	_ = json.Unmarshal(aRaw, &a)
	_ = json.Unmarshal(bRaw, &b)
	na, _ := json.Marshal(a)
	nb, _ := json.Marshal(b)
	return string(na) == string(nb)
}

func manualRefundNumber(requestID string) string {
	sum := sha256.Sum256([]byte(requestID))
	return "MR" + hex.EncodeToString(sum[:16])
}

func buildReviewSnapshot(ident refundIdentityEntity) ([]byte, error) {
	return json.Marshal(map[string]any{
		"refund_no":        ident.number,
		"payment_order_id": ident.payment,
		"user_id":          ident.userID,
		"biz_type":         ident.bizType,
		"biz_id":           ident.bizID,
		"refund_cents":     ident.cents,
	})
}

// CreateManualCtx 在 ctx 事务中加锁订单、支付单与在途预占，按 request_id 幂等生成人工待审退款记录。
func CreateManualCtx(ctx context.Context, actorID, orderID uint64, input ManualRequest, ds scope.DataScope) (ManualCreated, error) {
	orderQuery := orderscope.Apply(db.Table("charge_order as c"), ds, "c").
		WhereEq("c.id", orderID).WhereNull("c.deleted_at")
	paymentID, err := orderQuery.Value[sql.NullInt64](ctx, "c.payment_order_id")
	if err != nil {
		return ManualCreated{}, err
	}
	if !paymentID.Valid || paymentID.Int64 <= 0 {
		return ManualCreated{}, sql.ErrNoRows
	}
	payID := uint64(paymentID.Int64)
	pay, err := loadPaymentRowCtx(ctx, payID, false)
	if err != nil {
		return ManualCreated{}, err
	}
	if err := orderscope.RequireCtx(ctx, orderID, ds); err != nil {
		return ManualCreated{}, err
	}

	payloadRaw, err := buildManualPayload(actorID, orderID, input)
	if err != nil {
		return ManualCreated{}, err
	}

	stored, err := db.Table("manual_refund_request").
		Select("payload_json", "refund_no").
		WhereEq("request_id", input.RequestID).
		LockForUpdate().
		First[manualRequestRowEntity](ctx)
	if err == nil {
		if !jsonStringsEqual([]byte(stored.PayloadJSON), payloadRaw) || !stored.RefundNo.Valid {
			return ManualCreated{}, ErrConflict
		}
		return ManualCreated{Number: stored.RefundNo.String}, nil
	} else if !db.IsNotFound(err) {
		return ManualCreated{}, err
	}

	ord, err := orderQuery.
		Select("user_id").
		SelectRaw("CAST(business_status AS CHAR) AS business_status").
		Select("started_at", "payment_order_id").
		LockForUpdate().
		First[manualOrderRowEntity](ctx)
	if err != nil {
		return ManualCreated{}, err
	}
	if !ord.PaymentOrderID.Valid || uint64(ord.PaymentOrderID.Int64) != payID ||
		(ord.BusinessStatus != "completed" && ord.BusinessStatus != "cancelled" && ord.BusinessStatus != "failed") ||
		pay.userID != ord.UserID ||
		pay.method != "wechat" ||
		(pay.status != "paid" && pay.status != "partial_refunded") ||
		input.AmountCents > pay.paid-pay.refunded {
		return ManualCreated{}, ErrConflict
	}
	if err := lockedOrderSettlementCtx(ctx, orderID, ord.BusinessStatus, ord.StartedAt.Valid); err != nil {
		return ManualCreated{}, err
	}
	reserved, err := sumReservedRefundsCtx(ctx, payID, nil)
	if err != nil {
		return ManualCreated{}, err
	}
	if reserved > pay.paid-pay.refunded-input.AmountCents {
		return ManualCreated{}, ErrConflict
	}

	number := manualRefundNumber(input.RequestID)
	recID64, err := db.Table("refund_record").InsertGetID(ctx, db.Values{
		"refund_no":        number,
		"payment_order_id": payID,
		"user_id":          ord.UserID,
		"biz_type":         "charge",
		"biz_id":           orderID,
		"refund_cents":     input.AmountCents,
		"reason":           input.Reason,
		"status":           "pending",
		"execution_policy": "manual_review",
		"next_attempt_at":  db.Raw("UTC_TIMESTAMP(3)"),
	})
	if err != nil {
		return ManualCreated{}, err
	}
	if err := db.Table("manual_refund_request").Insert(ctx, db.Values{
		"request_id":   input.RequestID,
		"payload_json": string(payloadRaw),
		"refund_no":    number,
	}); err != nil {
		return ManualCreated{}, err
	}
	recID := uint64(recID64)
	return ManualCreated{Number: number, NewRecordID: &recID}, nil
}

// ReviewManualCtx 在 ctx 事务中执行人工退款双签审批或驳回。
func ReviewManualCtx(ctx context.Context, refundNo string, actorID uint64, approve bool, input ReviewRequest, ds scope.DataScope) (uint64, string, error) {
	id, err := findRefundIDByNoCtx(ctx, refundNo, false, ds)
	if err != nil {
		return 0, "", err
	}
	initial, err := loadRefundRowCtx(ctx, id, false)
	if err != nil {
		return 0, "", err
	}
	pay, err := loadPaymentRowCtx(ctx, initial.identity.payment, false)
	if err != nil {
		return 0, "", err
	}
	ref, err := loadRefundRowCtx(ctx, id, true)
	if err != nil {
		return 0, "", err
	}
	if initial.identity != ref.identity || ref.status != "pending" || ref.policy != "manual_review" {
		return 0, "", ErrConflict
	}

	rev, err := db.Table("refund_review").
		Select("snapshot_json", "first_signer", "second_signer").
		WhereEq("refund_record_id", id).
		LockForUpdate().
		First[refundReviewRowEntity](ctx)
	hasReview := err == nil
	if err != nil && !db.IsNotFound(err) {
		return 0, "", err
	}

	if !approve {
		if err := db.Table("refund_rejection").Insert(ctx, db.Values{
			"refund_record_id": id,
			"actor_id":         actorID,
			"reason":           input.Reason,
		}); err != nil {
			return 0, "", err
		}
		if _, err := db.Table("refund_record").WhereEq("id", id).Update(ctx, db.Values{
			"status":         "rejected",
			"failure_reason": input.Reason,
		}); err != nil {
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
		ord, err := db.Table("charge_order").
			SelectRaw("CAST(business_status AS CHAR) AS business_status").
			Select("started_at").
			WhereEq("id", ident.bizID).
			WhereNull("deleted_at").
			SharedLock().
			First[chargeSettlementRowEntity](ctx)
		if err != nil {
			return 0, "", err
		}
		if err := lockedOrderSettlementCtx(ctx, ident.bizID, ord.BusinessStatus, ord.StartedAt.Valid); err != nil {
			return 0, "", err
		}
	}

	snapBytes, err := buildReviewSnapshot(ident)
	if err != nil {
		return 0, "", err
	}
	if hasReview {
		if rev.FirstSigner == actorID || rev.SecondSigner.Valid || !jsonStringsEqual([]byte(rev.SnapshotJSON), snapBytes) {
			return 0, "", ErrConflict
		}
		okPerm, err := identity.HasFinancePermissionCtx(ctx, rev.FirstSigner, rbac.PermOrderRefundReview)
		if err != nil {
			return 0, "", err
		}
		if !okPerm {
			return 0, "", ErrConflict
		}
		if _, err := db.Table("refund_review").WhereEq("refund_record_id", id).Update(ctx, db.Values{
			"second_signer":  actorID,
			"second_comment": input.ApproveComment,
			"approved_at":    db.Raw("UTC_TIMESTAMP(3)"),
		}); err != nil {
			return 0, "", err
		}
		if _, err := db.Table("refund_record").WhereEq("id", id).Update(ctx, db.Values{
			"execution_policy": "automatic",
			"next_attempt_at":  db.Raw("UTC_TIMESTAMP(3)"),
		}); err != nil {
			return 0, "", err
		}
		return id, "approved", nil
	}

	if err := db.Table("refund_review").Insert(ctx, db.Values{
		"refund_record_id": id,
		"snapshot_json":    string(snapBytes),
		"first_signer":     actorID,
		"first_comment":    input.ApproveComment,
	}); err != nil {
		return 0, "", err
	}
	return id, "awaiting_second", nil
}

// RetryManualCtx 在 ctx 事务中将自动策略的待重试退款单立即排期执行。
func RetryManualCtx(ctx context.Context, refundNo string, ds scope.DataScope) (uint64, error) {
	id, err := findRefundIDByNoCtx(ctx, refundNo, true, ds)
	if err != nil {
		return 0, err
	}
	ref, err := loadRefundRowCtx(ctx, id, true)
	if err != nil {
		return 0, err
	}
	if ref.policy != "automatic" || (ref.status != "pending" && ref.status != "processing") {
		return 0, ErrConflict
	}
	if _, err := db.Table("refund_record").WhereEq("id", id).Update(ctx, db.Values{
		"next_attempt_at": db.Raw("UTC_TIMESTAMP(3)"),
	}); err != nil {
		return 0, err
	}
	return id, nil
}

func findRefundIDByNoCtx(ctx context.Context, number string, lock bool, ds scope.DataScope) (uint64, error) {
	q := orderscope.ApplyRelated(db.Table("refund_record as r"), ds, refundOrderScopeJoin).WhereEq("r.refund_no", number).WhereNull("r.deleted_at")
	if lock {
		q = q.LockForUpdate()
	}
	return q.Value[uint64](ctx, "id")
}
