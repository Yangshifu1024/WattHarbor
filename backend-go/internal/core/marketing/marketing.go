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
	"strings"
	"time"

	"wattharbor/internal/core/dbtime"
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
	endAt      *time.Time
}

// GrantFor 在既有数据库写事务中按 triggerType 查找生效活动规则，并按规则->模板锁序幂等发券。
func GrantFor(ctx context.Context, tx *sql.Tx, triggerType string, userID uint64, eventKey string, totalCents int64, now time.Time) error {
	rules, err := lockRules(ctx, tx, triggerType, totalCents, now)
	if err != nil {
		return err
	}
	coupons, err := lockCoupons(ctx, tx, rules, now)
	if err != nil {
		return err
	}
	for _, r := range rules {
		cp, ok := coupons[r.couponID]
		var cpPtr *activityCoupon
		if ok {
			cpPtr = &cp
		}
		if err := grantOne(ctx, tx, r, cpPtr, userID, eventKey, now); err != nil {
			return err
		}
	}
	return nil
}

func lockRules(ctx context.Context, tx *sql.Tx, triggerType string, amountCents int64, now time.Time) ([]activityRule, error) {
	nowParam := dbtime.FormatMySQLParam(now)
	const matchSQL = `trigger_type = ? AND status = 'active' AND deleted_at IS NULL
	 AND start_at <= ? AND end_at > ? AND (? <> 'threshold_redeem' OR (threshold_cents > 0 AND threshold_cents <= ?))`

	rows, err := tx.QueryContext(
		ctx,
		"SELECT id FROM coupon_activity_rule WHERE "+matchSQL+" ORDER BY id",
		triggerType, nowParam, nowParam, triggerType, amountCents,
	)
	if err != nil {
		return nil, err
	}
	var ids []uint64
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}

	ph := make([]string, len(ids))
	args := make([]any, 0, len(ids)+5)
	for i, id := range ids {
		ph[i] = "?"
		args = append(args, id)
	}
	args = append(args, triggerType, nowParam, nowParam, triggerType, amountCents)
	lRows, err := tx.QueryContext(
		ctx,
		"SELECT id, coupon_id, inviter_coupon_id, max_grants, per_user_limit, end_at FROM coupon_activity_rule FORCE INDEX (PRIMARY) WHERE id IN ("+
			strings.Join(ph, ",")+") AND "+matchSQL+" ORDER BY id FOR UPDATE",
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lRows.Close() }()

	var out []activityRule
	for lRows.Next() {
		var r activityRule
		if err := lRows.Scan(&r.id, &r.couponID, &r.inviterCoupon, &r.totalLimit, &r.userLimit, &r.endAt); err != nil {
			return nil, err
		}
		r.endAt = r.endAt.UTC()
		out = append(out, r)
	}
	return out, lRows.Err()
}

func lockCoupons(ctx context.Context, tx *sql.Tx, rules []activityRule, now time.Time) (map[uint64]activityCoupon, error) {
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
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = id
	}
	rows, err := tx.QueryContext(
		ctx,
		"SELECT id, CAST(status AS CHAR) AS status, valid_hours, start_at, end_at FROM coupon FORCE INDEX (PRIMARY) WHERE deleted_at IS NULL AND id IN ("+
			strings.Join(ph, ",")+") ORDER BY id FOR UPDATE",
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[uint64]activityCoupon, len(ids))
	for rows.Next() {
		var id uint64
		var status string
		var hours uint32
		var startAt, endAt sql.NullTime
		if err := rows.Scan(&id, &status, &hours, &startAt, &endAt); err != nil {
			return nil, err
		}
		if status != "active" {
			continue
		}
		if startAt.Valid && startAt.Time.UTC().After(now) {
			continue
		}
		var endPtr *time.Time
		if endAt.Valid {
			t := endAt.Time.UTC()
			if !t.After(now) {
				continue
			}
			endPtr = &t
		}
		out[id] = activityCoupon{id: id, validHours: hours, endAt: endPtr}
	}
	return out, rows.Err()
}

func grantOne(ctx context.Context, tx *sql.Tx, r activityRule, coupon *activityCoupon, userID uint64, eventKey string, now time.Time) error {
	ident := fmt.Sprintf("%d\x00%d\x00%s", r.id, userID, eventKey)
	sum := sha256.Sum256([]byte(ident))
	evID := hex.EncodeToString(sum[:16])

	var grantedTo uint64
	err := tx.QueryRowContext(ctx, "SELECT user_id FROM coupon_grant_request WHERE request_id = ? FOR SHARE", evID).Scan(&grantedTo)
	if err == nil {
		if grantedTo == userID {
			return nil
		}
		return ErrConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if coupon == nil {
		return nil
	}
	if r.totalLimit > 0 {
		var used int64
		if err := tx.QueryRowContext(
			ctx,
			"SELECT COUNT(*) FROM coupon_grant WHERE coupon_id = ? AND grant_source = 'activity' AND deleted_at IS NULL FOR UPDATE",
			coupon.id,
		).Scan(&used); err != nil {
			return err
		}
		if used >= int64(r.totalLimit) {
			return nil
		}
	}
	var userUsed int64
	if err := tx.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM coupon_grant WHERE coupon_id = ? AND user_id = ? AND deleted_at IS NULL FOR UPDATE",
		coupon.id, userID,
	).Scan(&userUsed); err != nil {
		return err
	}
	limit := max(int64(r.userLimit), 1)
	if userUsed >= limit {
		return nil
	}

	expires := now.Add(time.Duration(coupon.validHours) * time.Hour)
	if r.endAt.Before(expires) {
		expires = r.endAt
	}
	if coupon.endAt != nil && coupon.endAt.Before(expires) {
		expires = *coupon.endAt
	}

	res, err := tx.ExecContext(
		ctx,
		"INSERT INTO coupon_grant (coupon_id, user_id, grant_source, status, expired_at, source_event_id) VALUES (?, ?, 'activity', 'unused', ?, ?)",
		coupon.id, userID, dbtime.FormatMySQLParam(expires), evID,
	)
	if err != nil {
		if mysql.IsUniqueViolation(err) {
			return nil
		}
		return err
	}
	gid, err := res.LastInsertId()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(
		ctx,
		"INSERT INTO coupon_grant_request (request_id, coupon_id, user_id, coupon_grant_id) VALUES (?, ?, ?, ?)",
		evID, coupon.id, userID, gid,
	)
	return err
}
