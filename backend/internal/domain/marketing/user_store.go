package marketing

import (
	"context"
	"database/sql"
	"time"

	"wattharbor/internal/kit/paging"
)

// UserAvailableCouponReply 是用户可用优惠券视图；金额单位为分，ExpiresAt 为 UTC。
type UserAvailableCouponReply struct {
	CouponID       uint64    `json:"coupon_id"`
	Name           string    `json:"name"`
	GrantID        uint64    `json:"grant_id"`
	DiscountType   string    `json:"discount_type"`
	MinChargeCents int64     `json:"min_charge_cents"`
	ExpiresAt      time.Time `json:"expires_at"`
}

// UserOwnedCouponReply 是用户名下优惠券视图；Status 为按 now 推导的有效状态，
// DiscountValueCents/DiscountPercent 为空表示该券型无对应优惠值。
type UserOwnedCouponReply struct {
	UserAvailableCouponReply
	DiscountValueCents *int64    `json:"discount_value_cents"`
	DiscountPercent    *float64  `json:"discount_percent"`
	Status             string    `json:"status"`
	ExpiredAt          time.Time `json:"expired_at"`
	Usable             bool      `json:"usable"`
}

// UserOwnedCouponsRequest 描述用户优惠券列表筛选条件；Status 为空表示不过滤，Now 为 UTC 判定时刻。
type UserOwnedCouponsRequest struct {
	UserID     uint64
	Status     string
	OnlyUsable bool
	Now        time.Time
}

const activeCouponsFrom = ` FROM coupon_grant g
 JOIN coupon c ON c.id = g.coupon_id AND c.deleted_at IS NULL AND c.status = 'active'
 WHERE g.deleted_at IS NULL AND g.user_id = ?`

// ListUserAvailableCoupons 读取用户当前未使用且未过期的有效优惠券，按过期时间升序。
func ListUserAvailableCoupons(ctx context.Context, db *sql.DB, userID uint64) ([]UserAvailableCouponReply, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT g.coupon_id, c.name, g.id AS grant_id, CAST(c.discount_type AS CHAR) AS discount_type,
		 c.min_charge_cents, g.expired_at`+activeCouponsFrom+`
		 AND g.status = 'unused' AND g.expired_at > UTC_TIMESTAMP(3)
		 ORDER BY g.expired_at, g.id`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]UserAvailableCouponReply, 0)
	for rows.Next() {
		var c UserAvailableCouponReply
		if err := rows.Scan(&c.CouponID, &c.Name, &c.GrantID, &c.DiscountType, &c.MinChargeCents, &c.ExpiresAt); err != nil {
			return nil, err
		}
		c.ExpiresAt = c.ExpiresAt.UTC()
		items = append(items, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func userOwnedCouponsWhere(req UserOwnedCouponsRequest) (string, []any) {
	where := activeCouponsFrom
	args := []any{req.UserID}
	if req.Status != "" {
		where += " AND (CASE WHEN g.status IN ('unused', 'reserved') AND g.expired_at <= ? THEN 'expired' WHEN g.status = 'reserved' THEN 'unused' ELSE CAST(g.status AS CHAR) END) = ?"
		args = append(args, req.Now, req.Status)
	}
	if req.OnlyUsable {
		where += " AND g.status = 'unused' AND g.expired_at > ?"
		args = append(args, req.Now)
	}
	return where, args
}

// CountUserOwnedCoupons 按筛选条件统计用户名下优惠券数量。
func CountUserOwnedCoupons(ctx context.Context, db *sql.DB, req UserOwnedCouponsRequest) (int64, error) {
	where, args := userOwnedCouponsWhere(req)
	var total int64
	err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+where, args...).Scan(&total)
	return total, err
}

// ListUserOwnedCoupons 按筛选条件分页读取用户名下优惠券；预留或未使用且已过期的券以 expired 返回。
func ListUserOwnedCoupons(ctx context.Context, db *sql.DB, req UserOwnedCouponsRequest, page paging.Page) ([]UserOwnedCouponReply, error) {
	where, args := userOwnedCouponsWhere(req)
	rows, err := db.QueryContext(
		ctx,
		`SELECT g.coupon_id, c.name, g.id AS grant_id, CAST(c.discount_type AS CHAR) AS discount_type,
		 c.min_charge_cents, g.expired_at, CAST(g.status AS CHAR) AS stored_status,
		 c.discount_value_cents, CAST(c.discount_percent * 100 AS SIGNED) AS discount_bp`+
			where+" ORDER BY g.status, g.expired_at, g.id LIMIT ? OFFSET ?",
		append(args, page.Size, page.Offset())...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]UserOwnedCouponReply, 0)
	for rows.Next() {
		var c UserOwnedCouponReply
		var storedStatus string
		var valCents, bp sql.NullInt64
		if err := rows.Scan(
			&c.CouponID, &c.Name, &c.GrantID, &c.DiscountType,
			&c.MinChargeCents, &c.ExpiresAt, &storedStatus, &valCents, &bp,
		); err != nil {
			return nil, err
		}
		c.ExpiresAt = c.ExpiresAt.UTC()
		c.ExpiredAt = c.ExpiresAt
		effectiveStatus := storedStatus
		if (effectiveStatus == "unused" || effectiveStatus == "reserved") && !c.ExpiresAt.After(req.Now) {
			effectiveStatus = "expired"
		}
		c.Status = effectiveStatus
		c.Usable = effectiveStatus == "unused"
		if valCents.Valid {
			v := valCents.Int64
			c.DiscountValueCents = &v
		}
		if bp.Valid {
			v := float64(bp.Int64) / 100.0
			c.DiscountPercent = &v
		}
		items = append(items, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}
