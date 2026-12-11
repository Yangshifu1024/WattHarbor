package payment

import (
	"context"
	"database/sql"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// UserWechatPaymentEntity 是用户名下微信支付单的模拟到账所需字段；金额单位为分，CreatedAt 按 UTC 解析。
type UserWechatPaymentEntity struct {
	ID         uint64    `db:"id"`
	OpenID     []byte    `db:"openid"`
	TotalCents int64     `db:"total_cents"`
	CreatedAt  time.Time `db:"created_at"`
}

// FindUserWechatPayment 按商户单号读取用户名下未删除的微信支付单及其 openid；不存在时返回 sql.ErrNoRows。
func FindUserWechatPayment(ctx context.Context, sqlDB *sql.DB, userID uint64, orderNo string) (UserWechatPaymentEntity, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return UserWechatPaymentEntity{}, err
	}
	row, err := db.Table("payment_order as p").
		JoinOn("user as u", func(q *db.Query) *db.Query {
			return q.WhereColumn("u.id", "=", "p.user_id").WhereNull("u.deleted_at")
		}).
		Select("p.id", "u.openid", "p.total_cents", "p.created_at").
		WhereEq("p.order_no", orderNo).
		WhereEq("p.user_id", userID).
		WhereEq("p.pay_method", "wechat").
		WhereNull("p.deleted_at").
		First[UserWechatPaymentEntity](ctx)
	if err != nil {
		return UserWechatPaymentEntity{}, err
	}
	return row, nil
}

// PrepayProviderName 读取支付单预支付参数中记录的渠道名；无预支付记录时返回 sql.ErrNoRows，字段缺失时返回无效值。
func PrepayProviderName(ctx context.Context, sqlDB *sql.DB, paymentID uint64) (sql.NullString, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return sql.NullString{}, err
	}
	return db.SelectOne[sql.NullString](
		ctx,
		"SELECT JSON_UNQUOTE(JSON_EXTRACT(params_json, '$.provider')) FROM charge_prepay WHERE payment_order_id = ? LIMIT 1",
		paymentID,
	)
}

// UserRechargeReply 是用户钱包充值记录视图；金额单位为分，时间为 UTC，ExpiresAt 为空表示支付单无过期时间。
type UserRechargeReply struct {
	RequestID   string     `json:"request_id"`
	AmountCents int64      `json:"amount_cents"`
	Status      string     `json:"status"`
	ExpiresAt   *time.Time `json:"expires_at"`
	CreatedAt   time.Time  `json:"created_at"`
	CanPay      bool       `json:"can_pay"`
}

type userRechargeRowEntity struct {
	RequestID   string       `db:"request_id"`
	AmountCents int64        `db:"amount_cents"`
	CreatedAt   time.Time    `db:"created_at"`
	Status      string       `db:"status"`
	ExpiredAt   sql.NullTime `db:"expired_at"`
}

// CountUserRecharges 统计用户名下关联支付单的钱包充值申请数量。
func CountUserRecharges(ctx context.Context, sqlDB *sql.DB, userID uint64) (int64, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return 0, err
	}
	return db.SelectOne[int64](
		ctx,
		"SELECT COUNT(*) FROM wallet_recharge_request r JOIN payment_order p ON p.id = r.payment_order_id AND p.user_id = r.user_id WHERE r.user_id = ?",
		userID,
	)
}

// ListUserRecharges 按创建时间倒序分页读取用户钱包充值申请；CanPay 以查询完成后的当前 UTC 时间判定。
func ListUserRecharges(ctx context.Context, sqlDB *sql.DB, userID uint64, page paging.Page) ([]UserRechargeReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	rows, err := db.Select[userRechargeRowEntity](
		ctx,
		`SELECT r.request_id, r.amount_cents, r.created_at, CAST(p.status AS CHAR) AS status, p.expired_at
		 FROM wallet_recharge_request r JOIN payment_order p ON p.id = r.payment_order_id AND p.user_id = r.user_id
		 WHERE r.user_id = ? ORDER BY r.created_at DESC, r.request_id LIMIT ? OFFSET ?`,
		userID, page.Size, page.Offset(),
	)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	items := make([]UserRechargeReply, 0, len(rows))
	for _, r := range rows {
		it := UserRechargeReply{
			RequestID:   r.RequestID,
			AmountCents: r.AmountCents,
			Status:      r.Status,
			CreatedAt:   r.CreatedAt.UTC(),
		}
		if r.ExpiredAt.Valid {
			t := r.ExpiredAt.Time.UTC()
			it.ExpiresAt = &t
			it.CanPay = it.Status == "initiated" && t.After(now)
		}
		items = append(items, it)
	}
	return items, nil
}
