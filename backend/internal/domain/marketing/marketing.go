// Package marketing 提供资金入账或充值成功事务内的优惠券营销活动锁与幂等发券。
package marketing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/mysql"
)

// ErrConflict 表示活动发券幂等请求编号被其他用户占用。
var ErrConflict = errors.New("活动发券身份冲突")

type activityRule struct {
	id            uint64
	couponID      uint64
	inviterCoupon sql.NullInt64
	totalLimit    int32
	userLimit     int32
	endAt         time.Time
}

type activityCoupon struct {
	id         uint64
	validHours uint32
	totalQuota uint32
	userQuota  uint32
	endAt      *time.Time
}

// GrantForCtx 在 Laravel 事务上下文内按 triggerType 查找生效活动规则，并按规则->模板锁序幂等发券。
func GrantForCtx(ctx context.Context, triggerType string, userID uint64, eventKey string, totalCents int64, now time.Time) error {
	rules, err := lockRulesCtx(ctx, triggerType, totalCents, now)
	if err != nil {
		return err
	}
	coupons, err := lockCouponsCtx(ctx, rules, now)
	if err != nil {
		return err
	}
	for _, r := range rules {
		cp, ok := coupons[r.couponID]
		var cpPtr *activityCoupon
		if ok {
			cpPtr = &cp
		}
		if err := grantOneCtx(ctx, r, cpPtr, userID, eventKey, now); err != nil {
			return err
		}
	}
	return nil
}

type activityRuleRowEntity struct {
	ID            uint64    `db:"id"`
	CouponID      uint64    `db:"coupon_id"`
	InviterCoupon *int64    `db:"inviter_coupon_id"`
	TotalLimit    int32     `db:"max_grants"`
	UserLimit     int32     `db:"per_user_limit"`
	EndAt         time.Time `db:"end_at"`
}

func lockRulesCtx(ctx context.Context, triggerType string, amountCents int64, now time.Time) ([]activityRule, error) {
	nowParam := dbtime.FormatMySQLParam(now)
	matchQuery := func(q *db.Query) *db.Query {
		return q.WhereEq("trigger_type", triggerType).
			WhereEq("status", "active").
			WhereNull("deleted_at").
			Where("start_at", "<=", nowParam).
			Where("end_at", ">", nowParam).
			When(triggerType == "threshold_redeem", func(q *db.Query) *db.Query {
				return q.Where("threshold_cents", ">", 0).Where("threshold_cents", "<=", amountCents)
			})
	}
	ids, err := matchQuery(db.Table("coupon_activity_rule")).
		OrderBy("id").
		Pluck[uint64](ctx, "id")
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	rows, err := matchQuery(db.Table("coupon_activity_rule")).
		Select("id", "coupon_id", "inviter_coupon_id", "max_grants", "per_user_limit", "end_at").
		WhereIn("id", ids).
		OrderBy("id").
		LockForUpdate().
		Get[activityRuleRowEntity](ctx)
	if err != nil {
		return nil, err
	}
	out := make([]activityRule, 0, len(rows))
	for _, row := range rows {
		var inv sql.NullInt64
		if row.InviterCoupon != nil {
			inv = sql.NullInt64{Int64: *row.InviterCoupon, Valid: true}
		}
		out = append(out, activityRule{
			id:            row.ID,
			couponID:      row.CouponID,
			inviterCoupon: inv,
			totalLimit:    row.TotalLimit,
			userLimit:     row.UserLimit,
			endAt:         row.EndAt.UTC(),
		})
	}
	return out, nil
}

type activityCouponRowEntity struct {
	ID         uint64     `db:"id"`
	Status     string     `db:"status"`
	ValidHours uint32     `db:"valid_hours"`
	TotalQuota uint32     `db:"total_quota"`
	UserQuota  uint32     `db:"per_user_quota"`
	StartAt    *time.Time `db:"start_at"`
	EndAt      *time.Time `db:"end_at"`
}

func lockCouponsCtx(ctx context.Context, rules []activityRule, now time.Time) (map[uint64]activityCoupon, error) {
	seen := make(map[uint64]struct{}, len(rules)*2)
	var ids []uint64
	add := func(id uint64) {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	for _, r := range rules {
		add(r.couponID)
		if r.inviterCoupon.Valid && r.inviterCoupon.Int64 > 0 {
			add(uint64(r.inviterCoupon.Int64))
		}
	}
	slices.Sort(ids)
	if len(ids) == 0 {
		return map[uint64]activityCoupon{}, nil
	}
	rows, err := db.Table("coupon").
		SelectRaw("id, CAST(status AS CHAR) AS status, valid_hours, total_quota, per_user_quota, start_at, end_at").
		WhereNull("deleted_at").
		WhereIn("id", ids).
		OrderBy("id").
		LockForUpdate().
		Get[activityCouponRowEntity](ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[uint64]activityCoupon, len(rows))
	for _, row := range rows {
		if row.Status != "active" || row.UserQuota == 0 {
			continue
		}
		if row.StartAt != nil && row.StartAt.UTC().After(now) {
			continue
		}
		var endPtr *time.Time
		if row.EndAt != nil {
			t := row.EndAt.UTC()
			if !t.After(now) {
				continue
			}
			endPtr = &t
		}
		out[row.ID] = activityCoupon{id: row.ID, validHours: row.ValidHours, totalQuota: row.TotalQuota, userQuota: row.UserQuota, endAt: endPtr}
	}
	return out, nil
}

func grantOneCtx(ctx context.Context, r activityRule, coupon *activityCoupon, userID uint64, eventKey string, now time.Time) error {
	ident := fmt.Sprintf("%d\x00%d\x00%s", r.id, userID, eventKey)
	sum := sha256.Sum256([]byte(ident))
	evID := hex.EncodeToString(sum[:16])

	grantedTo, err := db.Table("coupon_grant_request").
		WhereEq("request_id", evID).
		SharedLock().
		Value[uint64](ctx, "user_id")
	if err == nil {
		if grantedTo == userID {
			return nil
		}
		return ErrConflict
	}
	if !db.IsNotFound(err) {
		return err
	}
	if coupon == nil {
		return nil
	}
	template := db.Table("coupon_grant").WhereEq("coupon_id", coupon.id)
	rule := template.WhereEq("grant_source", "activity").WhereNull("deleted_at").
		WhereGroup(func(q *db.Query) *db.Query {
			// 历史发放只有单向事件摘要，归属不明的记录仍占用同模板旧规则的名额。
			return q.WhereEq("activity_rule_id", r.id).OrWhereRaw("activity_rule_id IS NULL")
		})
	for _, quota := range []struct {
		query *db.Query
		limit int
	}{
		{template, int(coupon.totalQuota)},
		{template.WhereEq("user_id", userID), int(coupon.userQuota)},
		{rule, int(r.totalLimit)},
		{rule.WhereEq("user_id", userID), max(int(r.userLimit), 1)},
	} {
		reached, err := activityQuotaReachedCtx(ctx, quota.query, quota.limit)
		if err != nil || reached {
			return err
		}
	}

	expires := now.Add(time.Duration(coupon.validHours) * time.Hour)
	if r.endAt.Before(expires) {
		expires = r.endAt
	}
	if coupon.endAt != nil && coupon.endAt.Before(expires) {
		expires = *coupon.endAt
	}

	gid, err := db.Table("coupon_grant").InsertGetID(ctx, db.Values{
		"coupon_id":        coupon.id,
		"user_id":          userID,
		"grant_source":     "activity",
		"activity_rule_id": r.id,
		"status":           "unused",
		"expired_at":       dbtime.FormatMySQLParam(expires),
		"source_event_id":  evID,
	})
	if err != nil {
		if mysql.IsUniqueViolation(err) {
			return nil
		}
		return err
	}
	return db.Table("coupon_grant_request").Insert(ctx, db.Values{
		"request_id":      evID,
		"coupon_id":       coupon.id,
		"user_id":         userID,
		"coupon_grant_id": gid,
	})
}

// activityQuotaReachedCtx 使用当前读，避免模板行锁之前的事务快照漏掉刚提交的发放。
func activityQuotaReachedCtx(ctx context.Context, q *db.Query, quota int) (bool, error) {
	if quota <= 0 {
		return false, nil
	}
	_, err := q.Offset(quota - 1).LockForUpdate().Value[uint64](ctx, "id")
	if db.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}
