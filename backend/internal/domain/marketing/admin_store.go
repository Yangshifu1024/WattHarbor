package marketing

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
)

// ErrManualGrantConflict 表示后台人工发券不满足发放条件（用户/券状态、时间窗或额度），
// 或幂等请求编号已被其他券/用户占用；接口层映射为业务冲突。
var ErrManualGrantConflict = errors.New("人工发券冲突")

// CouponEntity 对应 `coupon` 模板行；金额单位为分，时间均为 UTC，空值字段为 nil。
type CouponEntity struct {
	ID                 uint64     `json:"id"`
	Name               string     `json:"name"`
	DiscountType       string     `json:"discount_type"`
	DiscountValueCents *int64     `json:"discount_value_cents"`
	DiscountPercent    *string    `json:"discount_percent"`
	FreeMinutes        *uint32    `json:"free_minutes"`
	MinChargeCents     int64      `json:"min_charge_cents"`
	ValidHours         uint32     `json:"valid_hours"`
	TotalQuota         uint32     `json:"total_quota"`
	PerUserQuota       uint32     `json:"per_user_quota"`
	Status             string     `json:"status"`
	StartAt            *time.Time `json:"start_at"`
	EndAt              *time.Time `json:"end_at"`
}

// CouponStatsReply 为单张券模板的发放统计；计数口径与后台统计接口一致。
type CouponStatsReply struct {
	TotalQuota uint32
	Granted    int64
	Unused     int64
	Used       int64
	Expired    int64
}

// TrimDecimalZeros 去掉十进制字符串小数部分末尾的 0 与多余小数点。
func TrimDecimalZeros(s string) string {
	if !strings.ContainsRune(s, '.') {
		return s
	}
	s = strings.TrimRight(s, "0")
	return strings.TrimRight(s, ".")
}

const couponSelectCols = `SELECT id, name, CAST(discount_type AS CHAR) AS discount_type, discount_value_cents,
 CAST(discount_percent AS CHAR) AS discount_percent, free_minutes, min_charge_cents, valid_hours,
 total_quota, per_user_quota, CAST(status AS CHAR) AS status, start_at, end_at`

const couponCols = couponSelectCols + ` FROM coupon WHERE deleted_at IS NULL`

func scanCoupon(scanner interface {
	Scan(dest ...any) error
}) (CouponEntity, error) {
	var c CouponEntity
	var valCents, freeMin sql.NullInt64
	var pct sql.NullString
	var startAt, endAt sql.NullTime
	if err := scanner.Scan(
		&c.ID, &c.Name, &c.DiscountType, &valCents, &pct, &freeMin,
		&c.MinChargeCents, &c.ValidHours, &c.TotalQuota, &c.PerUserQuota, &c.Status, &startAt, &endAt,
	); err != nil {
		return CouponEntity{}, err
	}
	if valCents.Valid {
		v := valCents.Int64
		c.DiscountValueCents = &v
	}
	if pct.Valid {
		v := TrimDecimalZeros(pct.String)
		c.DiscountPercent = &v
	}
	if freeMin.Valid {
		v := uint32(freeMin.Int64)
		c.FreeMinutes = &v
	}
	if startAt.Valid {
		t := startAt.Time.UTC()
		c.StartAt = &t
	}
	if endAt.Valid {
		t := endAt.Time.UTC()
		c.EndAt = &t
	}
	return c, nil
}

// ListAdminCoupons 按状态与名称关键词分页查询未删除券模板，返回当前页与总数。
func ListAdminCoupons(ctx context.Context, db *sql.DB, page paging.Page, status, keyword string) ([]CouponEntity, int64, error) {
	where := " FROM coupon WHERE deleted_at IS NULL"
	var args []any
	if status != "" {
		where += " AND status = ?"
		args = append(args, status)
	}
	if keyword != "" {
		where += " AND name LIKE ? ESCAPE '!'"
		args = append(args, paging.LikePattern(keyword))
	}

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := db.QueryContext(
		ctx,
		couponSelectCols+where+" ORDER BY id DESC LIMIT ? OFFSET ?",
		append(slices.Clone(args), page.Size, page.Offset())...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]CouponEntity, 0)
	for rows.Next() {
		c, err := scanCoupon(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, c)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// InsertCoupon 在调用方事务内新增状态为 active 的券模板并返回自增编号；
// StartAt/EndAt 为 nil 时写入 NULL。
func InsertCoupon(ctx context.Context, tx *sql.Tx, item CouponEntity) (uint64, error) {
	var startParam, endParam any
	if item.StartAt != nil {
		startParam = dbtime.FormatMySQLParam(*item.StartAt)
	}
	if item.EndAt != nil {
		endParam = dbtime.FormatMySQLParam(*item.EndAt)
	}
	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO coupon (name, discount_type, discount_value_cents, discount_percent, free_minutes,
		 min_charge_cents, valid_hours, total_quota, per_user_quota, status, start_at, end_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'active', ?, ?)`,
		item.Name, item.DiscountType, item.DiscountValueCents, item.DiscountPercent, item.FreeMinutes,
		item.MinChargeCents, item.ValidHours, item.TotalQuota, item.PerUserQuota, startParam, endParam,
	)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return uint64(id), nil
}

// LockCoupon 在调用方事务内以 FOR UPDATE 锁定未删除券模板；不存在时返回 sql.ErrNoRows。
func LockCoupon(ctx context.Context, tx *sql.Tx, couponID uint64) (CouponEntity, error) {
	return scanCoupon(tx.QueryRowContext(ctx, couponCols+" AND id = ? FOR UPDATE", couponID))
}

// UpdateCouponNameStatus 在调用方事务内更新券模板名称与状态；调用方须已持有行锁。
func UpdateCouponNameStatus(ctx context.Context, tx *sql.Tx, couponID uint64, name, status string) error {
	_, err := tx.ExecContext(ctx, "UPDATE coupon SET name = ?, status = ? WHERE id = ?", name, status, couponID)
	return err
}

// LoadCouponStats 读取券模板总额度与发放统计；模板不存在或已删除时返回 sql.ErrNoRows。
func LoadCouponStats(ctx context.Context, db *sql.DB, couponID uint64) (CouponStatsReply, error) {
	var st CouponStatsReply
	if err := db.QueryRowContext(ctx, "SELECT total_quota FROM coupon WHERE id = ? AND deleted_at IS NULL", couponID).Scan(&st.TotalQuota); err != nil {
		return CouponStatsReply{}, err
	}
	if err := db.QueryRowContext(
		ctx,
		`SELECT COUNT(*),
		 CAST(COALESCE(SUM(status IN ('unused','reserved') AND expired_at > UTC_TIMESTAMP(3)), 0) AS SIGNED),
		 CAST(COALESCE(SUM(status = 'used'), 0) AS SIGNED),
		 CAST(COALESCE(SUM(status = 'expired' OR (status IN ('unused','reserved') AND expired_at <= UTC_TIMESTAMP(3))), 0) AS SIGNED)
		 FROM coupon_grant WHERE coupon_id = ?`,
		couponID,
	).Scan(&st.Granted, &st.Unused, &st.Used, &st.Expired); err != nil {
		return CouponStatsReply{}, err
	}
	return st, nil
}

// GrantCouponOrReplay 在调用方事务内按幂等请求编号人工发券，返回 coupon_grant 编号。
// 锁顺序：先查幂等记录，再锁 `user` 行、`coupon` 行，锁后复查幂等记录，最后统计额度并写入
// coupon_grant 与 coupon_grant_request。同一请求编号且券/用户一致时直接返回原发放编号；
// 编号被占用或不满足发放条件时返回 ErrManualGrantConflict；用户或券不存在时返回 sql.ErrNoRows。
func GrantCouponOrReplay(ctx context.Context, tx *sql.Tx, couponID, userID uint64, reqID string) (uint64, error) {
	if id, hit, err := checkCouponGrantReplay(ctx, tx, couponID, userID, reqID); hit || err != nil {
		return id, err
	}
	var userStatus string
	if err := tx.QueryRowContext(
		ctx,
		"SELECT CAST(status AS CHAR) FROM `user` WHERE id = ? AND deleted_at IS NULL FOR UPDATE",
		userID,
	).Scan(&userStatus); err != nil {
		return 0, err
	}
	c, err := scanCoupon(tx.QueryRowContext(ctx, couponCols+" AND id = ? FOR UPDATE", couponID))
	if err != nil {
		return 0, err
	}
	if id, hit, err := checkCouponGrantReplay(ctx, tx, couponID, userID, reqID); hit || err != nil {
		return id, err
	}

	var totalCount, userCount int64
	if err := tx.QueryRowContext(
		ctx,
		"SELECT COUNT(*), CAST(COALESCE(SUM(user_id = ?), 0) AS SIGNED) FROM coupon_grant WHERE coupon_id = ?",
		userID, couponID,
	).Scan(&totalCount, &userCount); err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	if userStatus != "active" ||
		c.Status != "active" ||
		(c.StartAt != nil && now.Before(*c.StartAt)) ||
		(c.EndAt != nil && !now.Before(*c.EndAt)) ||
		(c.TotalQuota > 0 && totalCount >= int64(c.TotalQuota)) ||
		userCount >= int64(c.PerUserQuota) {
		return 0, ErrManualGrantConflict
	}
	expires := now.Add(time.Duration(c.ValidHours) * time.Hour)
	if c.EndAt != nil && c.EndAt.Before(expires) {
		expires = *c.EndAt
	}
	res, err := tx.ExecContext(
		ctx,
		"INSERT INTO coupon_grant (coupon_id, user_id, grant_source, status, expired_at, source_event_id) VALUES (?, ?, 'manual', 'unused', ?, ?)",
		couponID, userID, dbtime.FormatMySQLParam(expires), reqID,
	)
	if err != nil {
		return 0, err
	}
	gid, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO coupon_grant_request (request_id, coupon_id, user_id, coupon_grant_id) VALUES (?, ?, ?, ?)",
		reqID, couponID, userID, gid,
	); err != nil {
		return 0, err
	}
	return uint64(gid), nil
}

func checkCouponGrantReplay(ctx context.Context, tx *sql.Tx, couponID, userID uint64, reqID string) (uint64, bool, error) {
	var priorTpl, priorUser, priorGrant uint64
	err := tx.QueryRowContext(
		ctx,
		"SELECT coupon_id, user_id, coupon_grant_id FROM coupon_grant_request WHERE request_id = ?",
		reqID,
	).Scan(&priorTpl, &priorUser, &priorGrant)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if priorTpl == couponID && priorUser == userID {
		return priorGrant, true, nil
	}
	return 0, false, ErrManualGrantConflict
}

// ==================== 营销活动规则 ====================

// ActivityReply 为后台营销活动规则视图；CouponName 来自 LEFT JOIN coupon（缺失为空串），
// GrantedCount 为奖励券经活动/邀请发放的数量，时间均为 UTC。
type ActivityReply struct {
	ID              uint64     `json:"id"`
	Name            string     `json:"name"`
	TriggerType     string     `json:"trigger_type"`
	CouponID        uint64     `json:"coupon_id"`
	CouponName      string     `json:"coupon_name"`
	InviterCouponID *uint64    `json:"inviter_coupon_id"`
	ThresholdCents  int64      `json:"threshold_cents"`
	MaxGrants       int32      `json:"max_grants"`
	PerUserLimit    int32      `json:"per_user_limit"`
	Status          string     `json:"status"`
	StartAt         time.Time  `json:"start_at"`
	EndAt           *time.Time `json:"end_at"`
	CreatedAt       time.Time  `json:"created_at"`
	GrantedCount    int64      `json:"granted_count"`
}

// ActivityWriteRequest 为新增/更新活动规则的已校验字段；金额单位为分，时间为 UTC。
type ActivityWriteRequest struct {
	Name            string
	TriggerType     string
	CouponID        uint64
	InviterCouponID *uint64
	ThresholdCents  int64
	MaxGrants       int64
	PerUserLimit    int64
	Status          string
	StartAt         time.Time
	EndAt           time.Time
}

const activityCols = `SELECT r.id, r.name, CAST(r.trigger_type AS CHAR) AS trigger_type, r.coupon_id,
 r.inviter_coupon_id, r.threshold_cents, r.max_grants, r.per_user_limit, CAST(r.status AS CHAR) AS status,
 r.start_at, r.end_at`

func scanActivity(scanner interface {
	Scan(dest ...any) error
}) (ActivityReply, error) {
	var v ActivityReply
	var couponName sql.NullString
	var inviter sql.NullInt64
	var endAt, createdAt sql.NullTime
	if err := scanner.Scan(
		&v.ID, &v.Name, &v.TriggerType, &v.CouponID, &inviter, &v.ThresholdCents,
		&v.MaxGrants, &v.PerUserLimit, &v.Status, &v.StartAt, &endAt, &couponName, &createdAt,
	); err != nil {
		return ActivityReply{}, err
	}
	v.StartAt = v.StartAt.UTC()
	v.CouponName = couponName.String
	if inviter.Valid {
		val := uint64(inviter.Int64)
		v.InviterCouponID = &val
	}
	if endAt.Valid {
		t := endAt.Time.UTC()
		v.EndAt = &t
	}
	if createdAt.Valid {
		v.CreatedAt = createdAt.Time.UTC()
	} else {
		v.CreatedAt = dbtime.UTCMillis(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC))
	}
	return v, nil
}

// ListAdminActivities 按状态（空串不过滤）与名称关键词（空串不过滤）分页查询活动规则，
// 返回当前页（含各奖励券发放数）与总数。
func ListAdminActivities(ctx context.Context, db *sql.DB, page paging.Page, status, keyword string) ([]ActivityReply, int64, error) {
	where := " FROM coupon_activity_rule r LEFT JOIN coupon c ON c.id = r.coupon_id WHERE r.deleted_at IS NULL"
	var args []any
	if status != "" {
		where += " AND r.status = ?"
		args = append(args, status)
	}
	if keyword != "" {
		pat := paging.LikePattern(keyword)
		where += " AND r.name LIKE ? ESCAPE '!'"
		args = append(args, pat)
	}

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.QueryContext(
		ctx,
		activityCols+", c.name AS coupon_name, r.created_at"+where+" ORDER BY r.id DESC LIMIT ? OFFSET ?",
		append(slices.Clone(args), page.Size, page.Offset())...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]ActivityReply, 0)
	cIDSet := make(map[uint64]struct{})
	var cIDs []uint64
	for rows.Next() {
		item, err := scanActivity(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, item)
		if _, seen := cIDSet[item.CouponID]; !seen {
			cIDSet[item.CouponID] = struct{}{}
			cIDs = append(cIDs, item.CouponID)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	if len(cIDs) > 0 {
		ph := make([]string, len(cIDs))
		qArgs := make([]any, len(cIDs))
		for i, cid := range cIDs {
			ph[i] = "?"
			qArgs[i] = cid
		}
		gRows, err := db.QueryContext(
			ctx,
			"SELECT coupon_id, COUNT(*) FROM coupon_grant WHERE deleted_at IS NULL AND grant_source IN ('activity', 'invite_reward') AND coupon_id IN ("+strings.Join(ph, ",")+") GROUP BY coupon_id",
			qArgs...,
		)
		if err != nil {
			return nil, 0, err
		}
		defer func() { _ = gRows.Close() }()
		counts := make(map[uint64]int64, len(cIDs))
		for gRows.Next() {
			var cid uint64
			var cnt int64
			if err := gRows.Scan(&cid, &cnt); err != nil {
				return nil, 0, err
			}
			counts[cid] = cnt
		}
		if err := gRows.Err(); err != nil {
			return nil, 0, err
		}
		for i := range items {
			items[i].GrantedCount = counts[items[i].CouponID]
		}
	}
	return items, total, nil
}

// LockActivity 在调用方事务内以 FOR UPDATE 锁定未删除活动规则（不含券名与创建时间）；
// 不存在时返回 sql.ErrNoRows。
func LockActivity(ctx context.Context, tx *sql.Tx, id uint64) (ActivityReply, error) {
	return scanActivity(tx.QueryRowContext(ctx, activityCols+", NULL AS coupon_name, NULL AS created_at FROM coupon_activity_rule r WHERE r.id = ? AND r.deleted_at IS NULL FOR UPDATE", id))
}

// LockCouponUsability 在调用方事务内按券编号升序逐个加共享锁，返回各券是否为 active；
// 不存在或已删除的券不出现在结果中（读取为 false）。会对入参切片原地排序以固定锁顺序。
func LockCouponUsability(ctx context.Context, tx *sql.Tx, couponIDs []uint64) (map[uint64]bool, error) {
	slices.Sort(couponIDs)
	usable := make(map[uint64]bool, len(couponIDs))
	for _, cid := range couponIDs {
		var st string
		if err := tx.QueryRowContext(ctx, "SELECT CAST(status AS CHAR) FROM coupon WHERE id = ? AND deleted_at IS NULL FOR SHARE", cid).Scan(&st); err == nil {
			usable[cid] = st == "active"
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	return usable, nil
}

// UpdateActivity 在调用方事务内更新未删除活动规则（触发类型不变），返回受影响行数；
// 受影响行数读取失败按 0 处理。
func UpdateActivity(ctx context.Context, tx *sql.Tx, id uint64, in ActivityWriteRequest) (int64, error) {
	res, err := tx.ExecContext(
		ctx,
		`UPDATE coupon_activity_rule SET name = ?, coupon_id = ?, inviter_coupon_id = ?, threshold_cents = ?,
		 max_grants = ?, per_user_limit = ?, status = ?, start_at = ?, end_at = ? WHERE id = ? AND deleted_at IS NULL`,
		in.Name, in.CouponID, in.InviterCouponID, in.ThresholdCents,
		in.MaxGrants, in.PerUserLimit, in.Status, dbtime.FormatMySQLParam(in.StartAt), dbtime.FormatMySQLParam(in.EndAt), id,
	)
	if err != nil {
		return 0, err
	}
	aff, _ := res.RowsAffected()
	return aff, nil
}

// InsertActivity 在调用方事务内新增活动规则并返回自增编号。
func InsertActivity(ctx context.Context, tx *sql.Tx, in ActivityWriteRequest) (uint64, error) {
	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO coupon_activity_rule (name, trigger_type, coupon_id, inviter_coupon_id, threshold_cents, max_grants, per_user_limit, status, start_at, end_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.Name, in.TriggerType, in.CouponID, in.InviterCouponID, in.ThresholdCents,
		in.MaxGrants, in.PerUserLimit, in.Status, dbtime.FormatMySQLParam(in.StartAt), dbtime.FormatMySQLParam(in.EndAt),
	)
	if err != nil {
		return 0, err
	}
	lastID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return uint64(lastID), nil
}
