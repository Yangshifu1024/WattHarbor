package marketing

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// ErrManualGrantConflict 表示后台人工发券不满足发放条件（用户/券状态、时间窗或额度），
// 或幂等请求编号已被其他券/用户占用；接口层映射为业务冲突。
var ErrManualGrantConflict = errors.New("人工发券冲突")

// CouponEntity 对应 `coupon` 模板行；金额单位为分，时间均为 UTC，空值字段为 nil。
type CouponEntity struct {
	ID                 uint64     `json:"id" db:"id"`
	Name               string     `json:"name" db:"name"`
	DiscountType       string     `json:"discount_type" db:"discount_type"`
	DiscountValueCents *int64     `json:"discount_value_cents" db:"discount_value_cents"`
	DiscountPercent    *string    `json:"discount_percent" db:"discount_percent"`
	FreeMinutes        *uint32    `json:"free_minutes" db:"free_minutes"`
	MinChargeCents     int64      `json:"min_charge_cents" db:"min_charge_cents"`
	ValidHours         uint32     `json:"valid_hours" db:"valid_hours"`
	TotalQuota         uint32     `json:"total_quota" db:"total_quota"`
	PerUserQuota       uint32     `json:"per_user_quota" db:"per_user_quota"`
	Status             string     `json:"status" db:"status"`
	StartAt            *time.Time `json:"start_at" db:"start_at"`
	EndAt              *time.Time `json:"end_at" db:"end_at"`
}

// TableName 指定 CouponEntity 对应的数据库表名。
func (CouponEntity) TableName() string { return "coupon" }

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

func normalizeCouponEntity(c *CouponEntity) {
	if c.DiscountPercent != nil {
		v := TrimDecimalZeros(*c.DiscountPercent)
		c.DiscountPercent = &v
	}
	if c.StartAt != nil {
		t := c.StartAt.UTC()
		c.StartAt = &t
	}
	if c.EndAt != nil {
		t := c.EndAt.UTC()
		c.EndAt = &t
	}
}

const couponSelectRawCols = `id, name, CAST(discount_type AS CHAR) AS discount_type, discount_value_cents,
 CAST(discount_percent AS CHAR) AS discount_percent, free_minutes, min_charge_cents, valid_hours,
 total_quota, per_user_quota, CAST(status AS CHAR) AS status, start_at, end_at`

// ListAdminCoupons 按状态与名称关键词分页查询未删除券模板，返回当前页与总数。
func ListAdminCoupons(ctx context.Context, sqlDB *sql.DB, page paging.Page, status, keyword string) ([]CouponEntity, int64, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	base := db.Table("coupon").
		WhereNull("deleted_at").
		When(status != "", func(q *db.Query) *db.Query {
			return q.WhereEq("status", status)
		}).
		When(keyword != "", func(q *db.Query) *db.Query {
			return q.WhereRaw("name LIKE ? ESCAPE '!'", paging.LikePattern(keyword))
		})

	totalInt, err := base.Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	items, err := base.
		SelectRaw(couponSelectRawCols).
		OrderByDesc("id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[CouponEntity](ctx)
	if err != nil {
		return nil, 0, err
	}
	if items == nil {
		items = make([]CouponEntity, 0)
	}
	for i := range items {
		normalizeCouponEntity(&items[i])
	}
	return items, int64(totalInt), nil
}

// InsertCouponCtx 在 Laravel 事务上下文内新增状态为 active 的券模板并返回自增编号。
func InsertCouponCtx(ctx context.Context, item CouponEntity) (uint64, error) {
	var startParam, endParam any
	if item.StartAt != nil {
		startParam = dbtime.FormatMySQLParam(*item.StartAt)
	}
	if item.EndAt != nil {
		endParam = dbtime.FormatMySQLParam(*item.EndAt)
	}
	id, err := db.Table("coupon").InsertGetID(ctx, db.Values{
		"name":                 item.Name,
		"discount_type":        item.DiscountType,
		"discount_value_cents": item.DiscountValueCents,
		"discount_percent":     item.DiscountPercent,
		"free_minutes":         item.FreeMinutes,
		"min_charge_cents":     item.MinChargeCents,
		"valid_hours":          item.ValidHours,
		"total_quota":          item.TotalQuota,
		"per_user_quota":       item.PerUserQuota,
		"status":               "active",
		"start_at":             startParam,
		"end_at":               endParam,
	})
	if err != nil {
		return 0, err
	}
	return uint64(id), nil
}

// LockCouponCtx 在 Laravel 事务上下文内以 FOR UPDATE 锁定未删除券模板；不存在时返回 *db.NotFoundError（匹配 sql.ErrNoRows）。
func LockCouponCtx(ctx context.Context, couponID uint64) (CouponEntity, error) {
	c, err := db.Table("coupon").
		SelectRaw(couponSelectRawCols).
		WhereNull("deleted_at").
		WhereEq("id", couponID).
		LockForUpdate().
		First[CouponEntity](ctx)
	if err != nil {
		return CouponEntity{}, err
	}
	normalizeCouponEntity(&c)
	return c, nil
}

// UpdateCouponNameStatusCtx 在 Laravel 事务上下文内更新券模板名称与状态；调用方须已持有行锁。
func UpdateCouponNameStatusCtx(ctx context.Context, couponID uint64, name, status string) error {
	_, err := db.Table("coupon").WhereEq("id", couponID).Update(ctx, db.Values{
		"name":   name,
		"status": status,
	})
	return err
}

type couponStatsRowEntity struct {
	Granted int64 `db:"granted"`
	Unused  int64 `db:"unused"`
	Used    int64 `db:"used"`
	Expired int64 `db:"expired"`
}

// LoadCouponStats 读取券模板总额度与发放统计；模板不存在或已删除时返回 sql.ErrNoRows。
func LoadCouponStats(ctx context.Context, sqlDB *sql.DB, couponID uint64) (CouponStatsReply, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return CouponStatsReply{}, err
		}
	}
	totalQuota, err := db.Table("coupon").
		WhereEq("id", couponID).
		WhereNull("deleted_at").
		Value[uint32](ctx, "total_quota")
	if err != nil {
		return CouponStatsReply{}, err
	}
	nowParam := dbtime.FormatMySQLParam(dbtime.UTCMillis(time.Now()))
	row, err := db.SelectOne[couponStatsRowEntity](
		ctx,
		`SELECT COUNT(*) AS granted,
		 CAST(COALESCE(SUM(status IN ('unused','reserved') AND expired_at > ?), 0) AS SIGNED) AS unused,
		 CAST(COALESCE(SUM(status = 'used'), 0) AS SIGNED) AS used,
		 CAST(COALESCE(SUM(status = 'expired' OR (status IN ('unused','reserved') AND expired_at <= ?)), 0) AS SIGNED) AS expired
		 FROM coupon_grant WHERE coupon_id = ?`,
		nowParam, nowParam, couponID,
	)
	if err != nil {
		return CouponStatsReply{}, err
	}
	return CouponStatsReply{
		TotalQuota: totalQuota,
		Granted:    row.Granted,
		Unused:     row.Unused,
		Used:       row.Used,
		Expired:    row.Expired,
	}, nil
}

type grantReplayRowEntity struct {
	CouponID      uint64 `db:"coupon_id"`
	UserID        uint64 `db:"user_id"`
	CouponGrantID uint64 `db:"coupon_grant_id"`
}

// TableName 指定 grantReplayRowEntity 对应的数据库表名。
func (grantReplayRowEntity) TableName() string { return "coupon_grant_request" }

// GrantCouponOrReplayCtx 在 Laravel 事务上下文内按既定锁序幂等人工发券并返回 coupon_grant 编号。
func GrantCouponOrReplayCtx(ctx context.Context, couponID, userID uint64, reqID string) (uint64, error) {
	if id, hit, err := checkCouponGrantReplayCtx(ctx, couponID, userID, reqID); hit || err != nil {
		return id, err
	}
	type userStatusEntity struct {
		Status string `db:"status"`
	}
	userRow, err := db.Table("user").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("id", userID).
		WhereNull("deleted_at").
		LockForUpdate().
		First[userStatusEntity](ctx)
	if err != nil {
		return 0, err
	}
	c, err := LockCouponCtx(ctx, couponID)
	if err != nil {
		return 0, err
	}
	if id, hit, err := checkCouponGrantReplayCtx(ctx, couponID, userID, reqID); hit || err != nil {
		return id, err
	}

	now := time.Now().UTC()
	if userRow.Status != "active" ||
		c.Status != "active" ||
		(c.StartAt != nil && now.Before(*c.StartAt)) ||
		(c.EndAt != nil && !now.Before(*c.EndAt)) ||
		c.PerUserQuota == 0 {
		return 0, ErrManualGrantConflict
	}
	// 模板锁覆盖所有发券入口。读已提交事务只探查第 N 条发放记录；历史发放依然计入额度。
	quotaReached, err := db.SelectOne[bool](ctx, `SELECT
		EXISTS (SELECT 1 FROM coupon_grant WHERE coupon_id=? AND user_id=? LIMIT 1 OFFSET ?)
		OR (? AND EXISTS (SELECT 1 FROM coupon_grant WHERE coupon_id=? LIMIT 1 OFFSET ?))`,
		couponID, userID, c.PerUserQuota-1, c.TotalQuota > 0, couponID, max(int64(c.TotalQuota)-1, 0))
	if err != nil {
		return 0, err
	}
	if quotaReached {
		return 0, ErrManualGrantConflict
	}
	expires := now.Add(time.Duration(c.ValidHours) * time.Hour)
	if c.EndAt != nil && c.EndAt.Before(expires) {
		expires = *c.EndAt
	}
	gid, err := db.Table("coupon_grant").InsertGetID(ctx, db.Values{
		"coupon_id":       couponID,
		"user_id":         userID,
		"grant_source":    "manual",
		"status":          "unused",
		"expired_at":      dbtime.FormatMySQLParam(expires),
		"source_event_id": reqID,
	})
	if err != nil {
		return 0, err
	}
	if err := db.Table("coupon_grant_request").Insert(ctx, db.Values{
		"request_id":      reqID,
		"coupon_id":       couponID,
		"user_id":         userID,
		"coupon_grant_id": gid,
	}); err != nil {
		return 0, err
	}
	return uint64(gid), nil
}

func checkCouponGrantReplayCtx(ctx context.Context, couponID, userID uint64, reqID string) (uint64, bool, error) {
	prior, err := db.Table("coupon_grant_request").
		Select("coupon_id", "user_id", "coupon_grant_id").
		WhereEq("request_id", reqID).
		First[grantReplayRowEntity](ctx)
	if db.IsNotFound(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if prior.CouponID == couponID && prior.UserID == userID {
		return prior.CouponGrantID, true, nil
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

type activityRowEntity struct {
	ID              uint64     `db:"id"`
	Name            string     `db:"name"`
	TriggerType     string     `db:"trigger_type"`
	CouponID        uint64     `db:"coupon_id"`
	CouponName      *string    `db:"coupon_name"`
	InviterCouponID *uint64    `db:"inviter_coupon_id"`
	ThresholdCents  int64      `db:"threshold_cents"`
	MaxGrants       int32      `db:"max_grants"`
	PerUserLimit    int32      `db:"per_user_limit"`
	Status          string     `db:"status"`
	StartAt         time.Time  `db:"start_at"`
	EndAt           *time.Time `db:"end_at"`
	CreatedAt       *time.Time `db:"created_at"`
}

// TableName 指定 activityRowEntity 对应的数据库表名。
func (activityRowEntity) TableName() string { return "coupon_activity_rule" }

func (e activityRowEntity) toReply() ActivityReply {
	v := ActivityReply{
		ID:              e.ID,
		Name:            e.Name,
		TriggerType:     e.TriggerType,
		CouponID:        e.CouponID,
		InviterCouponID: e.InviterCouponID,
		ThresholdCents:  e.ThresholdCents,
		MaxGrants:       e.MaxGrants,
		PerUserLimit:    e.PerUserLimit,
		Status:          e.Status,
		StartAt:         e.StartAt.UTC(),
	}
	if e.CouponName != nil {
		v.CouponName = *e.CouponName
	}
	if e.EndAt != nil {
		t := e.EndAt.UTC()
		v.EndAt = &t
	}
	if e.CreatedAt != nil {
		v.CreatedAt = e.CreatedAt.UTC()
	} else {
		v.CreatedAt = dbtime.UTCMillis(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC))
	}
	return v
}

type couponGrantCountEntity struct {
	CouponID uint64 `db:"coupon_id"`
	Count    int64  `db:"cnt"`
}

const activitySelectRawCols = `r.id, r.name, CAST(r.trigger_type AS CHAR) AS trigger_type, r.coupon_id,
 r.inviter_coupon_id, r.threshold_cents, r.max_grants, r.per_user_limit, CAST(r.status AS CHAR) AS status,
 r.start_at, r.end_at`

// ListAdminActivities 按状态（空串不过滤）与名称关键词（空串不过滤）分页查询活动规则，
// 返回当前页（含各奖励券发放数）与总数。
func ListAdminActivities(ctx context.Context, sqlDB *sql.DB, page paging.Page, status, keyword string) ([]ActivityReply, int64, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	base := db.Table("coupon_activity_rule as r").
		LeftJoin("coupon as c", "c.id", "=", "r.coupon_id").
		WhereNull("r.deleted_at").
		When(status != "", func(q *db.Query) *db.Query {
			return q.WhereEq("r.status", status)
		}).
		When(keyword != "", func(q *db.Query) *db.Query {
			return q.WhereRaw("r.name LIKE ? ESCAPE '!'", paging.LikePattern(keyword))
		})

	totalInt, err := base.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := base.
		SelectRaw(activitySelectRawCols + ", c.name AS coupon_name, r.created_at").
		OrderByDesc("r.id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[activityRowEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]ActivityReply, 0, len(rows))
	cIDSet := make(map[uint64]struct{})
	var cIDs []uint64
	for _, r := range rows {
		item := r.toReply()
		items = append(items, item)
		if _, seen := cIDSet[item.CouponID]; !seen {
			cIDSet[item.CouponID] = struct{}{}
			cIDs = append(cIDs, item.CouponID)
		}
	}

	if len(cIDs) > 0 {
		gRows, err := db.Table("coupon_grant").
			SelectRaw("coupon_id, COUNT(*) AS cnt").
			WhereNull("deleted_at").
			WhereIn("grant_source", []string{"activity", "invite_reward"}).
			WhereIn("coupon_id", cIDs).
			GroupBy("coupon_id").
			Get[couponGrantCountEntity](ctx)
		if err != nil {
			return nil, 0, err
		}
		counts := make(map[uint64]int64, len(gRows))
		for _, gr := range gRows {
			counts[gr.CouponID] = gr.Count
		}
		for i := range items {
			items[i].GrantedCount = counts[items[i].CouponID]
		}
	}
	return items, int64(totalInt), nil
}

// LockActivityCtx 在 Laravel 事务上下文内以 FOR UPDATE 锁定未删除活动规则。
func LockActivityCtx(ctx context.Context, id uint64) (ActivityReply, error) {
	row, err := db.Table("coupon_activity_rule as r").
		SelectRaw(activitySelectRawCols+", NULL AS coupon_name, NULL AS created_at").
		WhereEq("r.id", id).
		WhereNull("r.deleted_at").
		LockForUpdate().
		First[activityRowEntity](ctx)
	if err != nil {
		return ActivityReply{}, err
	}
	return row.toReply(), nil
}

// LockCouponUsabilityCtx 在 Laravel 事务上下文内按券编号升序逐个加共享锁校验券可用性。
func LockCouponUsabilityCtx(ctx context.Context, couponIDs []uint64) (map[uint64]bool, error) {
	slices.Sort(couponIDs)
	usable := make(map[uint64]bool, len(couponIDs))
	type statusRowEntity struct {
		Status string `db:"status"`
	}
	for _, cid := range couponIDs {
		row, err := db.Table("coupon").
			SelectRaw("CAST(status AS CHAR) AS status").
			WhereEq("id", cid).
			WhereNull("deleted_at").
			SharedLock().
			First[statusRowEntity](ctx)
		if err == nil {
			usable[cid] = row.Status == "active"
		} else if !db.IsNotFound(err) {
			return nil, err
		}
	}
	return usable, nil
}

// DisableActivityCtx 在调用方持有规则行锁时仅停用规则。
func DisableActivityCtx(ctx context.Context, id uint64) error {
	_, err := db.Table("coupon_activity_rule").WhereEq("id", id).WhereNull("deleted_at").
		Update(ctx, db.Values{"status": "disabled"})
	return err
}

// UpdateActivityCtx 在 Laravel 事务上下文内更新未删除活动规则并返回受影响行数。
func UpdateActivityCtx(ctx context.Context, id uint64, in ActivityWriteRequest) (int64, error) {
	return db.Table("coupon_activity_rule").
		WhereEq("id", id).
		WhereNull("deleted_at").
		Update(ctx, db.Values{
			"name":              in.Name,
			"coupon_id":         in.CouponID,
			"inviter_coupon_id": in.InviterCouponID,
			"threshold_cents":   in.ThresholdCents,
			"max_grants":        in.MaxGrants,
			"per_user_limit":    in.PerUserLimit,
			"status":            in.Status,
			"start_at":          dbtime.FormatMySQLParam(in.StartAt),
			"end_at":            dbtime.FormatMySQLParam(in.EndAt),
		})
}

// InsertActivityCtx 在 Laravel 事务上下文内新增活动规则并返回自增编号。
func InsertActivityCtx(ctx context.Context, in ActivityWriteRequest) (uint64, error) {
	lastID, err := db.Table("coupon_activity_rule").InsertGetID(ctx, db.Values{
		"name":              in.Name,
		"trigger_type":      in.TriggerType,
		"coupon_id":         in.CouponID,
		"inviter_coupon_id": in.InviterCouponID,
		"threshold_cents":   in.ThresholdCents,
		"max_grants":        in.MaxGrants,
		"per_user_limit":    in.PerUserLimit,
		"status":            in.Status,
		"start_at":          dbtime.FormatMySQLParam(in.StartAt),
		"end_at":            dbtime.FormatMySQLParam(in.EndAt),
	})
	if err != nil {
		return 0, err
	}
	return uint64(lastID), nil
}
