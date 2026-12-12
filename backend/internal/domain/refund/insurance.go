package refund

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/charging/orderscope"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/payment"
	"wattharbor/internal/domain/wallet"
	"wattharbor/internal/platform/mysql"
)

var (
	// ErrInvoiceActive 表示订单已存在非驳回有效发票或待审发票申请，禁止发起或通过单独退保。
	ErrInvoiceActive = fmt.Errorf("%w：该订单已申请或已开具发票，不支持退保", ErrConflict)
	// ErrInsuranceAlreadyRefunded 表示订单保费已退还或退保正在处理中，不可重复申请。
	ErrInsuranceAlreadyRefunded = fmt.Errorf("%w：该订单保费已退还或退保正在处理中", ErrConflict)
	// ErrInsuranceNotEligible 表示订单未启动、未投保或未完成，不具备单独退保资格。
	ErrInsuranceNotEligible = fmt.Errorf("%w：当前订单不满足单独退保条件", ErrConflict)
)

// PremiumRefundRequest 是管理端发起订单单独退还充电保费的请求体。
type PremiumRefundRequest struct {
	RequestID string `json:"request_id"`
	Reason    string `json:"reason"`
}

// Valid 校验独立退保请求的 UUID 请求号及退保原因长度（1..255 字）。
func (r PremiumRefundRequest) Valid() bool {
	if len(r.RequestID) != 36 {
		return false
	}
	if _, err := uuid.Parse(r.RequestID); err != nil {
		return false
	}
	return ValidReason(r.Reason)
}

// PremiumRefundReply 是发起单独退保后的结果回执（区分微信入待审队列与余额即时退回钱包）。
type PremiumRefundReply struct {
	Created     bool    `json:"created"`
	RefundNo    string  `json:"refund_no"`
	RequestID   string  `json:"request_id"`
	PayMethod   string  `json:"pay_method"`
	Status      string  `json:"status"`
	RefundCents int64   `json:"refund_cents"`
	NewRecordID *uint64 `json:"-"`
}

type insuranceLocatorEntity struct {
	UserID         uint64         `db:"user_id"`
	PaymentOrderID sql.NullInt64  `db:"payment_order_id"`
	PayMethod      sql.NullString `db:"pay_method"`
}

type insuranceOrderRowEntity struct {
	UserID            uint64        `db:"user_id"`
	BusinessStatus    string        `db:"business_status"`
	StartedAt         sql.NullTime  `db:"started_at"`
	PaymentOrderID    sql.NullInt64 `db:"payment_order_id"`
	InsuranceFeeCents int64         `db:"insurance_fee_cents"`
}

type insuranceRecordSummaryEntity struct {
	RefundCents int64  `db:"refund_cents"`
	Status      string `db:"status"`
}

func insuranceRefundNumber(requestID string) string {
	sum := sha256.Sum256([]byte("insurance-premium\x00" + requestID))
	return "IR" + hex.EncodeToString(sum[:16])
}

func buildInsuranceRefundPayload(actorID, orderID uint64, amountCents int64, reason string) ([]byte, error) {
	return json.Marshal(map[string]any{
		"kind":         "insurance_premium",
		"actor_id":     actorID,
		"order_id":     orderID,
		"amount_cents": amountCents,
		"reason":       reason,
	})
}

func matchesInsuranceReplayMeta(raw []byte, actorID, orderID uint64, reason string) (int64, bool) {
	var parsed struct {
		Kind        string `json:"kind"`
		ActorID     uint64 `json:"actor_id"`
		OrderID     uint64 `json:"order_id"`
		AmountCents int64  `json:"amount_cents"`
		Reason      string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return 0, false
	}
	if parsed.Kind != "insurance_premium" || parsed.ActorID != actorID || parsed.OrderID != orderID ||
		parsed.AmountCents <= 0 || parsed.Reason != reason {
		return 0, false
	}
	return parsed.AmountCents, true
}

// CreateInsurancePremiumRefundCtx 在 ctx 事务内按全局锁序校验资格与发票互斥并执行单独退还保费。
// 余额路径严格沿用 wallet_account -> payment_order -> charge_order 锁序并直退钱包；微信路径入财务人工审队列。
func CreateInsurancePremiumRefundCtx(ctx context.Context, actorID, orderID uint64, input PremiumRefundRequest, ds scope.DataScope) (PremiumRefundReply, error) {
	loc, err := orderscope.Apply(db.Table("charge_order as c"), ds, "c").
		LeftJoinOn("payment_order as p", func(j *db.Query) *db.Query {
			return j.WhereColumn("p.id", "=", "c.payment_order_id").WhereNull("p.deleted_at")
		}).
		Select("c.user_id", "c.payment_order_id").
		SelectRaw("CAST(p.pay_method AS CHAR) AS pay_method").
		WhereEq("c.id", orderID).
		WhereNull("c.deleted_at").
		First[insuranceLocatorEntity](ctx)
	if err != nil {
		return PremiumRefundReply{}, err
	}
	if !loc.PaymentOrderID.Valid || loc.PaymentOrderID.Int64 <= 0 || !loc.PayMethod.Valid {
		return PremiumRefundReply{}, ErrInsuranceNotEligible
	}
	payID := uint64(loc.PaymentOrderID.Int64)
	payMethod := loc.PayMethod.String
	if payMethod != "wechat" && payMethod != "balance" {
		return PremiumRefundReply{}, ErrInsuranceNotEligible
	}

	var lockedW *wallet.LockedWallet
	if payMethod == "balance" {
		lockedW, err = wallet.LockCtx(ctx, loc.UserID)
		if err != nil {
			return PremiumRefundReply{}, err
		}
	}

	pay, err := loadPaymentRowCtx(ctx, payID, false)
	if err != nil {
		return PremiumRefundReply{}, err
	}
	if err := orderscope.RequireCtx(ctx, orderID, ds); err != nil {
		return PremiumRefundReply{}, err
	}

	stored, err := db.Table("manual_refund_request").
		Select("payload_json", "refund_no").
		WhereEq("request_id", input.RequestID).
		LockForUpdate().
		First[manualRequestRowEntity](ctx)
	if err == nil {
		amt, ok := matchesInsuranceReplayMeta([]byte(stored.PayloadJSON), actorID, orderID, input.Reason)
		if !ok || !stored.RefundNo.Valid {
			return PremiumRefundReply{}, ErrConflict
		}
		rec, rErr := db.Table("refund_record").
			Select("refund_cents").
			SelectRaw("CAST(status AS CHAR) AS status").
			WhereEq("refund_no", stored.RefundNo.String).
			WhereNull("deleted_at").
			First[insuranceRecordSummaryEntity](ctx)
		if rErr != nil {
			return PremiumRefundReply{}, rErr
		}
		if rec.RefundCents != amt {
			return PremiumRefundReply{}, ErrConflict
		}
		return PremiumRefundReply{
			Created:     false,
			RefundNo:    stored.RefundNo.String,
			RequestID:   input.RequestID,
			PayMethod:   payMethod,
			Status:      rec.Status,
			RefundCents: rec.RefundCents,
		}, nil
	} else if !db.IsNotFound(err) {
		return PremiumRefundReply{}, err
	}

	ord, err := orderscope.Apply(db.Table("charge_order as c"), ds, "c").
		Select("c.user_id", "c.started_at", "c.payment_order_id", "c.insurance_fee_cents").
		SelectRaw("CAST(c.business_status AS CHAR) AS business_status").
		WhereEq("c.id", orderID).
		WhereNull("c.deleted_at").
		LockForUpdate().
		First[insuranceOrderRowEntity](ctx)
	if err != nil {
		return PremiumRefundReply{}, err
	}
	if !ord.PaymentOrderID.Valid || uint64(ord.PaymentOrderID.Int64) != payID ||
		ord.UserID != pay.userID || pay.bizID != orderID || pay.kind != "charge" || pay.method != payMethod {
		return PremiumRefundReply{}, ErrConflict
	}
	if !ord.StartedAt.Valid || ord.InsuranceFeeCents <= 0 || ord.BusinessStatus != "completed" {
		return PremiumRefundReply{}, ErrInsuranceNotEligible
	}
	if err := lockedOrderSettlementCtx(ctx, orderID, ord.BusinessStatus, true); err != nil {
		return PremiumRefundReply{}, err
	}
	if pay.status != "paid" && pay.status != "partial_refunded" {
		return PremiumRefundReply{}, ErrInsuranceAlreadyRefunded
	}

	hasActiveInvoice, err := db.Table("invoice_request").
		WhereEq("biz_type", "charge").
		WhereEq("biz_id", orderID).
		WhereNe("review_status", "rejected").
		WhereNull("deleted_at").
		LockForUpdate().
		Exists(ctx)
	if err != nil {
		return PremiumRefundReply{}, err
	}
	if hasActiveInvoice {
		return PremiumRefundReply{}, ErrInvoiceActive
	}

	// 锁全量有效含退保记录与待执行在途退款，杜绝并发重复退保或超额退保。
	existingIns, err := db.Table("refund_record").
		WhereEq("payment_order_id", payID).
		WhereGt("insurance_fee_cents", 0).
		WhereIn("status", []string{"pending", "processing", "success"}).
		WhereNull("deleted_at").
		LockForUpdate().
		Exists(ctx)
	if err != nil {
		return PremiumRefundReply{}, err
	}
	if existingIns {
		return PremiumRefundReply{}, ErrInsuranceAlreadyRefunded
	}
	reserved, err := sumReservedRefundsCtx(ctx, payID, nil)
	if err != nil {
		return PremiumRefundReply{}, err
	}
	insFee := ord.InsuranceFeeCents
	if insFee > pay.paid-pay.refunded-reserved {
		return PremiumRefundReply{}, ErrReviewRefundLimit
	}

	number := insuranceRefundNumber(input.RequestID)
	payloadRaw, err := buildInsuranceRefundPayload(actorID, orderID, insFee, input.Reason)
	if err != nil {
		return PremiumRefundReply{}, err
	}

	var recID64 int64
	outStatus := "pending"
	if payMethod == "balance" {
		if lockedW == nil {
			return PremiumRefundReply{}, ErrConflict
		}
		if err := lockedW.RefundCtx(ctx, insFee, number, input.Reason); err != nil {
			return PremiumRefundReply{}, err
		}
		newRefunded := pay.refunded + insFee
		ok, err := payment.ConfirmBalanceRefundCtx(ctx, payID, ord.UserID, orderID, newRefunded, pay.paid)
		if err != nil {
			return PremiumRefundReply{}, err
		}
		if !ok {
			return PremiumRefundReply{}, ErrConflict
		}
		if _, err := db.Table("charge_bill").
			WhereEq("charge_order_id", orderID).
			WhereEq("payment_order_id", payID).
			WhereEq("user_id", ord.UserID).
			Update(ctx, db.Values{"refund_cents": newRefunded}); err != nil {
			return PremiumRefundReply{}, err
		}
		recID64, err = db.Table("refund_record").InsertGetID(ctx, db.Values{
			"refund_no":           number,
			"payment_order_id":    payID,
			"user_id":             ord.UserID,
			"biz_type":            "charge",
			"biz_id":              orderID,
			"refund_cents":        insFee,
			"insurance_fee_cents": insFee,
			"reason":              input.Reason,
			"status":              "success",
			"execution_policy":    "automatic",
			"completed_at":        db.Raw("UTC_TIMESTAMP(3)"),
			"next_attempt_at":     db.Raw("UTC_TIMESTAMP(3)"),
		})
		if err != nil {
			if mysql.IsUniqueViolation(err) {
				return PremiumRefundReply{}, ErrInsuranceAlreadyRefunded
			}
			return PremiumRefundReply{}, err
		}
		outStatus = "success"
	} else {
		recID64, err = db.Table("refund_record").InsertGetID(ctx, db.Values{
			"refund_no":           number,
			"payment_order_id":    payID,
			"user_id":             ord.UserID,
			"biz_type":            "charge",
			"biz_id":              orderID,
			"refund_cents":        insFee,
			"insurance_fee_cents": insFee,
			"reason":              input.Reason,
			"status":              "pending",
			"execution_policy":    "manual_review",
			"next_attempt_at":     db.Raw("UTC_TIMESTAMP(3)"),
		})
		if err != nil {
			if mysql.IsUniqueViolation(err) {
				return PremiumRefundReply{}, ErrInsuranceAlreadyRefunded
			}
			return PremiumRefundReply{}, err
		}
	}

	if err := db.Table("manual_refund_request").Insert(ctx, db.Values{
		"request_id":   input.RequestID,
		"payload_json": string(payloadRaw),
		"refund_no":    number,
	}); err != nil {
		return PremiumRefundReply{}, err
	}
	recID := uint64(recID64)
	_ = time.UTC
	return PremiumRefundReply{
		Created:     true,
		RefundNo:    number,
		RequestID:   input.RequestID,
		PayMethod:   payMethod,
		Status:      outStatus,
		RefundCents: insFee,
		NewRecordID: &recID,
	}, nil
}
