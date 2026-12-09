package marketing

import (
	"context"
	"database/sql"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// UserAvailableCouponReply 是用户可用优惠券视图；金额单位为分，ExpiresAt 为 UTC。
type UserAvailableCouponReply struct {
	CouponID       uint64    `json:"coupon_id" db:"coupon_id"`
	Name           string    `json:"name" db:"name"`
	GrantID        uint64    `json:"grant_id" db:"grant_id"`
	DiscountType   string    `json:"discount_type" db:"discount_type"`
	MinChargeCents int64     `json:"min_charge_cents" db:"min_charge_cents"`
	ExpiresAt      time.Time `json:"expires_at" db:"expires_at"`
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

func userActiveCouponsQuery(userID uint64) *db.Query {
	return db.Table("coupon_grant as g").
		JoinOn("coupon as c", func(q *db.Query) *db.Query {
			return q.WhereColumn("c.id", "=", "g.coupon_id").
				WhereNull("c.deleted_at").
				WhereEq("c.status", "active")
		}).
		WhereNull("g.deleted_at").
		WhereEq("g.user_id", userID)
}

// ListUserAvailableCoupons 读取用户当前未使用且未过期的有效优惠券，按过期时间升序。
func ListUserAvailableCoupons(ctx context.Context, sqlDB *sql.DB, userID uint64) ([]UserAvailableCouponReply, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	nowParam := dbtime.FormatMySQLParam(dbtime.UTCMillis(time.Now()))
	items, err := userActiveCouponsQuery(userID).
		SelectRaw(`g.coupon_id, c.name, g.id AS grant_id, CAST(c.discount_type AS CHAR) AS discount_type,
		 c.min_charge_cents, g.expired_at AS expires_at`).
		WhereEq("g.status", "unused").
		Where("g.expired_at", ">", nowParam).
		OrderBy("g.expired_at").
		OrderBy("g.id").
		Get[UserAvailableCouponReply](ctx)
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = make([]UserAvailableCouponReply, 0)
	}
	for i := range items {
		items[i].ExpiresAt = items[i].ExpiresAt.UTC()
	}
	return items, nil
}

func userOwnedCouponsQuery(req UserOwnedCouponsRequest) *db.Query {
	nowParam := dbtime.FormatMySQLParam(req.Now)
	return userActiveCouponsQuery(req.UserID).
		When(req.Status != "", func(q *db.Query) *db.Query {
			return q.WhereRaw(
				"(CASE WHEN g.status IN ('unused', 'reserved') AND g.expired_at <= ? THEN 'expired' WHEN g.status = 'reserved' THEN 'unused' ELSE CAST(g.status AS CHAR) END) = ?",
				nowParam, req.Status,
			)
		}).
		When(req.OnlyUsable, func(q *db.Query) *db.Query {
			return q.WhereEq("g.status", "unused").Where("g.expired_at", ">", nowParam)
		})
}

// CountUserOwnedCoupons 按筛选条件统计用户名下优惠券数量。
func CountUserOwnedCoupons(ctx context.Context, sqlDB *sql.DB, req UserOwnedCouponsRequest) (int64, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return 0, err
		}
	}
	totalInt, err := userOwnedCouponsQuery(req).Count(ctx)
	return int64(totalInt), err
}

type userOwnedCouponRowEntity struct {
	CouponID           uint64    `db:"coupon_id"`
	Name               string    `db:"name"`
	GrantID            uint64    `db:"grant_id"`
	DiscountType       string    `db:"discount_type"`
	MinChargeCents     int64     `db:"min_charge_cents"`
	ExpiresAt          time.Time `db:"expires_at"`
	StoredStatus       string    `db:"stored_status"`
	DiscountValueCents *int64    `db:"discount_value_cents"`
	DiscountBP         *int64    `db:"discount_bp"`
}

// ListUserOwnedCoupons 按筛选条件分页读取用户名下优惠券；预留或未使用且已过期的券以 expired 返回。
func ListUserOwnedCoupons(ctx context.Context, sqlDB *sql.DB, req UserOwnedCouponsRequest, page paging.Page) ([]UserOwnedCouponReply, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	rows, err := userOwnedCouponsQuery(req).
		SelectRaw(`g.coupon_id, c.name, g.id AS grant_id, CAST(c.discount_type AS CHAR) AS discount_type,
		 c.min_charge_cents, g.expired_at AS expires_at, CAST(g.status AS CHAR) AS stored_status,
		 c.discount_value_cents, CAST(c.discount_percent * 100 AS SIGNED) AS discount_bp`).
		OrderBy("g.status").
		OrderBy("g.expired_at").
		OrderBy("g.id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[userOwnedCouponRowEntity](ctx)
	if err != nil {
		return nil, err
	}

	items := make([]UserOwnedCouponReply, 0, len(rows))
	for _, row := range rows {
		exp := row.ExpiresAt.UTC()
		effectiveStatus := row.StoredStatus
		if (effectiveStatus == "unused" || effectiveStatus == "reserved") && !exp.After(req.Now) {
			effectiveStatus = "expired"
		}
		var pct *float64
		if row.DiscountBP != nil {
			v := float64(*row.DiscountBP) / 100.0
			pct = &v
		}
		items = append(items, UserOwnedCouponReply{
			UserAvailableCouponReply: UserAvailableCouponReply{
				CouponID:       row.CouponID,
				Name:           row.Name,
				GrantID:        row.GrantID,
				DiscountType:   row.DiscountType,
				MinChargeCents: row.MinChargeCents,
				ExpiresAt:      exp,
			},
			DiscountValueCents: row.DiscountValueCents,
			DiscountPercent:    pct,
			Status:             effectiveStatus,
			ExpiredAt:          exp,
			Usable:             effectiveStatus == "unused",
		})
	}
	return items, nil
}
