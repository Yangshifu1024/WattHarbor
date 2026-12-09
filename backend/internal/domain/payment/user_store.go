package payment

import (
	"context"
	"database/sql"
	"time"

	"wattharbor/internal/kit/paging"
)

// UserWechatPaymentEntity 是用户名下微信支付单的模拟到账所需字段；金额单位为分，CreatedAt 按 UTC 解析。
type UserWechatPaymentEntity struct {
	ID         uint64
	OpenID     []byte
	TotalCents int64
	CreatedAt  time.Time
}

// FindUserWechatPayment 按商户单号读取用户名下未删除的微信支付单及其 openid；不存在时返回 sql.ErrNoRows。
func FindUserWechatPayment(ctx context.Context, db *sql.DB, userID uint64, orderNo string) (UserWechatPaymentEntity, error) {
	var p UserWechatPaymentEntity
	err := db.QueryRowContext(
		ctx,
		`SELECT p.id, u.openid, p.total_cents, p.created_at FROM payment_order p
		 JOIN `+"`user`"+` u ON u.id = p.user_id AND u.deleted_at IS NULL
		 WHERE p.order_no = ? AND p.user_id = ? AND p.pay_method = 'wechat' AND p.deleted_at IS NULL LIMIT 1`,
		orderNo, userID,
	).Scan(&p.ID, &p.OpenID, &p.TotalCents, &p.CreatedAt)
	return p, err
}

// PrepayProviderName 读取支付单预支付参数中记录的渠道名；无预支付记录时返回 sql.ErrNoRows，字段缺失时返回无效值。
func PrepayProviderName(ctx context.Context, db *sql.DB, paymentID uint64) (sql.NullString, error) {
	var providerName sql.NullString
	err := db.QueryRowContext(
		ctx,
		"SELECT JSON_UNQUOTE(JSON_EXTRACT(params_json, '$.provider')) FROM charge_prepay WHERE payment_order_id = ?",
		paymentID,
	).Scan(&providerName)
	return providerName, err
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

// CountUserRecharges 统计用户名下关联支付单的钱包充值申请数量。
func CountUserRecharges(ctx context.Context, db *sql.DB, userID uint64) (int64, error) {
	var total int64
	err := db.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM wallet_recharge_request r JOIN payment_order p ON p.id = r.payment_order_id AND p.user_id = r.user_id WHERE r.user_id = ?",
		userID,
	).Scan(&total)
	return total, err
}

// ListUserRecharges 按创建时间倒序分页读取用户钱包充值申请；CanPay 以查询完成后的当前 UTC 时间判定。
func ListUserRecharges(ctx context.Context, db *sql.DB, userID uint64, page paging.Page) ([]UserRechargeReply, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT r.request_id, r.amount_cents, r.created_at, CAST(p.status AS CHAR) AS status, p.expired_at
		 FROM wallet_recharge_request r JOIN payment_order p ON p.id = r.payment_order_id AND p.user_id = r.user_id
		 WHERE r.user_id = ? ORDER BY r.created_at DESC, r.request_id LIMIT ? OFFSET ?`,
		userID, page.Size, page.Offset(),
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	now := time.Now().UTC()
	items := make([]UserRechargeReply, 0)
	for rows.Next() {
		var it UserRechargeReply
		var createdAt time.Time
		var exp sql.NullTime
		if err := rows.Scan(&it.RequestID, &it.AmountCents, &createdAt, &it.Status, &exp); err != nil {
			return nil, err
		}
		it.CreatedAt = createdAt.UTC()
		if exp.Valid {
			t := exp.Time.UTC()
			it.ExpiresAt = &t
			it.CanPay = it.Status == "initiated" && t.After(now)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}
