package wallet

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"wattharbor/internal/kit/paging"
)

// UserBalanceEntity 是用户钱包账户余额；金额单位为分，Status 在账户不存在时保持 active。
type UserBalanceEntity struct {
	BalanceCents int64
	FrozenCents  int64
	Status       string
}

// GetUserBalance 读取用户钱包余额；账户不存在时返回零值余额、active 状态和 sql.ErrNoRows。
func GetUserBalance(ctx context.Context, db *sql.DB, userID uint64) (UserBalanceEntity, error) {
	b := UserBalanceEntity{Status: "active"}
	err := db.QueryRowContext(
		ctx,
		"SELECT balance_cents, frozen_cents, CAST(status AS CHAR) FROM wallet_account WHERE user_id = ? AND deleted_at IS NULL LIMIT 1",
		userID,
	).Scan(&b.BalanceCents, &b.FrozenCents, &b.Status)
	return b, err
}

// UserTxnReply 是用户钱包流水视图；金额单位为分，时间为 UTC，BizRef/Note 为空表示未记录。
type UserTxnReply struct {
	ID                uint64    `json:"id"`
	TxnNo             string    `json:"txn_no"`
	UserID            uint64    `json:"user_id"`
	WalletAccountID   uint64    `json:"wallet_account_id"`
	Direction         string    `json:"direction"`
	AmountCents       int64     `json:"amount_cents"`
	BalanceAfterCents int64     `json:"balance_after_cents"`
	BizType           string    `json:"biz_type"`
	BizRef            *string   `json:"biz_ref"`
	Note              *string   `json:"note"`
	CreatedMonth      time.Time `json:"created_month"`
	CreatedAt         time.Time `json:"created_at"`
}

func userTxnWhere(userID uint64, dir string) (string, []any) {
	where := " FROM wallet_txn WHERE user_id = ?"
	args := []any{userID}
	if dir != "" {
		where += " AND direction = ?"
		args = append(args, dir)
	}
	return where, args
}

// CountUserTxns 统计用户钱包流水数量；dir 为空表示不过滤收支方向。
func CountUserTxns(ctx context.Context, db *sql.DB, userID uint64, dir string) (int64, error) {
	where, args := userTxnWhere(userID, dir)
	var total int64
	err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+where, args...).Scan(&total)
	return total, err
}

// ListUserTxns 按编号倒序分页读取用户钱包流水；dir 为空表示不过滤收支方向。
func ListUserTxns(ctx context.Context, db *sql.DB, userID uint64, dir string, page paging.Page) ([]UserTxnReply, error) {
	where, args := userTxnWhere(userID, dir)
	rows, err := db.QueryContext(
		ctx,
		`SELECT id, txn_no, user_id, wallet_account_id, CAST(direction AS CHAR) AS direction,
		 amount_cents, balance_after_cents, CAST(biz_type AS CHAR) AS biz_type,
		 biz_ref, note, created_month, created_at`+where+" ORDER BY id DESC LIMIT ? OFFSET ?",
		append(args, page.Size, page.Offset())...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]UserTxnReply, 0)
	for rows.Next() {
		var it UserTxnReply
		var bizRef, note sql.NullString
		var createdMonth, createdAt time.Time
		if err := rows.Scan(
			&it.ID, &it.TxnNo, &it.UserID, &it.WalletAccountID, &it.Direction,
			&it.AmountCents, &it.BalanceAfterCents, &it.BizType,
			&bizRef, &note, &createdMonth, &createdAt,
		); err != nil {
			return nil, err
		}
		if bizRef.Valid {
			v := bizRef.String
			it.BizRef = &v
		}
		if note.Valid {
			v := note.String
			it.Note = &v
		}
		it.CreatedMonth = createdMonth.UTC()
		it.CreatedAt = createdAt.UTC()
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// UserRefundPartReply 是退款申请下的单笔渠道退款视图；金额单位为分，CompletedAt 为 UTC，空表示未完成。
type UserRefundPartReply struct {
	RefundNo      string     `json:"refund_no"`
	RefundCents   int64      `json:"refund_cents"`
	Status        string     `json:"status"`
	FailureReason *string    `json:"failure_reason"`
	CompletedAt   *time.Time `json:"completed_at"`
}

// UserRefundReviewReply 是退款申请的风控审核结论。
type UserRefundReviewReply struct {
	Approved bool   `json:"approved"`
	Comment  string `json:"comment"`
	ActorID  uint64 `json:"actor_id"`
}

// UserRefundReply 是用户钱包退款申请视图；Status 由渠道退款、冻结与审核结论推导，Review 为空表示未审核。
type UserRefundReply struct {
	RequestID     string                 `json:"request_id"`
	AmountCents   int64                  `json:"amount_cents"`
	RefundedCents int64                  `json:"refunded_cents"`
	Status        string                 `json:"status"`
	Reason        *string                `json:"reason"`
	CreatedAt     time.Time              `json:"created_at"`
	RefundOrders  []UserRefundPartReply  `json:"refund_orders"`
	Review        *UserRefundReviewReply `json:"review,omitempty"`
}

// CountUserRefunds 统计用户钱包退款申请数量。
func CountUserRefunds(ctx context.Context, db *sql.DB, userID uint64) (int64, error) {
	var total int64
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM wallet_refund_request WHERE user_id = ?", userID).Scan(&total)
	return total, err
}

// ListUserRefunds 按创建时间倒序分页读取用户退款申请，并回填渠道退款明细与推导状态。
func ListUserRefunds(ctx context.Context, db *sql.DB, userID uint64, page paging.Page) ([]UserRefundReply, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT r.request_id, r.amount_cents, r.reason, r.created_at, v.approved, v.comment, v.actor_id, f.freeze_id
		 FROM wallet_refund_request r
		 LEFT JOIN wallet_risk_freeze_link f ON f.request_id = r.request_id
		 LEFT JOIN wallet_risk_review v ON v.request_id = r.request_id
		 WHERE r.user_id = ? ORDER BY r.created_at DESC, r.request_id LIMIT ? OFFSET ?`,
		userID, page.Size, page.Offset(),
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	type refundWithFreezeEntity struct {
		item   UserRefundReply
		frozen bool
	}
	list := make([]refundWithFreezeEntity, 0)
	var reqIDs []string
	for rows.Next() {
		var it UserRefundReply
		var reason, revComment sql.NullString
		var revApproved sql.NullBool
		var revActor, freezeID sql.NullInt64
		var createdAt time.Time
		if err := rows.Scan(
			&it.RequestID, &it.AmountCents, &reason, &createdAt,
			&revApproved, &revComment, &revActor, &freezeID,
		); err != nil {
			return nil, err
		}
		it.CreatedAt = createdAt.UTC()
		it.Status = "pending"
		it.RefundOrders = []UserRefundPartReply{}
		if reason.Valid {
			v := reason.String
			it.Reason = &v
		}
		if revApproved.Valid {
			it.Review = &UserRefundReviewReply{
				Approved: revApproved.Bool,
				Comment:  revComment.String,
				ActorID:  uint64(revActor.Int64),
			}
		}
		reqIDs = append(reqIDs, it.RequestID)
		list = append(list, refundWithFreezeEntity{item: it, frozen: freezeID.Valid})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	partsMap := make(map[string][]UserRefundPartReply)
	if len(reqIDs) > 0 {
		ph := make([]string, len(reqIDs))
		args := make([]any, 0, len(reqIDs)+1)
		args = append(args, userID)
		for i, id := range reqIDs {
			ph[i] = "?"
			args = append(args, id)
		}
		pRows, err := db.QueryContext(
			ctx,
			`SELECT p.request_id, r.refund_no, r.refund_cents, CAST(r.status AS CHAR) AS status, r.failure_reason, r.completed_at
			 FROM wallet_refund_part p JOIN refund_record r ON r.id = p.refund_record_id
			 WHERE r.user_id = ? AND p.request_id IN (`+strings.Join(ph, ",")+") ORDER BY r.id",
			args...,
		)
		if err != nil {
			return nil, err
		}
		defer func() { _ = pRows.Close() }()
		for pRows.Next() {
			var reqID string
			var pt UserRefundPartReply
			var failReason sql.NullString
			var compAt sql.NullTime
			if err := pRows.Scan(&reqID, &pt.RefundNo, &pt.RefundCents, &pt.Status, &failReason, &compAt); err != nil {
				return nil, err
			}
			if failReason.Valid {
				v := failReason.String
				pt.FailureReason = &v
			}
			if compAt.Valid {
				t := compAt.Time.UTC()
				pt.CompletedAt = &t
			}
			partsMap[reqID] = append(partsMap[reqID], pt)
		}
		if err := pRows.Err(); err != nil {
			return nil, err
		}
	}

	out := make([]UserRefundReply, len(list))
	for i := range list {
		it := list[i].item
		if parts, ok := partsMap[it.RequestID]; ok {
			it.RefundOrders = parts
		}
		st := "pending"
		for _, pt := range it.RefundOrders {
			switch pt.Status {
			case "success":
				it.RefundedCents += pt.RefundCents
			case "failed", "needs_review":
				st = "needs_review"
			case "processing":
				if st != "needs_review" {
					st = "processing"
				}
			}
		}
		switch {
		case list[i].frozen && it.Review == nil:
			st = "manual_review"
		case it.Review != nil && !it.Review.Approved:
			st = "rejected"
		case it.RefundedCents == it.AmountCents:
			st = "success"
		}
		it.Status = st
		out[i] = it
	}
	return out, nil
}
