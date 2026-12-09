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

	"go.laravel.com/db"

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

type rechargeSourceEntity struct {
	ID            uint64         `db:"id"`
	BizID         uint64         `db:"biz_id"`
	Paid          int64          `db:"paid_cents"`
	Total         int64          `db:"total_cents"`
	Refunded      int64          `db:"refunded_cents"`
	TransactionID sql.NullString `db:"wechat_transaction_id"`
}

type refundRequestEntity struct {
	UserID      uint64         `db:"user_id"`
	AmountCents int64          `db:"amount_cents"`
	Reason      sql.NullString `db:"reason"`
	RespJSON    sql.NullString `db:"response_json"`
}

// RequestRefund 在写事务中按先钱包后来源与退款的顺序持久化钱包退款申请并触发频次风控检查。
func RequestRefund(ctx context.Context, sqlDB *sql.DB, userID uint64, input RefundRequest) (RefundReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return RefundReply{}, err
	}
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (RefundReply, error) {
		w, err := LockCtx(ctx, userID)
		if err != nil {
			return RefundReply{}, err
		}
		reason := strings.TrimSpace(input.Reason)

		prior, err := db.Table("wallet_refund_request").
			Select("user_id", "amount_cents", "reason", "response_json").
			WhereEq("request_id", input.RequestID).
			First[refundRequestEntity](ctx)
		if err == nil {
			if prior.UserID != userID || prior.AmountCents != input.AmountCents || prior.Reason.String != reason || !prior.RespJSON.Valid {
				return RefundReply{}, ErrRefundConflict
			}
			var reply RefundReply
			if err := json.Unmarshal([]byte(prior.RespJSON.String), &reply); err != nil {
				return RefundReply{}, ErrRefundConflict
			}
			if reply.RequestID != input.RequestID || reply.RefundCents != prior.AmountCents {
				return RefundReply{}, ErrRefundConflict
			}
			return reply, nil
		}
		if !db.IsNotFound(err) {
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
		if err := db.Table("wallet_refund_request").Insert(ctx, db.Values{
			"request_id":   input.RequestID,
			"user_id":      userID,
			"amount_cents": input.AmountCents,
			"reason":       reasonParam,
		}); err != nil {
			if mysql.IsUniqueViolation(err) {
				return RefundReply{}, ErrRefundConflict
			}
			return RefundReply{}, err
		}

		recent, err := db.Table("wallet_refund_request").
			WhereEq("user_id", userID).
			WhereRaw("created_at >= UTC_TIMESTAMP(3) - INTERVAL 5 MINUTE").
			Count(ctx)
		if err != nil {
			return RefundReply{}, err
		}

		status := "accepted"
		if recent >= 3 {
			if err := freezeForReviewCtx(ctx, w, input.RequestID); err != nil {
				return RefundReply{}, err
			}
			status = "manual_review"
		} else {
			if err := ReserveRefundSourcesCtx(ctx, w, input.RequestID, input.AmountCents, reason); err != nil {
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
		if _, err := db.Table("wallet_refund_request").
			WhereEq("request_id", input.RequestID).
			Update(ctx, db.Values{"response_json": string(respBytes)}); err != nil {
			return RefundReply{}, err
		}
		return reply, nil
	})
}

func freezeForReviewCtx(ctx context.Context, w *LockedWallet, reqID string) error {
	freezeID, err := db.Table("risk_freeze_log").InsertGetID(ctx, db.Values{
		"user_id":       w.UserID,
		"trigger_rule":  "wallet_refund_frequency",
		"frozen_action": "wallet",
		"reason":        "wallet refund frequency",
	})
	if err != nil {
		return err
	}
	if err := db.Table("wallet_risk_freeze_link").Insert(ctx, db.Values{
		"request_id": reqID,
		"freeze_id":  freezeID,
	}); err != nil {
		return err
	}
	_, err = db.Table("wallet_account").WhereEq("id", w.ID).Update(ctx, db.Values{
		"status":  "frozen",
		"version": db.Raw("version + 1"),
	})
	return err
}

func sourceRefundable(pay rechargeSourceEntity) bool {
	return pay.Paid == pay.Total && pay.Paid > 0 && pay.Refunded >= 0 && pay.Refunded <= pay.Paid &&
		pay.TransactionID.Valid && pay.TransactionID.String != ""
}

func walletRefundNo(reqID string, payID uint64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", reqID, payID)))
	return "WR" + hex.EncodeToString(sum[:16])
}

func sumReservedAmounts(amounts []int64) (int64, error) {
	var sum int64
	for _, c := range amounts {
		if c <= 0 {
			return 0, ErrRefundConflict
		}
		next := sum + c
		if next < sum {
			return 0, ErrRefundConflict
		}
		sum = next
	}
	return sum, nil
}

// ReserveRefundSourcesCtx 在已持钱包锁的 ctx 事务中分摊原充值渠道单并预占钱包余额。
func ReserveRefundSourcesCtx(ctx context.Context, w *LockedWallet, reqID string, cents int64, reason string) error {
	if cents <= 0 || cents > w.Available() {
		return ErrRefundConflict
	}
	exists, err := db.Table("wallet_refund_part").WhereEq("request_id", reqID).Exists(ctx)
	if err != nil {
		return err
	}
	if exists {
		return ErrRefundConflict
	}

	sources, err := lockRefundableSourcesCtx(ctx, w.UserID)
	if err != nil {
		return err
	}
	left := cents
	for _, pay := range sources {
		if !sourceRefundable(pay) {
			continue
		}
		pending, err := reservedRefundForPaymentCtx(ctx, pay.ID)
		if err != nil {
			return err
		}
		avail := pay.Paid - pay.Refunded - pending
		if avail <= 0 {
			continue
		}
		amount := min(left, avail)
		refundNo := walletRefundNo(reqID, pay.ID)

		refundID, err := db.Table("refund_record").InsertGetID(ctx, db.Values{
			"refund_no":        refundNo,
			"payment_order_id": pay.ID,
			"user_id":          w.UserID,
			"biz_type":         "wallet_recharge",
			"biz_id":           pay.BizID,
			"refund_cents":     amount,
			"reason":           reason,
			"status":           "pending",
			"execution_policy": "automatic",
		})
		if err != nil {
			return err
		}
		if err := db.Table("wallet_refund_part").Insert(ctx, db.Values{
			"refund_record_id":  refundID,
			"request_id":        reqID,
			"wallet_account_id": w.ID,
			"amount_cents":      amount,
		}); err != nil {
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
	return w.ReserveRefundCtx(ctx, cents)
}

func lockRefundableSourcesCtx(ctx context.Context, userID uint64) ([]rechargeSourceEntity, error) {
	ids, err := db.Table("payment_order").
		WhereEq("user_id", userID).
		WhereEq("biz_type", "wallet_recharge").
		WhereEq("pay_method", "wechat").
		WhereIn("status", []string{"paid", "partial_refunded"}).
		WhereNull("deleted_at").
		OrderBy("id").
		Pluck[uint64](ctx, "id")
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return db.Select[rechargeSourceEntity](
		ctx,
		`SELECT id, biz_id, paid_cents, total_cents, refunded_cents, wechat_transaction_id
		 FROM payment_order FORCE INDEX (PRIMARY)
		 WHERE id IN (?) AND user_id = ? AND biz_type = 'wallet_recharge' AND pay_method = 'wechat'
		 AND status IN ('paid', 'partial_refunded') AND deleted_at IS NULL ORDER BY id FOR UPDATE`,
		db.In(ids), userID,
	)
}

func reservedRefundForPaymentCtx(ctx context.Context, paymentID uint64) (int64, error) {
	amounts, err := db.Table("refund_record").
		WhereEq("payment_order_id", paymentID).
		WhereIn("status", []string{"pending", "processing"}).
		WhereNull("deleted_at").
		LockForUpdate().
		Pluck[int64](ctx, "refund_cents")
	if err != nil {
		return 0, err
	}
	return sumReservedAmounts(amounts)
}
