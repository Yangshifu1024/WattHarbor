package adminapi

import (
	"database/sql"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/marketing"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

// ==================== 优惠券模板与人工发放 ====================

type couponCreateRequest struct {
	ID                 uint64          `json:"id"`
	Name               string          `json:"name"`
	DiscountType       string          `json:"discount_type"`
	DiscountValueCents *int64          `json:"discount_value_cents"`
	DiscountPercent    json.RawMessage `json:"discount_percent"`
	FreeMinutes        *uint32         `json:"free_minutes"`
	MinChargeCents     int64           `json:"min_charge_cents"`
	ValidHours         uint32          `json:"valid_hours"`
	TotalQuota         uint32          `json:"total_quota"`
	PerUserQuota       uint32          `json:"per_user_quota"`
	Status             string          `json:"status"`
	StartAt            *time.Time      `json:"start_at"`
	EndAt              *time.Time      `json:"end_at"`
}

func parseCouponPercent(raw json.RawMessage) (*string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, true
	}
	var s string
	if raw[0] == '"' {
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, false
		}
	} else {
		s = strings.TrimSpace(string(raw))
	}
	if s == "" {
		return nil, false
	}
	rat, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, false
	}
	if rat.Sign() <= 0 || rat.Cmp(big.NewRat(100, 1)) >= 0 {
		return nil, false
	}
	// 检查最多 2 位小数：rat * 100 须为整数。
	scaled := new(big.Rat).Mul(rat, big.NewRat(100, 1))
	if !scaled.IsInt() {
		return nil, false
	}
	norm := marketing.TrimDecimalZeros(rat.FloatString(2))
	return &norm, true
}

func (in couponCreateRequest) validate() (marketing.CouponEntity, string) {
	if in.ID != 0 || strings.TrimSpace(in.Name) == "" || utf8.RuneCountInString(in.Name) > 128 ||
		in.MinChargeCents < 0 || in.ValidHours < 1 || in.ValidHours > 87_600 || in.PerUserQuota == 0 ||
		(in.StartAt != nil && in.EndAt != nil && !in.EndAt.After(*in.StartAt)) {
		return marketing.CouponEntity{}, "优惠券名称、有效期或额度无效"
	}
	pct, pctOK := parseCouponPercent(in.DiscountPercent)
	if !pctOK {
		return marketing.CouponEntity{}, "优惠参数无效：满减分值须大于 0，折扣为 0–100 之间，免费时长为 1–1440 分钟"
	}
	valid := false
	switch {
	case in.DiscountType == "amount" && in.DiscountValueCents != nil && pct == nil && in.FreeMinutes == nil:
		valid = *in.DiscountValueCents > 0
	case in.DiscountType == "percentage" && in.DiscountValueCents == nil && pct != nil && in.FreeMinutes == nil:
		valid = true
	case in.DiscountType == "time_free" && in.DiscountValueCents == nil && pct == nil && in.FreeMinutes != nil:
		valid = *in.FreeMinutes >= 1 && *in.FreeMinutes <= 1440
	}
	if !valid {
		return marketing.CouponEntity{}, "优惠参数无效：满减分值须大于 0，折扣为 0–100 之间，免费时长为 1–1440 分钟"
	}
	var startAt, endAt *time.Time
	if in.StartAt != nil {
		t := in.StartAt.UTC()
		startAt = &t
	}
	if in.EndAt != nil {
		t := in.EndAt.UTC()
		endAt = &t
	}
	return marketing.CouponEntity{
		Name:               in.Name,
		DiscountType:       in.DiscountType,
		DiscountValueCents: in.DiscountValueCents,
		DiscountPercent:    pct,
		FreeMinutes:        in.FreeMinutes,
		MinChargeCents:     in.MinChargeCents,
		ValidHours:         in.ValidHours,
		TotalQuota:         in.TotalQuota,
		PerUserQuota:       in.PerUserQuota,
		Status:             "active",
		StartAt:            startAt,
		EndAt:              endAt,
	}, ""
}

func (s *Service) handleCouponsList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermCouponRead); err != nil {
		return respondAuthFailure(r, err)
	}
	page, filters, badMsg := parseStrictListQuery(r.Request.URL.RawQuery, 20, "status", "keyword")
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	status := filters["status"]
	if status != "" && status != "active" && status != "disabled" {
		return httpx.Invalid(r, "优惠券状态无效")
	}
	keyword := strings.TrimSpace(filters["keyword"])
	if utf8.RuneCountInString(keyword) > 128 {
		return httpx.Invalid(r, "关键词过长")
	}
	items, total, err := marketing.ListAdminCoupons(r.Context(), s.db, page, status, keyword)
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleCouponCreate(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermCouponCreate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	rawIn, badMsg := decodeStrictJSON[couponCreateRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	item, invalidMsg := rawIn.validate()
	if invalidMsg != "" {
		return httpx.Invalid(r, invalidMsg)
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermCouponCreate)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	id, err := marketing.InsertCoupon(r.Context(), tx, item)
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	item.ID = id
	if err := audit.Append(r.Context(), tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}, audit.Change{
		Module:    "coupon",
		Action:    "create",
		TargetID:  item.ID,
		RequestID: httpx.RequestID(r),
		Before:    nil,
		After:     item,
	}); err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err := tx.Commit(); err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return httpx.OK(r, item)
}

type couponUpdateRequest struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

func (s *Service) handleCouponUpdate(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermCouponUpdate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	couponID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[couponUpdateRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	if strings.TrimSpace(input.Name) == "" || utf8.RuneCountInString(input.Name) > 128 ||
		(input.Status != "active" && input.Status != "disabled") {
		return httpx.Invalid(r, "名称或状态无效")
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermCouponUpdate)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	before, err := marketing.LockCoupon(r.Context(), tx, couponID)
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err := marketing.UpdateCouponNameStatus(r.Context(), tx, couponID, input.Name, input.Status); err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err := audit.Append(r.Context(), tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}, audit.Change{
		Module:    "coupon",
		Action:    "update",
		TargetID:  couponID,
		RequestID: httpx.RequestID(r),
		Before:    before,
		After:     input,
	}); err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err := tx.Commit(); err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return httpx.OK(r, input)
}

func (s *Service) handleCouponStats(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermCouponRead); err != nil {
		return respondAuthFailure(r, err)
	}
	couponID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	st, err := marketing.LoadCouponStats(r.Context(), s.db, couponID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
		}
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	rate := 0.0
	if st.Granted > 0 {
		rate = float64(st.Used) / float64(st.Granted)
	}
	return httpx.OK(r, map[string]any{
		"total_quota":   st.TotalQuota,
		"granted_count": st.Granted,
		"unused_count":  st.Unused,
		"used_count":    st.Used,
		"expired_count": st.Expired,
		"usage_rate":    rate,
	})
}

type couponGrantRequest struct {
	RequestID string          `json:"request_id"`
	UserID    json.RawMessage `json:"user_id"`
}

func parseFlexibleDecimalUint64(raw json.RawMessage) (uint64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var s string
	if raw[0] == '"' {
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, false
		}
	} else {
		s = strings.TrimSpace(string(raw))
	}
	return parsePositiveUint64Str(s)
}

func (s *Service) handleCouponGrant(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermCouponGrant)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	couponID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[couponGrantRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	userID, uOK := parseFlexibleDecimalUint64(input.UserID)
	if !uOK || len(input.RequestID) != 36 || !validImportUUID(input.RequestID) {
		return httpx.Invalid(r, "请求编号或用户编号无效")
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermCouponGrant)
	if err != nil {
		return respondLockedProfileError(r, err)
	}

	grantID, err := marketing.GrantCouponOrReplay(r.Context(), tx, couponID, userID, input.RequestID)
	if err != nil {
		return respondCouponError(r, err)
	}
	if err := audit.Append(r.Context(), tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}, audit.Change{
		Module:    "coupon",
		Action:    "grant",
		TargetID:  couponID,
		RequestID: input.RequestID,
		Before:    nil,
		After:     map[string]string{"request_id": input.RequestID, "user_id": strconv.FormatUint(userID, 10)},
	}); err != nil {
		return respondCouponError(r, err)
	}
	if err := tx.Commit(); err != nil {
		return respondCouponError(r, err)
	}
	return httpx.OK(r, map[string]any{"coupon_grant_id": grantID, "request_id": input.RequestID})
}

func respondCouponError(r *web.Request, err error) *web.Response {
	if errors.Is(err, marketing.ErrManualGrantConflict) {
		return httpx.Error(r, http.StatusConflict, 2009, deviceConflictMsg)
	}
	if mysql.IsUniqueViolation(err) {
		return httpx.Error(r, http.StatusConflict, 2009, deviceConflictMsg)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}

// ==================== 营销活动规则 ====================

type activityRequest struct {
	Name            string  `json:"name"`
	TriggerType     string  `json:"trigger_type"`
	CouponID        uint64  `json:"coupon_id"`
	InviterCouponID *uint64 `json:"inviter_coupon_id"`
	ThresholdCents  int64   `json:"threshold_cents"`
	MaxGrants       int64   `json:"max_grants"`
	PerUserLimit    int64   `json:"per_user_limit"`
	Status          string  `json:"status"`
	StartAt         string  `json:"start_at"`
	EndAt           string  `json:"end_at"`
}

func (in *activityRequest) parse(now time.Time) (start, end time.Time, ok bool) {
	if in.Status == "" {
		in.Status = "active"
	}
	st, err := time.Parse(time.RFC3339Nano, in.StartAt)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	et, err := time.Parse(time.RFC3339Nano, in.EndAt)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	start, end = st.UTC(), et.UTC()
	if in.Name == "" || utf8.RuneCountInString(in.Name) > 128 || in.CouponID == 0 ||
		(in.Status != "active" && in.Status != "disabled") ||
		!end.After(start) || end.After(now.Add(365*24*time.Hour)) ||
		in.ThresholdCents < 0 || in.MaxGrants < 0 || in.PerUserLimit < 0 {
		return time.Time{}, time.Time{}, false
	}
	switch in.TriggerType {
	case "threshold_redeem":
		ok = in.ThresholdCents > 0
	case "invite_reward":
		ok = in.InviterCouponID != nil && *in.InviterCouponID > 0
	case "first_recharge", "holiday":
		ok = in.ThresholdCents == 0
	}
	return start, end, ok
}

func (s *Service) handleCouponActivitiesList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermCouponActivityRead); err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	keywordRaw, _ := paging.QueryFirst(raw, "keyword")
	keyword := strings.TrimSpace(keywordRaw)
	if utf8.RuneCountInString(keyword) > 128 || (status != "" && status != "active" && status != "disabled") {
		return httpx.Invalid(r, "关键词过长或状态无效")
	}
	if page.Number > 100_000 {
		return httpx.Invalid(r, "分页或活动状态无效")
	}

	items, total, err := marketing.ListAdminActivities(r.Context(), s.db, page, status, keyword)
	if err != nil {
		return respondCouponError(r, err)
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleCouponActivityCreate(r *web.Request) *web.Response {
	return s.saveCouponActivity(r, false)
}

func (s *Service) handleCouponActivityUpdate(r *web.Request) *web.Response {
	return s.saveCouponActivity(r, true)
}

func (s *Service) saveCouponActivity(r *web.Request, isUpdate bool) *web.Response {
	const actInvalidMsg = "活动规则无效：名称不能为空，门槛为非负分，窗口须为 RFC3339 且结束晚于开始，满减须设门槛，邀请有奖须设邀请人券"
	profile, err := s.requirePermission(r, rbac.PermCouponActivityManage)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	var targetID uint64
	if isUpdate {
		var ok bool
		targetID, ok = httpx.PathPositiveUint64(r, "id")
		if !ok {
			return httpx.Invalid(r, "ID 必须为正整数")
		}
	}
	input, badMsg := decodeStrictJSON[activityRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	start, end, ok := input.parse(time.Now().UTC())
	if !ok {
		if isUpdate {
			return httpx.Invalid(r, "活动规则无效")
		}
		return httpx.Invalid(r, actInvalidMsg)
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondCouponError(r, err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermCouponActivityManage)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	var before any
	if isUpdate {
		prev, err := marketing.LockActivity(r.Context(), tx, targetID)
		if errors.Is(err, sql.ErrNoRows) {
			return httpx.Error(r, http.StatusNotFound, 1004, "活动规则不存在")
		}
		if err != nil {
			return respondCouponError(r, err)
		}
		if prev.TriggerType != input.TriggerType {
			return httpx.Invalid(r, "活动触发类型不可修改")
		}
		before = prev
	}

	// 按模板编号加共享锁校验奖励券有效状态。
	cIDs := []uint64{input.CouponID}
	if input.InviterCouponID != nil && *input.InviterCouponID != 0 && *input.InviterCouponID != input.CouponID {
		cIDs = append(cIDs, *input.InviterCouponID)
	}
	usable, err := marketing.LockCouponUsability(r.Context(), tx, cIDs)
	if err != nil {
		return respondCouponError(r, err)
	}
	if !usable[input.CouponID] {
		return httpx.Invalid(r, "活动券不存在或已停用")
	}
	if input.InviterCouponID != nil && *input.InviterCouponID != 0 && !usable[*input.InviterCouponID] {
		return httpx.Invalid(r, "邀请人券不存在或已停用")
	}

	write := marketing.ActivityWriteRequest{
		Name:            input.Name,
		TriggerType:     input.TriggerType,
		CouponID:        input.CouponID,
		InviterCouponID: input.InviterCouponID,
		ThresholdCents:  input.ThresholdCents,
		MaxGrants:       input.MaxGrants,
		PerUserLimit:    input.PerUserLimit,
		Status:          input.Status,
		StartAt:         start,
		EndAt:           end,
	}
	action := "create"
	if isUpdate {
		action = "update"
		aff, err := marketing.UpdateActivity(r.Context(), tx, targetID, write)
		if err != nil {
			return respondCouponError(r, err)
		}
		if aff != 1 {
			return httpx.Error(r, http.StatusNotFound, 1004, "活动规则不存在")
		}
	} else {
		targetID, err = marketing.InsertActivity(r.Context(), tx, write)
		if err != nil {
			return respondCouponError(r, err)
		}
	}
	if err := audit.Append(r.Context(), tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}, audit.Change{
		Module:    "coupon_activity",
		Action:    action,
		TargetID:  targetID,
		RequestID: httpx.RequestID(r),
		Before:    before,
		After:     input,
	}); err != nil {
		return respondCouponError(r, err)
	}
	if err := tx.Commit(); err != nil {
		return respondCouponError(r, err)
	}
	return httpx.OK(r, map[string]any{"id": targetID})
}
