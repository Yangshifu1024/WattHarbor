package adminapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/announcement"
	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/card"
	"wattharbor/internal/domain/customer"
	"wattharbor/internal/domain/fault"
	"wattharbor/internal/domain/feedback"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// ==================== 公告 ====================

func (s *Service) handleAnnouncementsList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermAnnouncementRead); err != nil {
		return respondAuthFailure(r, err)
	}
	items, err := announcement.ListAdmin(r.Context(), s.db)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return respondOK(r, map[string]any{"items": items})
}

func (s *Service) handleAnnouncementCreate(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermAnnouncementCreate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	input, badMsg := decodeStrictJSON[announcement.PublishInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	start, err := input.Validate()
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermAnnouncementCreate)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	id, err := input.Insert(r.Context(), tx, current.ID, start)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err := audit.Append(r.Context(), tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}, audit.Change{
		Module:    "announcement",
		Action:    "create",
		TargetID:  id,
		RequestID: requestID(r),
		Before:    nil,
		After:     input.AuditSnapshot(current.ID),
	}); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err := tx.Commit(); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return respondOK(r, map[string]any{"id": id, "status": "published"})
}

// ==================== 设备告警 ====================

type alertItem struct {
	ID        uint64    `json:"id"`
	DeviceID  string    `json:"device_id"`
	Severity  string    `json:"severity"`
	Metric    string    `json:"metric"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Service) handleAlertsList(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermAlertRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	query := "SELECT a.id, a.device_id, CAST(a.severity AS CHAR) AS severity, a.metric, CAST(a.status AS CHAR) AS status, a.created_at FROM alert_event a"
	var args []any
	if !ds.Unrestricted {
		query += " JOIN device_meta d ON d.live_device_id = a.device_id WHERE TRUE"
		scFrag, scArgs := scopeDeviceSQL(ds)
		query += scFrag
		args = append(args, scArgs...)
	}
	query += " ORDER BY a.id DESC"

	rows, err := s.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = rows.Close() }()

	items := make([]alertItem, 0)
	for rows.Next() {
		var it alertItem
		if err := rows.Scan(&it.ID, &it.DeviceID, &it.Severity, &it.Metric, &it.Status, &it.CreatedAt); err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
		it.CreatedAt = it.CreatedAt.UTC()
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return respondOK(r, map[string]any{"items": items})
}

func (s *Service) handleAlertAck(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermAlertAck)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	alertID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermAlertAck)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	var deviceID, status string
	var createdMonth time.Time
	err = tx.QueryRowContext(
		r.Context(),
		"SELECT device_id, CAST(status AS CHAR), created_month FROM alert_event WHERE id = ? LIMIT 1 FOR UPDATE",
		alertID,
	).Scan(&deviceID, &status, &createdMonth)
	if errors.Is(err, sql.ErrNoRows) {
		return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	ds, err := scope.Lock(r.Context(), tx, current.ID)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if !ds.Unrestricted {
		scFrag, scArgs := scopeDeviceSQL(ds)
		var hit uint64
		err := tx.QueryRowContext(
			r.Context(),
			"SELECT id FROM device_meta d WHERE d.live_device_id = ?"+scFrag+" FOR SHARE",
			append([]any{deviceID}, scArgs...)...,
		).Scan(&hit)
		if errors.Is(err, sql.ErrNoRows) {
			return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
		}
		if err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
	}

	if status == "active" {
		if _, err := tx.ExecContext(
			r.Context(),
			"UPDATE alert_event SET status = 'acknowledged', acked_by = ?, acked_at = UTC_TIMESTAMP(3) WHERE id = ? AND created_month = ?",
			current.ID, alertID, createdMonth.UTC().Format("2006-01-02"),
		); err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
		if err := audit.Append(r.Context(), tx, audit.Actor{
			ID:       current.ID,
			Username: current.Username,
			ClientIP: s.clientIP(r),
		}, audit.Change{
			Module:    "alert",
			Action:    "ack",
			TargetID:  alertID,
			RequestID: requestID(r),
			Before:    map[string]string{"status": "active"},
			After:     map[string]string{"status": "acknowledged"},
		}); err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
		if err := tx.Commit(); err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
	} else if status != "acknowledged" {
		return respondWithCode(r, http.StatusConflict, 2009, deviceConflictMsg)
	}
	return respondOK(r, map[string]bool{"acknowledged": true})
}

// ==================== 报修工单 ====================

func parseFaultQueryParams(raw string, history bool) (paging.Page, string, string) {
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return paging.Page{}, "", err.Error()
	}
	status, _ := paging.QueryFirst(raw, "status")
	keyword, _ := paging.QueryFirst(raw, "keyword")
	allowed := status == "" || (!history && (status == "open" || status == "dispatched" || status == "fixed" || status == "closed"))
	if !allowed || utf8.RuneCountInString(strings.TrimSpace(keyword)) > 128 {
		return paging.Page{}, "", "关键词过长或状态无效"
	}
	if page.Number > 100_000 {
		if history {
			return paging.Page{}, "", "分页或报修编号无效"
		}
		return paging.Page{}, "", "分页或报修状态无效"
	}
	return page, status, ""
}

func (s *Service) handleFaultsList(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermFaultRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	page, status, badMsg := parseFaultQueryParams(r.Request.URL.RawQuery, false)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	items, total, err := fault.ListAdmin(r.Context(), s.db, profile.ID, page, status)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return respondOK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleFaultHistory(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermFaultRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	reportID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	page, _, badMsg := parseFaultQueryParams(r.Request.URL.RawQuery, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	items, total, err := fault.HistoryAdmin(r.Context(), s.db, profile.ID, reportID, page)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
		}
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return respondOK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleFaultDispatch(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermFaultDispatch)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	reportID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[fault.DispatchInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	err = fault.DispatchApply(r.Context(), s.db, audit.Actor{
		ID:       profile.ID,
		Username: profile.Username,
		ClientIP: s.clientIP(r),
	}, reportID, requestID(r), input)
	if err != nil {
		return respondFaultError(r, err)
	}
	return respondOK(r, map[string]any{"assigned_to": input.AssignedTo, "status": "dispatched"})
}

func (s *Service) handleFaultResolve(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermFaultResolve)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	reportID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[fault.ResolutionInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	err = fault.ResolveApply(r.Context(), s.db, audit.Actor{
		ID:       profile.ID,
		Username: profile.Username,
		ClientIP: s.clientIP(r),
	}, reportID, requestID(r), input)
	if err != nil {
		return respondFaultError(r, err)
	}
	return respondOK(r, map[string]any{"status": input.Status})
}

func respondFaultError(r *web.Request, err error) *web.Response {
	var inErr fault.InputErr
	if errors.As(err, &inErr) {
		return respondBadRequest(r, inErr.Error())
	}
	if errors.Is(err, fault.ErrConflict) {
		return respondWithCode(r, http.StatusConflict, 2009, deviceConflictMsg)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}

// ==================== 用户评价 ====================

func (s *Service) handleFeedbackList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermFeedbackRead); err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	keyword, _ := paging.QueryFirst(raw, "keyword")
	if (status != "" && status != "pending" && status != "processed" && status != "closed") ||
		utf8.RuneCountInString(strings.TrimSpace(keyword)) > 128 {
		return respondBadRequest(r, "关键词过长或状态无效")
	}
	items, total, err := feedback.ListAdmin(r.Context(), s.db, page, status)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return respondOK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleFeedbackReply(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermFeedbackReply)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	fbID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[feedback.ReplyInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	if !input.Validate() {
		return respondBadRequest(r, "请填写 1–2000 字回复或关闭反馈")
	}
	err = feedback.ApplyReply(r.Context(), s.db, audit.Actor{
		ID:       profile.ID,
		Username: profile.Username,
		ClientIP: s.clientIP(r),
	}, fbID, requestID(r), input)
	if err != nil {
		if errors.Is(err, feedback.ErrConflict) {
			return respondWithCode(r, http.StatusConflict, 2009, deviceConflictMsg)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
		}
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return respondOK(r, map[string]bool{"saved": true})
}

// ==================== 优惠券模板与人工发放 ====================

type couponItem struct {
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

type couponCreateRaw struct {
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
	norm := trimDecimalZeros(rat.FloatString(2))
	return &norm, true
}

func trimDecimalZeros(s string) string {
	if !strings.ContainsRune(s, '.') {
		return s
	}
	s = strings.TrimRight(s, "0")
	return strings.TrimRight(s, ".")
}

func (in couponCreateRaw) validate() (couponItem, string) {
	if in.ID != 0 || strings.TrimSpace(in.Name) == "" || utf8.RuneCountInString(in.Name) > 128 ||
		in.MinChargeCents < 0 || in.ValidHours < 1 || in.ValidHours > 87_600 || in.PerUserQuota == 0 ||
		(in.StartAt != nil && in.EndAt != nil && !in.EndAt.After(*in.StartAt)) {
		return couponItem{}, "优惠券名称、有效期或额度无效"
	}
	pct, pctOK := parseCouponPercent(in.DiscountPercent)
	if !pctOK {
		return couponItem{}, "优惠参数无效：满减分值须大于 0，折扣为 0–100 之间，免费时长为 1–1440 分钟"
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
		return couponItem{}, "优惠参数无效：满减分值须大于 0，折扣为 0–100 之间，免费时长为 1–1440 分钟"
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
	return couponItem{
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

const couponCols = `SELECT id, name, CAST(discount_type AS CHAR) AS discount_type, discount_value_cents,
 CAST(discount_percent AS CHAR) AS discount_percent, free_minutes, min_charge_cents, valid_hours,
 total_quota, per_user_quota, CAST(status AS CHAR) AS status, start_at, end_at FROM coupon WHERE deleted_at IS NULL`

func scanCoupon(scanner interface {
	Scan(dest ...any) error
}) (couponItem, error) {
	var c couponItem
	var valCents, freeMin sql.NullInt64
	var pct sql.NullString
	var startAt, endAt sql.NullTime
	if err := scanner.Scan(
		&c.ID, &c.Name, &c.DiscountType, &valCents, &pct, &freeMin,
		&c.MinChargeCents, &c.ValidHours, &c.TotalQuota, &c.PerUserQuota, &c.Status, &startAt, &endAt,
	); err != nil {
		return couponItem{}, err
	}
	if valCents.Valid {
		v := valCents.Int64
		c.DiscountValueCents = &v
	}
	if pct.Valid {
		v := trimDecimalZeros(pct.String)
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

func (s *Service) handleCouponsList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermCouponRead); err != nil {
		return respondAuthFailure(r, err)
	}
	rows, err := s.db.QueryContext(r.Context(), couponCols+" ORDER BY id DESC")
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = rows.Close() }()

	items := make([]couponItem, 0)
	for rows.Next() {
		c, err := scanCoupon(rows)
		if err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
		items = append(items, c)
	}
	if err := rows.Err(); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return respondOK(r, map[string]any{"items": items})
}

func (s *Service) handleCouponCreate(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermCouponCreate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	rawIn, badMsg := decodeStrictJSON[couponCreateRaw](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	item, invalidMsg := rawIn.validate()
	if invalidMsg != "" {
		return respondBadRequest(r, invalidMsg)
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermCouponCreate)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	var startParam, endParam any
	if item.StartAt != nil {
		startParam = dbtime.FormatMySQLParam(*item.StartAt)
	}
	if item.EndAt != nil {
		endParam = dbtime.FormatMySQLParam(*item.EndAt)
	}
	res, err := tx.ExecContext(
		r.Context(),
		`INSERT INTO coupon (name, discount_type, discount_value_cents, discount_percent, free_minutes,
		 min_charge_cents, valid_hours, total_quota, per_user_quota, status, start_at, end_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'active', ?, ?)`,
		item.Name, item.DiscountType, item.DiscountValueCents, item.DiscountPercent, item.FreeMinutes,
		item.MinChargeCents, item.ValidHours, item.TotalQuota, item.PerUserQuota, startParam, endParam,
	)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	id, err := res.LastInsertId()
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	item.ID = uint64(id)
	if err := audit.Append(r.Context(), tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}, audit.Change{
		Module:    "coupon",
		Action:    "create",
		TargetID:  item.ID,
		RequestID: requestID(r),
		Before:    nil,
		After:     item,
	}); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err := tx.Commit(); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return respondOK(r, item)
}

type couponUpdateInput struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

func (s *Service) handleCouponUpdate(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermCouponUpdate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	couponID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[couponUpdateInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	if strings.TrimSpace(input.Name) == "" || utf8.RuneCountInString(input.Name) > 128 ||
		(input.Status != "active" && input.Status != "disabled") {
		return respondBadRequest(r, "名称或状态无效")
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermCouponUpdate)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	before, err := scanCoupon(tx.QueryRowContext(r.Context(), couponCols+" AND id = ? FOR UPDATE", couponID))
	if errors.Is(err, sql.ErrNoRows) {
		return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if _, err := tx.ExecContext(r.Context(), "UPDATE coupon SET name = ?, status = ? WHERE id = ?", input.Name, input.Status, couponID); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err := audit.Append(r.Context(), tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}, audit.Change{
		Module:    "coupon",
		Action:    "update",
		TargetID:  couponID,
		RequestID: requestID(r),
		Before:    before,
		After:     input,
	}); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err := tx.Commit(); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return respondOK(r, input)
}

func (s *Service) handleCouponStats(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermCouponRead); err != nil {
		return respondAuthFailure(r, err)
	}
	couponID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	var totalQuota uint32
	if err := s.db.QueryRowContext(r.Context(), "SELECT total_quota FROM coupon WHERE id = ? AND deleted_at IS NULL", couponID).Scan(&totalQuota); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
		}
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	var granted, unused, used, expired int64
	if err := s.db.QueryRowContext(
		r.Context(),
		`SELECT COUNT(*),
		 CAST(COALESCE(SUM(status IN ('unused','reserved') AND expired_at > UTC_TIMESTAMP(3)), 0) AS SIGNED),
		 CAST(COALESCE(SUM(status = 'used'), 0) AS SIGNED),
		 CAST(COALESCE(SUM(status = 'expired' OR (status IN ('unused','reserved') AND expired_at <= UTC_TIMESTAMP(3))), 0) AS SIGNED)
		 FROM coupon_grant WHERE coupon_id = ?`,
		couponID,
	).Scan(&granted, &unused, &used, &expired); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	rate := 0.0
	if granted > 0 {
		rate = float64(used) / float64(granted)
	}
	return respondOK(r, map[string]any{
		"total_quota":   totalQuota,
		"granted_count": granted,
		"unused_count":  unused,
		"used_count":    used,
		"expired_count": expired,
		"usage_rate":    rate,
	})
}

type couponGrantInput struct {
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
	couponID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[couponGrantInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	userID, uOK := parseFlexibleDecimalUint64(input.UserID)
	if !uOK || len(input.RequestID) != 36 || !validImportUUID(input.RequestID) {
		return respondBadRequest(r, "请求编号或用户编号无效")
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermCouponGrant)
	if err != nil {
		return respondLockedProfileError(r, err)
	}

	grantID, err := grantCouponOrReplay(r.Context(), tx, couponID, userID, input.RequestID)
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
	return respondOK(r, map[string]any{"coupon_grant_id": grantID, "request_id": input.RequestID})
}

func grantCouponOrReplay(ctx context.Context, tx *sql.Tx, couponID, userID uint64, reqID string) (uint64, error) {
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
		return 0, &codedAccountErr{status: http.StatusConflict, code: 2009, message: deviceConflictMsg}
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
	return 0, false, &codedAccountErr{status: http.StatusConflict, code: 2009, message: deviceConflictMsg}
}

func respondCouponError(r *web.Request, err error) *web.Response {
	var coded *codedAccountErr
	if errors.As(err, &coded) {
		return respondWithCode(r, coded.status, coded.code, coded.message)
	}
	if mysql.IsUniqueViolation(err) {
		return respondWithCode(r, http.StatusConflict, 2009, deviceConflictMsg)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}

// ==================== 营销活动规则 ====================

type activityInput struct {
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

func (in *activityInput) parse(now time.Time) (start, end time.Time, ok bool) {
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

type activityView struct {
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

const activityCols = `SELECT r.id, r.name, CAST(r.trigger_type AS CHAR) AS trigger_type, r.coupon_id,
 r.inviter_coupon_id, r.threshold_cents, r.max_grants, r.per_user_limit, CAST(r.status AS CHAR) AS status,
 r.start_at, r.end_at`

func scanActivity(scanner interface {
	Scan(dest ...any) error
}) (activityView, error) {
	var v activityView
	var couponName sql.NullString
	var inviter sql.NullInt64
	var endAt, createdAt sql.NullTime
	if err := scanner.Scan(
		&v.ID, &v.Name, &v.TriggerType, &v.CouponID, &inviter, &v.ThresholdCents,
		&v.MaxGrants, &v.PerUserLimit, &v.Status, &v.StartAt, &endAt, &couponName, &createdAt,
	); err != nil {
		return activityView{}, err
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

func (s *Service) handleCouponActivitiesList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermCouponActivityRead); err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	keywordRaw, _ := paging.QueryFirst(raw, "keyword")
	keyword := strings.TrimSpace(keywordRaw)
	if utf8.RuneCountInString(keyword) > 128 || (status != "" && status != "active" && status != "disabled") {
		return respondBadRequest(r, "关键词过长或状态无效")
	}
	if page.Number > 100_000 {
		return respondBadRequest(r, "分页或活动状态无效")
	}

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
	if err := s.db.QueryRowContext(r.Context(), "SELECT COUNT(*)"+where, args...).Scan(&total); err != nil {
		return respondCouponError(r, err)
	}
	rows, err := s.db.QueryContext(
		r.Context(),
		activityCols+", c.name AS coupon_name, r.created_at"+where+" ORDER BY r.id DESC LIMIT ? OFFSET ?",
		append(slices.Clone(args), page.Size, page.Offset())...,
	)
	if err != nil {
		return respondCouponError(r, err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]activityView, 0)
	cIDSet := make(map[uint64]struct{})
	var cIDs []uint64
	for rows.Next() {
		item, err := scanActivity(rows)
		if err != nil {
			return respondCouponError(r, err)
		}
		items = append(items, item)
		if _, seen := cIDSet[item.CouponID]; !seen {
			cIDSet[item.CouponID] = struct{}{}
			cIDs = append(cIDs, item.CouponID)
		}
	}
	if err := rows.Err(); err != nil {
		return respondCouponError(r, err)
	}

	if len(cIDs) > 0 {
		ph := make([]string, len(cIDs))
		qArgs := make([]any, len(cIDs))
		for i, cid := range cIDs {
			ph[i] = "?"
			qArgs[i] = cid
		}
		gRows, err := s.db.QueryContext(
			r.Context(),
			"SELECT coupon_id, COUNT(*) FROM coupon_grant WHERE deleted_at IS NULL AND grant_source IN ('activity', 'invite_reward') AND coupon_id IN ("+strings.Join(ph, ",")+") GROUP BY coupon_id",
			qArgs...,
		)
		if err != nil {
			return respondCouponError(r, err)
		}
		defer func() { _ = gRows.Close() }()
		counts := make(map[uint64]int64, len(cIDs))
		for gRows.Next() {
			var cid uint64
			var cnt int64
			if err := gRows.Scan(&cid, &cnt); err != nil {
				return respondCouponError(r, err)
			}
			counts[cid] = cnt
		}
		if err := gRows.Err(); err != nil {
			return respondCouponError(r, err)
		}
		for i := range items {
			items[i].GrantedCount = counts[items[i].CouponID]
		}
	}
	return respondOK(r, map[string]any{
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
		targetID, ok = pathPositiveUint64(r, "id")
		if !ok {
			return respondBadRequest(r, "ID 必须为正整数")
		}
	}
	input, badMsg := decodeStrictJSON[activityInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	start, end, ok := input.parse(time.Now().UTC())
	if !ok {
		if isUpdate {
			return respondBadRequest(r, "活动规则无效")
		}
		return respondBadRequest(r, actInvalidMsg)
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
		prev, err := scanActivity(tx.QueryRowContext(r.Context(), activityCols+", NULL AS coupon_name, NULL AS created_at FROM coupon_activity_rule r WHERE r.id = ? AND r.deleted_at IS NULL FOR UPDATE", targetID))
		if errors.Is(err, sql.ErrNoRows) {
			return respondWithCode(r, http.StatusNotFound, 1004, "活动规则不存在")
		}
		if err != nil {
			return respondCouponError(r, err)
		}
		if prev.TriggerType != input.TriggerType {
			return respondBadRequest(r, "活动触发类型不可修改")
		}
		before = prev
	}

	// 按模板编号加共享锁校验奖励券有效状态。
	cIDs := []uint64{input.CouponID}
	if input.InviterCouponID != nil && *input.InviterCouponID != 0 && *input.InviterCouponID != input.CouponID {
		cIDs = append(cIDs, *input.InviterCouponID)
	}
	slices.Sort(cIDs)
	usable := make(map[uint64]bool, len(cIDs))
	for _, cid := range cIDs {
		var st string
		if err := tx.QueryRowContext(r.Context(), "SELECT CAST(status AS CHAR) FROM coupon WHERE id = ? AND deleted_at IS NULL FOR SHARE", cid).Scan(&st); err == nil {
			usable[cid] = st == "active"
		} else if !errors.Is(err, sql.ErrNoRows) {
			return respondCouponError(r, err)
		}
	}
	if !usable[input.CouponID] {
		return respondBadRequest(r, "活动券不存在或已停用")
	}
	if input.InviterCouponID != nil && *input.InviterCouponID != 0 && !usable[*input.InviterCouponID] {
		return respondBadRequest(r, "邀请人券不存在或已停用")
	}

	action := "create"
	if isUpdate {
		action = "update"
		res, err := tx.ExecContext(
			r.Context(),
			`UPDATE coupon_activity_rule SET name = ?, coupon_id = ?, inviter_coupon_id = ?, threshold_cents = ?,
			 max_grants = ?, per_user_limit = ?, status = ?, start_at = ?, end_at = ? WHERE id = ? AND deleted_at IS NULL`,
			input.Name, input.CouponID, input.InviterCouponID, input.ThresholdCents,
			input.MaxGrants, input.PerUserLimit, input.Status, dbtime.FormatMySQLParam(start), dbtime.FormatMySQLParam(end), targetID,
		)
		if err != nil {
			return respondCouponError(r, err)
		}
		if aff, _ := res.RowsAffected(); aff != 1 {
			return respondWithCode(r, http.StatusNotFound, 1004, "活动规则不存在")
		}
	} else {
		res, err := tx.ExecContext(
			r.Context(),
			`INSERT INTO coupon_activity_rule (name, trigger_type, coupon_id, inviter_coupon_id, threshold_cents, max_grants, per_user_limit, status, start_at, end_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			input.Name, input.TriggerType, input.CouponID, input.InviterCouponID, input.ThresholdCents,
			input.MaxGrants, input.PerUserLimit, input.Status, dbtime.FormatMySQLParam(start), dbtime.FormatMySQLParam(end),
		)
		if err != nil {
			return respondCouponError(r, err)
		}
		lastID, err := res.LastInsertId()
		if err != nil {
			return respondCouponError(r, err)
		}
		targetID = uint64(lastID)
	}
	if err := audit.Append(r.Context(), tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}, audit.Change{
		Module:    "coupon_activity",
		Action:    action,
		TargetID:  targetID,
		RequestID: requestID(r),
		Before:    before,
		After:     input,
	}); err != nil {
		return respondCouponError(r, err)
	}
	if err := tx.Commit(); err != nil {
		return respondCouponError(r, err)
	}
	return respondOK(r, map[string]any{"id": targetID})
}

// ==================== 终端用户列表与详情（充值分页） ====================

type adminEndUserItem struct {
	ID           string     `json:"id"`
	OpenID       string     `json:"openid"`
	UnionID      *string    `json:"union_id"`
	Nickname     *string    `json:"nickname"`
	AvatarURL    *string    `json:"avatar_url"`
	Gender       string     `json:"gender"`
	Status       string     `json:"status"`
	FirstSeenAt  time.Time  `json:"first_seen_at"`
	LastLoginAt  *time.Time `json:"last_login_at"`
	InviterID    *string    `json:"inviter_id"`
	CreatedAt    time.Time  `json:"created_at"`
	Phone        string     `json:"phone"`
	PhoneBound   bool       `json:"phone_bound"`
	BalanceCents int64      `json:"balance_cents"`
	FrozenCents  int64      `json:"frozen_cents"`
	OrderCount   int64      `json:"order_count"`
	TotalCents   int64      `json:"total_cents"`
	LastOrderAt  *time.Time `json:"last_order_at"`
}

type adminEndUserOrder struct {
	OrderID       uint64     `json:"order_id"`
	OrderNo       string     `json:"order_no"`
	DeviceID      string     `json:"device_id"`
	StationID     *uint64    `json:"station_id"`
	BusinessState string     `json:"business_status"`
	PaymentStatus string     `json:"payment_status"`
	TotalCents    *int64     `json:"total_cents"`
	CreatedAt     time.Time  `json:"created_at"`
	StartedAt     *time.Time `json:"started_at"`
}

const adminEndUserCols = `SELECT id, openid, unionid, nickname, avatar_url, phone, CAST(gender AS CHAR) AS gender,
 CAST(status AS CHAR) AS status, first_seen_at, last_login_at, inviter_id, created_at FROM ` + "`user`"

func scanEndUser(scanner interface {
	Scan(dest ...any) error
}) (uint64, adminEndUserItem, error) {
	var id uint64
	var openidBytes, unionBytes []byte
	var nick, avatar, phone sql.NullString
	var gender, status string
	var firstSeen, createdAt time.Time
	var lastLogin sql.NullTime
	var inviterID sql.NullInt64
	if err := scanner.Scan(
		&id, &openidBytes, &unionBytes, &nick, &avatar, &phone,
		&gender, &status, &firstSeen, &lastLogin, &inviterID, &createdAt,
	); err != nil {
		return 0, adminEndUserItem{}, err
	}
	u := adminEndUserItem{
		ID:          strconv.FormatUint(id, 10),
		OpenID:      string(openidBytes),
		Gender:      gender,
		Status:      status,
		FirstSeenAt: firstSeen.UTC(),
		CreatedAt:   createdAt.UTC(),
		Phone:       phone.String,
		PhoneBound:  phone.String != "",
	}
	if len(unionBytes) > 0 {
		v := string(unionBytes)
		u.UnionID = &v
	}
	if nick.Valid {
		v := nick.String
		u.Nickname = &v
	}
	if avatar.Valid {
		v := avatar.String
		u.AvatarURL = &v
	}
	if lastLogin.Valid {
		t := lastLogin.Time.UTC()
		u.LastLoginAt = &t
	}
	if inviterID.Valid {
		v := strconv.FormatInt(inviterID.Int64, 10)
		u.InviterID = &v
	}
	return id, u, nil
}

func (s *Service) decorateEndUsers(r *web.Request, ids []uint64, items []adminEndUserItem) error {
	if len(ids) == 0 {
		return nil
	}
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	idxMap := make(map[uint64]int, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = id
		idxMap[id] = i
	}
	inClause := strings.Join(ph, ",")

	wRows, err := s.db.QueryContext(r.Context(), "SELECT user_id, balance_cents, frozen_cents FROM wallet_account WHERE deleted_at IS NULL AND user_id IN ("+inClause+")", args...)
	if err != nil {
		return err
	}
	defer func() { _ = wRows.Close() }()
	for wRows.Next() {
		var uid uint64
		var bal, frz int64
		if err := wRows.Scan(&uid, &bal, &frz); err != nil {
			return err
		}
		if idx, ok := idxMap[uid]; ok {
			items[idx].BalanceCents = bal
			items[idx].FrozenCents = frz
		}
	}
	if err := wRows.Err(); err != nil {
		return err
	}

	oRows, err := s.db.QueryContext(
		r.Context(),
		"SELECT user_id, COUNT(*), CAST(COALESCE(SUM(total_cents), 0) AS CHAR), MAX(created_at) FROM charge_order WHERE deleted_at IS NULL AND user_id IN ("+inClause+") GROUP BY user_id",
		args...,
	)
	if err != nil {
		return err
	}
	defer func() { _ = oRows.Close() }()
	for oRows.Next() {
		var uid uint64
		var cnt int64
		var totStr string
		var lastOrd time.Time
		if err := oRows.Scan(&uid, &cnt, &totStr, &lastOrd); err != nil {
			return err
		}
		if idx, ok := idxMap[uid]; ok {
			tot, err := strconv.ParseInt(totStr, 10, 64)
			if err != nil {
				return err
			}
			items[idx].OrderCount = cnt
			items[idx].TotalCents = tot
			t := lastOrd.UTC().Truncate(time.Second)
			items[idx].LastOrderAt = &t
		}
	}
	return oRows.Err()
}

func (s *Service) handleEndUsersList(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermUserRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	keywordRaw, _ := paging.QueryFirst(raw, "keyword")
	keyword := strings.TrimSpace(keywordRaw)
	if utf8.RuneCountInString(keyword) > 128 || (status != "" && status != "active" && status != "frozen") {
		return respondBadRequest(r, "关键词过长或状态无效")
	}

	where := " WHERE deleted_at IS NULL"
	var args []any
	if status != "" {
		where += " AND status = ?"
		args = append(args, status)
	}
	if customer.ValidPhone(keyword) {
		where += " AND phone = ?"
		args = append(args, keyword)
	} else if keyword != "" {
		pat := paging.LikePattern(keyword)
		where += " AND (nickname LIKE ? ESCAPE '!' OR openid LIKE ? ESCAPE '!' OR unionid LIKE ? ESCAPE '!' OR phone LIKE ? ESCAPE '!')"
		args = append(args, pat, pat, pat, pat)
	}

	var total int64
	if err := s.db.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM `user`"+where, args...).Scan(&total); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	rows, err := s.db.QueryContext(
		r.Context(),
		adminEndUserCols+where+" ORDER BY last_login_at DESC, id DESC LIMIT ? OFFSET ?",
		append(slices.Clone(args), page.Size, page.Offset())...,
	)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = rows.Close() }()

	items := make([]adminEndUserItem, 0)
	var ids []uint64
	for rows.Next() {
		uid, item, err := scanEndUser(rows)
		if err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
		ids = append(ids, uid)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err := s.decorateEndUsers(r, ids, items); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return respondOK(r, map[string]any{
		"items":       items,
		"total":       total,
		"page":        page.Number,
		"page_size":   page.Size,
		"permissions": profile.Permissions,
	})
}

func (s *Service) handleEndUserDetail(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermUserRead); err != nil {
		return respondAuthFailure(r, err)
	}
	userID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	uid, item, err := scanEndUser(s.db.QueryRowContext(r.Context(), adminEndUserCols+" WHERE id = ? AND deleted_at IS NULL", userID))
	if errors.Is(err, sql.ErrNoRows) {
		return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	items := []adminEndUserItem{item}
	if err := s.decorateEndUsers(r, []uint64{uid}, items); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	var walletStatus string
	_ = s.db.QueryRowContext(r.Context(), "SELECT CAST(status AS CHAR) FROM wallet_account WHERE user_id = ? AND deleted_at IS NULL LIMIT 1", userID).Scan(&walletStatus)

	oRows, err := s.db.QueryContext(
		r.Context(),
		`SELECT c.id, c.order_no, c.device_id, i.station_id,
		 CAST(c.business_status AS CHAR) AS business_status, CAST(c.payment_status AS CHAR) AS payment_status,
		 c.total_cents, c.created_at, c.started_at FROM charge_order c
		 LEFT JOIN charge_payment_intent i ON i.charge_order_id = c.id
		 WHERE c.user_id = ? AND c.deleted_at IS NULL ORDER BY c.id DESC LIMIT 20`,
		userID,
	)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = oRows.Close() }()
	orders := make([]adminEndUserOrder, 0)
	for oRows.Next() {
		var o adminEndUserOrder
		var stID, tot sql.NullInt64
		var startAt sql.NullTime
		if err := oRows.Scan(&o.OrderID, &o.OrderNo, &o.DeviceID, &stID, &o.BusinessState, &o.PaymentStatus, &tot, &o.CreatedAt, &startAt); err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
		o.CreatedAt = o.CreatedAt.UTC()
		if stID.Valid {
			v := uint64(stID.Int64)
			o.StationID = &v
		}
		if tot.Valid {
			v := tot.Int64
			o.TotalCents = &v
		}
		if startAt.Valid {
			t := startAt.Time.UTC()
			o.StartedAt = &t
		}
		orders = append(orders, o)
	}
	if err := oRows.Err(); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}

	var granted, unused, faultsCount int64
	if err := s.db.QueryRowContext(
		r.Context(),
		`SELECT (SELECT COUNT(*) FROM coupon_grant WHERE user_id = ? AND deleted_at IS NULL),
		 (SELECT COUNT(*) FROM coupon_grant WHERE user_id = ? AND deleted_at IS NULL AND status = 'unused'),
		 (SELECT COUNT(*) FROM device_fault_report WHERE user_id = ? AND deleted_at IS NULL)`,
		userID, userID, userID,
	).Scan(&granted, &unused, &faultsCount); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}

	return respondOK(r, struct {
		adminEndUserItem
		WalletStatus  string              `json:"wallet_status"`
		RecentOrders  []adminEndUserOrder `json:"recent_orders"`
		CouponGranted int64               `json:"coupon_granted"`
		CouponUnused  int64               `json:"coupon_unused"`
		FaultReports  int64               `json:"fault_reports"`
	}{
		adminEndUserItem: items[0],
		WalletStatus:     walletStatus,
		RecentOrders:     orders,
		CouponGranted:    granted,
		CouponUnused:     unused,
		FaultReports:     faultsCount,
	})
}

type paymentOrderViewItem struct {
	PaymentOrderID    uint64     `json:"payment_order_id"`
	OutTradeNo        string     `json:"out_trade_no"`
	UserID            string     `json:"user_id"`
	BizType           string     `json:"biz_type"`
	Channel           string     `json:"channel"`
	AmountCents       int64      `json:"amount_cents"`
	DiscountCents     int64      `json:"discount_cents"`
	CashAmountCents   int64      `json:"cash_amount_cents"`
	ChannelTradeNo    string     `json:"channel_trade_no"`
	ChannelRefundedAt *time.Time `json:"channel_refunded_at"`
	Status            string     `json:"status"`
	PaidAt            *time.Time `json:"paid_at"`
	CreatedAt         time.Time  `json:"created_at"`
}

func parseStrictPageOnly(raw string) (paging.Page, string) {
	if strings.ContainsRune(raw, ';') {
		return paging.Page{}, "查询参数格式无效"
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '%' {
			if i+2 >= len(raw) || !isHexDigit(raw[i+1]) || !isHexDigit(raw[i+2]) {
				return paging.Page{}, "查询参数格式无效"
			}
		}
	}
	if raw != "" {
		hasPage, hasSize := false, false
		for _, pair := range strings.Split(raw, "&") {
			if pair == "" {
				continue
			}
			k, v, hasEq := strings.Cut(pair, "=")
			if !hasEq || v == "" {
				return paging.Page{}, "仅支持单值 page 和 page_size 分页参数"
			}
			switch k {
			case "page":
				if hasPage {
					return paging.Page{}, "仅支持单值 page 和 page_size 分页参数"
				}
				hasPage = true
			case "page_size":
				if hasSize {
					return paging.Page{}, "仅支持单值 page 和 page_size 分页参数"
				}
				hasSize = true
			default:
				return paging.Page{}, "仅支持单值 page 和 page_size 分页参数"
			}
		}
	}
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return paging.Page{}, err.Error()
	}
	return page, ""
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func (s *Service) handleEndUserRecharges(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermUserRead); err != nil {
		return respondAuthFailure(r, err)
	}
	userID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	page, badMsg := parseStrictPageOnly(r.Request.URL.RawQuery)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	var hit uint64
	if err := s.db.QueryRowContext(r.Context(), "SELECT id FROM `user` WHERE id = ? AND deleted_at IS NULL", userID).Scan(&hit); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
		}
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}

	var total int64
	if err := s.db.QueryRowContext(
		r.Context(),
		"SELECT COUNT(*) FROM payment_order WHERE deleted_at IS NULL AND user_id = ? AND biz_type = 'wallet_recharge'",
		userID,
	).Scan(&total); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	rows, err := s.db.QueryContext(
		r.Context(),
		`SELECT id, out_trade_no, user_id, CAST(biz_type AS CHAR) AS biz_type, CAST(channel AS CHAR) AS channel,
		 amount_cents, COALESCE(discount_cents, 0) AS discount_cents, COALESCE(cash_amount_cents, amount_cents) AS cash_amount_cents,
		 COALESCE(channel_trade_no, '') AS channel_trade_no, channel_refunded_at, CAST(status AS CHAR) AS status,
		 paid_at, created_at FROM payment_order
		 WHERE deleted_at IS NULL AND user_id = ? AND biz_type = 'wallet_recharge'
		 ORDER BY id DESC LIMIT ? OFFSET ?`,
		userID, page.Size, page.Offset(),
	)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = rows.Close() }()

	items := make([]paymentOrderViewItem, 0)
	for rows.Next() {
		var p paymentOrderViewItem
		var uid uint64
		var refAt, paidAt sql.NullTime
		if err := rows.Scan(
			&p.PaymentOrderID, &p.OutTradeNo, &uid, &p.BizType, &p.Channel,
			&p.AmountCents, &p.DiscountCents, &p.CashAmountCents, &p.ChannelTradeNo,
			&refAt, &p.Status, &paidAt, &p.CreatedAt,
		); err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
		p.UserID = strconv.FormatUint(uid, 10)
		p.CreatedAt = p.CreatedAt.UTC()
		if refAt.Valid {
			t := refAt.Time.UTC()
			p.ChannelRefundedAt = &t
		}
		if paidAt.Valid {
			t := paidAt.Time.UTC()
			p.PaidAt = &t
		}
		items = append(items, p)
	}
	if err := rows.Err(); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return respondOK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

// ==================== 在线卡后台管理 ====================

type adminOnlineCardBindInput struct {
	CardNo *string         `json:"card_no"`
	UserID json.RawMessage `json:"user_id"`
	Reason *string         `json:"reason"`
}

type adminOnlineCardChangeInput struct {
	Status *string `json:"status"`
	Reason *string `json:"reason"`
}

func validCardReason(raw *string) (string, bool) {
	if raw == nil {
		return "", false
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" || utf8.RuneCountInString(*raw) > 500 {
		return "", false
	}
	return *raw, true
}

func (s *Service) handleOnlineCardsList(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermUserRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	items, err := card.ListAdmin(r.Context(), s.db)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return respondOK(r, map[string]any{
		"items":       items,
		"permissions": profile.Permissions,
	})
}

func (s *Service) handleOnlineCardBind(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermOnlineCardManage)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	input, badMsg := decodeStrictJSON[adminOnlineCardBindInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	cardNo := ""
	if input.CardNo != nil {
		cardNo = strings.TrimSpace(*input.CardNo)
	}
	userID, uOK := parseFlexibleDecimalUint64(input.UserID)
	reason, rOK := validCardReason(input.Reason)
	if !card.ValidCardNumber(cardNo) || !uOK || !rOK {
		return respondBadRequest(r, "请填写32位十进制卡号、用户及核验绑定依据")
	}
	cardID, err := card.AdminBind(r.Context(), s.db, profile.ID, cardNo, userID, reason)
	if err != nil {
		return respondCardError(r, err)
	}
	return respondOK(r, map[string]any{"id": cardID})
}

func (s *Service) handleOnlineCardStatus(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermOnlineCardManage)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	cardID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[adminOnlineCardChangeInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	status := ""
	if input.Status != nil {
		status = *input.Status
	}
	reason, rOK := validCardReason(input.Reason)
	if (status != "active" && status != "lost" && status != "disabled" && status != "unbound") || !rOK {
		return respondBadRequest(r, "卡状态与依据无效")
	}
	if err := card.AdminChangeStatus(r.Context(), s.db, profile.ID, cardID, status, reason); err != nil {
		return respondCardError(r, err)
	}
	return respondOK(r, map[string]any{"id": cardID})
}

func respondCardError(r *web.Request, err error) *web.Response {
	if errors.Is(err, card.ErrCardBound) || errors.Is(err, card.ErrCardUnbound) {
		return respondWithCode(r, http.StatusConflict, 2009, err.Error())
	}
	if mysql.IsUniqueViolation(err) {
		return respondWithCode(r, http.StatusConflict, 2009, "编码已存在，请使用其他编码")
	}
	if errors.Is(err, sql.ErrNoRows) {
		return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	return respondWithCode(r, http.StatusServiceUnavailable, 5003, fmt.Sprintf("数据暂时无法读取或保存，请稍后重试"))
}
