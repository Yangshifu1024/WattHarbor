package refund

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/charging/orderscope"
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

// ErrReviewCreator 表示人工退款发起人试图审核自己的申请。
var ErrReviewCreator = fmt.Errorf("%w：审核人与发起人相同", ErrConflict)

// ErrReviewRefundLimit 表示其他在途退款使人工退款的剩余可退额度不足。
var ErrReviewRefundLimit = fmt.Errorf("%w：剩余可退额度不足", ErrConflict)

// ReviewRequest 描述人工退款的审核意见或驳回原因。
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

// ManualReviewReply 描述退款审核决定、审计目标和被本次审核替代的旧签署信息。
type ManualReviewReply struct {
	ID       uint64
	Status   string
	Previous *PreviousReviewReply
}

// PreviousReviewReply 保留旧待审记录的签署信息，以便在本次审核审计中追溯。
type PreviousReviewReply struct {
	Signer   string          `json:"first_signer"`
	Comment  string          `json:"first_comment"`
	Snapshot json.RawMessage `json:"snapshot_json"`
}

type manualRequestRowEntity struct {
	PayloadJSON string         `db:"payload_json"`
	RefundNo    sql.NullString `db:"refund_no"`
}

type manualOrderRowEntity struct {
	UserID            uint64        `db:"user_id"`
	BusinessStatus    string        `db:"business_status"`
	StartedAt         sql.NullTime  `db:"started_at"`
	PaymentOrderID    sql.NullInt64 `db:"payment_order_id"`
	InsuranceFeeCents int64         `db:"insurance_fee_cents"`
}

type chargeSettlementRowEntity struct {
	BusinessStatus    string       `db:"business_status"`
	StartedAt         sql.NullTime `db:"started_at"`
	InsuranceFeeCents int64        `db:"insurance_fee_cents"`
}

type bucketRefundRowEntity struct {
	RefundCents       int64  `db:"refund_cents"`
	InsuranceFeeCents int64  `db:"insurance_fee_cents"`
	Status            string `db:"status"`
}

func chargeBucketRefundableCtx(ctx context.Context, paymentID uint64, paid, refunded, ordInsFee int64, excluding *uint64) (int64, error) {
	q := db.Table("refund_record").
		Select("refund_cents", "insurance_fee_cents").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("payment_order_id", paymentID).
		WhereIn("status", []string{"pending", "processing", "success"}).
		WhereNull("deleted_at")
	if excluding != nil {
		q = q.WhereNe("id", *excluding)
	}
	rows, err := q.LockForUpdate().Get[bucketRefundRowEntity](ctx)
	if err != nil {
		return 0, err
	}
	var reservedCharge, refundedIns int64
	for _, r := range rows {
		switch r.Status {
		case "pending", "processing":
			reservedCharge += max(r.RefundCents-r.InsuranceFeeCents, 0)
		case "success":
			refundedIns += r.InsuranceFeeCents
		}
	}
	// 保费桶固定占用 ordInsFee；人工退充电费只允许消耗充电费桶，不得侵占未退/已冻结保费。
	chargingCap := max(paid-ordInsFee, 0)
	refundedCharge := max(refunded-refundedIns, 0)
	return max(chargingCap-refundedCharge-reservedCharge, 0), nil
}

type refundReviewRowEntity struct {
	SnapshotJSON string        `db:"snapshot_json"`
	FirstSigner  uint64        `db:"first_signer"`
	FirstComment string        `db:"first_comment"`
	SecondSigner sql.NullInt64 `db:"second_signer"`
	ApprovedAt   sql.NullTime  `db:"approved_at"`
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
	aDecoder := json.NewDecoder(bytes.NewReader(aRaw))
	aDecoder.UseNumber()
	if err := aDecoder.Decode(&a); err != nil {
		return false
	}
	bDecoder := json.NewDecoder(bytes.NewReader(bRaw))
	bDecoder.UseNumber()
	if err := bDecoder.Decode(&b); err != nil {
		return false
	}
	na, _ := json.Marshal(a)
	nb, _ := json.Marshal(b)
	return string(na) == string(nb)
}

func manualRefundNumber(requestID string) string {
	sum := sha256.Sum256([]byte(requestID))
	return "MR" + hex.EncodeToString(sum[:16])
}

func buildReviewSnapshot(ident refundIdentityEntity) ([]byte, error) {
	payload := map[string]any{
		"refund_no":        ident.number,
		"payment_order_id": ident.payment,
		"user_id":          ident.userID,
		"biz_type":         ident.bizType,
		"biz_id":           ident.bizID,
		"refund_cents":     ident.cents,
	}
	if ident.insuranceFee > 0 {
		payload["insurance_fee_cents"] = ident.insuranceFee
	}
	return json.Marshal(payload)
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
		Select("started_at", "payment_order_id", "insurance_fee_cents").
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
	if ord.StartedAt.Valid && ord.InsuranceFeeCents > 0 {
		chargeCap, capErr := chargeBucketRefundableCtx(ctx, payID, pay.paid, pay.refunded, ord.InsuranceFeeCents, nil)
		if capErr != nil {
			return ManualCreated{}, capErr
		}
		if input.AmountCents > chargeCap {
			return ManualCreated{}, ErrReviewRefundLimit
		}
	}

	number := manualRefundNumber(input.RequestID)
	recID64, err := db.Table("refund_record").InsertGetID(ctx, db.Values{
		"refund_no":           number,
		"payment_order_id":    payID,
		"user_id":             ord.UserID,
		"biz_type":            "charge",
		"biz_id":              orderID,
		"refund_cents":        input.AmountCents,
		"insurance_fee_cents": 0,
		"reason":              input.Reason,
		"status":              "pending",
		"execution_policy":    "manual_review",
		"next_attempt_at":     db.Raw("UTC_TIMESTAMP(3)"),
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

// ReviewManualCtx 在 ctx 事务中审核人工退款。通过后安排渠道任务，外部退款由任务执行。
func ReviewManualCtx(ctx context.Context, refundNo string, actorID uint64, approve bool, input ReviewRequest, ds scope.DataScope) (ManualReviewReply, error) {
	id, err := findRefundIDByNoCtx(ctx, refundNo, false, ds)
	if err != nil {
		return ManualReviewReply{}, err
	}
	initial, err := loadRefundRowCtx(ctx, id, false)
	if err != nil {
		return ManualReviewReply{}, err
	}
	pay, err := loadPaymentRowCtx(ctx, initial.identity.payment, false)
	if err != nil {
		return ManualReviewReply{}, err
	}
	ref, err := loadRefundRowCtx(ctx, id, true)
	if err != nil {
		return ManualReviewReply{}, err
	}
	if initial.identity != ref.identity || ref.status != "pending" || ref.policy != "manual_review" {
		return ManualReviewReply{}, ErrConflict
	}

	creator, err := manualRefundCreatorID(ctx, refundNo)
	if err != nil {
		return ManualReviewReply{}, err
	}
	if creator == actorID {
		return ManualReviewReply{ID: id}, ErrReviewCreator
	}

	rev, err := db.Table("refund_review").
		Select("snapshot_json", "first_signer", "first_comment", "second_signer", "approved_at").
		WhereEq("refund_record_id", id).
		LockForUpdate().
		First[refundReviewRowEntity](ctx)
	hasReview := err == nil
	if err != nil && !db.IsNotFound(err) {
		return ManualReviewReply{}, err
	}

	if hasReview && (rev.ApprovedAt.Valid || rev.SecondSigner.Valid) {
		return ManualReviewReply{}, ErrConflict
	}

	if !approve {
		if err := db.Table("refund_rejection").Insert(ctx, db.Values{
			"refund_record_id": id,
			"actor_id":         actorID,
			"reason":           input.Reason,
		}); err != nil {
			return ManualReviewReply{}, err
		}
		if _, err := db.Table("refund_record").WhereEq("id", id).Update(ctx, db.Values{
			"status":         "rejected",
			"failure_reason": input.Reason,
		}); err != nil {
			return ManualReviewReply{}, err
		}
		return ManualReviewReply{ID: id, Status: "rejected"}, nil
	}

	ident := ref.identity
	if (pay.status != "paid" && pay.status != "partial_refunded") || !validPaymentForRefund(pay, ident) {
		return ManualReviewReply{}, ErrConflict
	}
	if ident.bizType == "charge" {
		ord, err := db.Table("charge_order").
			SelectRaw("CAST(business_status AS CHAR) AS business_status").
			Select("started_at", "insurance_fee_cents").
			WhereEq("id", ident.bizID).
			WhereNull("deleted_at").
			SharedLock().
			First[chargeSettlementRowEntity](ctx)
		if err != nil {
			return ManualReviewReply{}, err
		}
		if ident.insuranceFee > 0 {
			if !ord.StartedAt.Valid || ord.BusinessStatus != "completed" || ord.InsuranceFeeCents <= 0 ||
				ident.cents != ord.InsuranceFeeCents || ident.insuranceFee != ord.InsuranceFeeCents {
				return ManualReviewReply{}, ErrInsuranceNotEligible
			}
			if err := lockedOrderSettlementCtx(ctx, ident.bizID, ord.BusinessStatus, true); err != nil {
				return ManualReviewReply{}, err
			}
			// 排除本单自身，再校验不存在其他有效含保费退款或非驳回有效发票。
			otherIns, insErr := db.Table("refund_record").
				WhereEq("payment_order_id", ident.payment).
				WhereNe("id", id).
				WhereGt("insurance_fee_cents", 0).
				WhereIn("status", []string{"pending", "processing", "success"}).
				WhereNull("deleted_at").
				LockForUpdate().
				Exists(ctx)
			if insErr != nil {
				return ManualReviewReply{}, insErr
			}
			if otherIns {
				return ManualReviewReply{}, ErrInsuranceAlreadyRefunded
			}
			hasInv, invErr := db.Table("invoice_request").
				WhereEq("biz_type", "charge").
				WhereEq("biz_id", ident.bizID).
				WhereNe("review_status", "rejected").
				WhereNull("deleted_at").
				LockForUpdate().
				Exists(ctx)
			if invErr != nil {
				return ManualReviewReply{}, invErr
			}
			if hasInv {
				return ManualReviewReply{}, ErrInvoiceActive
			}
		} else {
			if err := lockedOrderSettlementCtx(ctx, ident.bizID, ord.BusinessStatus, ord.StartedAt.Valid); err != nil {
				return ManualReviewReply{}, err
			}
			if ord.StartedAt.Valid && ord.InsuranceFeeCents > 0 {
				chargeCap, capErr := chargeBucketRefundableCtx(ctx, ident.payment, pay.paid, pay.refunded, ord.InsuranceFeeCents, &id)
				if capErr != nil {
					return ManualReviewReply{}, capErr
				}
				if ident.cents > chargeCap {
					return ManualReviewReply{}, ErrReviewRefundLimit
				}
			}
		}
	}

	// 支付单已加锁。用当前读重算其他在途退款，避免基于旧额度排期。
	reserved, err := sumReservedRefundsCtx(ctx, ident.payment, &id)
	if err != nil {
		return ManualReviewReply{}, err
	}
	if reserved > pay.paid-pay.refunded-ident.cents {
		return ManualReviewReply{}, ErrReviewRefundLimit
	}

	snapBytes, err := buildReviewSnapshot(ident)
	if err != nil {
		return ManualReviewReply{}, err
	}
	values := db.Values{
		"snapshot_json": string(snapBytes),
		"first_signer":  actorID,
		"first_comment": input.ApproveComment,
		"approved_at":   db.Raw("UTC_TIMESTAMP(3)"),
	}
	reply := ManualReviewReply{ID: id, Status: "approved"}
	if hasReview {
		if !jsonStringsEqual([]byte(rev.SnapshotJSON), snapBytes) {
			return ManualReviewReply{}, ErrConflict
		}
		// 保留原快照，并把被替代的签署人和意见带入本次审核审计。
		reply.Previous = &PreviousReviewReply{
			Signer: strconv.FormatUint(rev.FirstSigner, 10), Comment: rev.FirstComment, Snapshot: json.RawMessage(rev.SnapshotJSON),
		}
		delete(values, "snapshot_json")
		if _, err := db.Table("refund_review").WhereEq("refund_record_id", id).Update(ctx, values); err != nil {
			return ManualReviewReply{}, err
		}
	} else {
		values["refund_record_id"] = id
		if err := db.Table("refund_review").Insert(ctx, values); err != nil {
			return ManualReviewReply{}, err
		}
	}
	if _, err := db.Table("refund_record").WhereEq("id", id).Update(ctx, db.Values{
		"execution_policy": "automatic",
		"next_attempt_at":  db.Raw("UTC_TIMESTAMP(3)"),
	}); err != nil {
		return ManualReviewReply{}, err
	}
	return reply, nil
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

func manualRefundCreatorID(ctx context.Context, refundNo string) (uint64, error) {
	rows, err := db.Table("manual_refund_request").
		WhereEq("refund_no", refundNo).
		Limit(2).
		Pluck[string](ctx, "payload_json")
	if err != nil {
		return 0, err
	}
	if len(rows) != 1 {
		return 0, ErrConflict
	}
	creator := manualRefundPayloadCreator(rows[0])
	if creator == 0 {
		return 0, ErrConflict
	}
	return creator, nil
}

func manualRefundPayloadCreator(raw string) uint64 {
	var payload struct {
		ActorID uint64 `json:"actor_id"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return 0
	}
	return payload.ActorID
}

func findRefundIDByNoCtx(ctx context.Context, number string, lock bool, ds scope.DataScope) (uint64, error) {
	q := orderscope.ApplyRelated(db.Table("refund_record as r"), ds, refundOrderScopeJoin).WhereEq("r.refund_no", number).WhereNull("r.deleted_at")
	if lock {
		q = q.LockForUpdate()
	}
	return q.Value[uint64](ctx, "id")
}
