package wallet

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// UserBalanceEntity 是用户钱包账户余额；金额单位为分，Status 在账户不存在时保持 active。
type UserBalanceEntity struct {
	BalanceCents int64  `db:"balance_cents"`
	FrozenCents  int64  `db:"frozen_cents"`
	Status       string `db:"status"`
}

// GetUserBalance 读取用户钱包余额；账户不存在时返回零值余额、active 状态和 sql.ErrNoRows。
func GetUserBalance(ctx context.Context, sqlDB *sql.DB, userID uint64) (UserBalanceEntity, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return UserBalanceEntity{Status: "active"}, err
	}
	b, err := db.Table("wallet_account").
		Select("balance_cents", "frozen_cents").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("user_id", userID).
		WhereNull("deleted_at").
		First[UserBalanceEntity](ctx)
	if err != nil {
		return UserBalanceEntity{Status: "active"}, err
	}
	return b, nil
}

// UserTxnReply 是用户钱包流水视图；金额单位为分，时间为 UTC，BizRef/Note 为空表示未记录。
// user_id 是用户 Snowflake，JSON 使用十进制字符串，避免超过 2^53-1 后被前端数字解析丢精度。
// id 与 wallet_account_id 分别是 wallet_txn、wallet_account 的自增主键，不是用户 ID。
// 用户端以 txn_no 展示和作为列表键，不回传这两个主键。
type UserTxnReply struct {
	ID                uint64    `json:"id"`
	TxnNo             string    `json:"txn_no"`
	UserID            string    `json:"user_id"`
	WalletAccountID   uint64    `json:"wallet_account_id"`
	Direction         string    `json:"direction"`
	AmountCents       int64     `json:"amount_cents"`
	BalanceAfterCents int64     `json:"balance_after_cents"`
	BizType           string    `json:"biz_type"`
	BizRef            *string   `json:"biz_ref"`
	Note              *string   `json:"note"`
	CreatedAt         time.Time `json:"created_at"`
}

type userTxnEntity struct {
	ID                uint64         `db:"id"`
	TxnNo             string         `db:"txn_no"`
	UserID            uint64         `db:"user_id"`
	WalletAccountID   uint64         `db:"wallet_account_id"`
	Direction         string         `db:"direction"`
	AmountCents       int64          `db:"amount_cents"`
	BalanceAfterCents int64          `db:"balance_after_cents"`
	BizType           string         `db:"biz_type"`
	BizRef            sql.NullString `db:"biz_ref"`
	Note              sql.NullString `db:"note"`
	CreatedAt         time.Time      `db:"created_at"`
}

func userTxnQuery(userID uint64, dir string) *db.Query {
	q := db.Table("wallet_txn").WhereEq("user_id", userID)
	if dir != "" {
		q = q.WhereEq("direction", dir)
	}
	return q
}

// CountUserTxns 统计用户钱包流水数量；dir 为空表示不过滤收支方向。
func CountUserTxns(ctx context.Context, sqlDB *sql.DB, userID uint64, dir string) (int64, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return 0, err
	}
	cnt, err := userTxnQuery(userID, dir).Count(ctx)
	return int64(cnt), err
}

// ListUserTxns 按编号倒序分页读取用户钱包流水；dir 为空表示不过滤收支方向。
func ListUserTxns(ctx context.Context, sqlDB *sql.DB, userID uint64, dir string, page paging.Page) ([]UserTxnReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	rows, err := userTxnQuery(userID, dir).
		Select("id", "txn_no", "user_id", "wallet_account_id").
		SelectRaw("CAST(direction AS CHAR) AS direction").
		Select("amount_cents", "balance_after_cents").
		SelectRaw("CAST(biz_type AS CHAR) AS biz_type").
		Select("biz_ref", "note", "created_at").
		OrderByDesc("id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[userTxnEntity](ctx)
	if err != nil {
		return nil, err
	}

	items := make([]UserTxnReply, 0, len(rows))
	for _, r := range rows {
		it := UserTxnReply{
			ID:                r.ID,
			TxnNo:             r.TxnNo,
			UserID:            strconv.FormatUint(r.UserID, 10),
			WalletAccountID:   r.WalletAccountID,
			Direction:         r.Direction,
			AmountCents:       r.AmountCents,
			BalanceAfterCents: r.BalanceAfterCents,
			BizType:           r.BizType,
			CreatedAt:         r.CreatedAt.UTC(),
		}
		if r.BizRef.Valid {
			v := r.BizRef.String
			it.BizRef = &v
		}
		if r.Note.Valid {
			v := r.Note.String
			it.Note = &v
		}
		items = append(items, it)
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

type userRefundRowEntity struct {
	RequestID   string         `db:"request_id"`
	AmountCents int64          `db:"amount_cents"`
	Reason      sql.NullString `db:"reason"`
	CreatedAt   time.Time      `db:"created_at"`
	Approved    sql.NullBool   `db:"approved"`
	Comment     sql.NullString `db:"comment"`
	ActorID     sql.NullInt64  `db:"actor_id"`
	FreezeID    sql.NullInt64  `db:"freeze_id"`
}

type userRefundPartRowEntity struct {
	RequestID     string         `db:"request_id"`
	RefundNo      string         `db:"refund_no"`
	RefundCents   int64          `db:"refund_cents"`
	Status        string         `db:"status"`
	FailureReason sql.NullString `db:"failure_reason"`
	CompletedAt   sql.NullTime   `db:"completed_at"`
}

// CountUserRefunds 统计用户钱包退款申请数量。
func CountUserRefunds(ctx context.Context, sqlDB *sql.DB, userID uint64) (int64, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return 0, err
	}
	cnt, err := db.Table("wallet_refund_request").WhereEq("user_id", userID).Count(ctx)
	return int64(cnt), err
}

// ListUserRefunds 按创建时间倒序分页读取用户退款申请，并回填渠道退款明细与推导状态。
func ListUserRefunds(ctx context.Context, sqlDB *sql.DB, userID uint64, page paging.Page) ([]UserRefundReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	rows, err := db.Select[userRefundRowEntity](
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

	type refundWithFreezeEntity struct {
		item   UserRefundReply
		frozen bool
	}
	list := make([]refundWithFreezeEntity, 0, len(rows))
	reqIDs := make([]string, 0, len(rows))
	for _, r := range rows {
		it := UserRefundReply{
			RequestID:    r.RequestID,
			AmountCents:  r.AmountCents,
			CreatedAt:    r.CreatedAt.UTC(),
			Status:       "pending",
			RefundOrders: []UserRefundPartReply{},
		}
		if r.Reason.Valid {
			v := r.Reason.String
			it.Reason = &v
		}
		if r.Approved.Valid {
			it.Review = &UserRefundReviewReply{
				Approved: r.Approved.Bool,
				Comment:  r.Comment.String,
				ActorID:  uint64(r.ActorID.Int64),
			}
		}
		reqIDs = append(reqIDs, it.RequestID)
		list = append(list, refundWithFreezeEntity{item: it, frozen: r.FreezeID.Valid})
	}

	partsMap := make(map[string][]UserRefundPartReply)
	if len(reqIDs) > 0 {
		pRows, err := db.Select[userRefundPartRowEntity](
			ctx,
			`SELECT p.request_id, r.refund_no, r.refund_cents, CAST(r.status AS CHAR) AS status, r.failure_reason, r.completed_at
			 FROM wallet_refund_part p JOIN refund_record r ON r.id = p.refund_record_id
			 WHERE r.user_id = ? AND p.request_id IN (?) ORDER BY r.id`,
			userID, db.In(reqIDs),
		)
		if err != nil {
			return nil, err
		}
		for _, pr := range pRows {
			pt := UserRefundPartReply{
				RefundNo:    pr.RefundNo,
				RefundCents: pr.RefundCents,
				Status:      pr.Status,
			}
			if pr.FailureReason.Valid {
				v := pr.FailureReason.String
				pt.FailureReason = &v
			}
			if pr.CompletedAt.Valid {
				t := pr.CompletedAt.Time.UTC()
				pt.CompletedAt = &t
			}
			partsMap[pr.RequestID] = append(partsMap[pr.RequestID], pt)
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
