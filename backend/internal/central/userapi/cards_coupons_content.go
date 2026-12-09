package userapi

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/web"

	"wattharbor/internal/domain/announcement"
	"wattharbor/internal/domain/card"
	"wattharbor/internal/domain/customer"
	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/fault"
	"wattharbor/internal/domain/feedback"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/paging"
)

// ==================== 在线卡 ====================

type userCardChangeInput struct {
	Status string `json:"status"`
}

func (s *Service) handleCardsList(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	items, err := card.ListUser(r.Context(), s.db, userID)
	if err != nil {
		slog.Warn("读取用户在线卡失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "卡信息暂不可用")
	}
	return respondOK(r, map[string]any{"items": items})
}

func (s *Service) handleCardStatus(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	in, ok := decodeJSON[userCardChangeInput](r, 4<<10)
	if !ok || (in.Status != "lost" && in.Status != "unbound") {
		return respondBadRequest(r, "仅可挂失或解绑自己的卡")
	}
	cardNo := r.PathValue("card_no")
	if err := card.ChangeUserStatus(r.Context(), s.db, cardNo, userID, in.Status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return respondWithCode(r, http.StatusNotFound, 1004, "卡不存在")
		}
		slog.Warn("保存用户在线卡状态失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "卡状态暂不可保存")
	}
	return respondOK(r, map[string]string{"status": in.Status})
}

// ==================== 优惠券 ====================

type userAvailableCoupon struct {
	CouponID       uint64    `json:"coupon_id"`
	Name           string    `json:"name"`
	GrantID        uint64    `json:"grant_id"`
	DiscountType   string    `json:"discount_type"`
	MinChargeCents int64     `json:"min_charge_cents"`
	ExpiresAt      time.Time `json:"expires_at"`
}

type userOwnedCoupon struct {
	userAvailableCoupon
	DiscountValueCents *int64    `json:"discount_value_cents"`
	DiscountPercent    *float64  `json:"discount_percent"`
	Status             string    `json:"status"`
	ExpiredAt          time.Time `json:"expired_at"`
	Usable             bool      `json:"usable"`
}

const activeCouponsFrom = ` FROM coupon_grant g
 JOIN coupon c ON c.id = g.coupon_id AND c.deleted_at IS NULL AND c.status = 'active'
 WHERE g.deleted_at IS NULL AND g.user_id = ?`

func (s *Service) handleCouponsAvailable(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	rows, err := s.db.QueryContext(
		r.Context(),
		`SELECT g.coupon_id, c.name, g.id AS grant_id, CAST(c.discount_type AS CHAR) AS discount_type,
		 c.min_charge_cents, g.expired_at`+activeCouponsFrom+`
		 AND g.status = 'unused' AND g.expired_at > UTC_TIMESTAMP(3)
		 ORDER BY g.expired_at, g.id`,
		userID,
	)
	if err != nil {
		slog.Warn("用户优惠券查询失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "优惠券暂时无法读取")
	}
	defer func() { _ = rows.Close() }()

	items := make([]userAvailableCoupon, 0)
	for rows.Next() {
		var c userAvailableCoupon
		if err := rows.Scan(&c.CouponID, &c.Name, &c.GrantID, &c.DiscountType, &c.MinChargeCents, &c.ExpiresAt); err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "优惠券暂时无法读取")
		}
		c.ExpiresAt = c.ExpiresAt.UTC()
		items = append(items, c)
	}
	if err := rows.Err(); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "优惠券暂时无法读取")
	}
	return respondOK(r, map[string]any{"items": items})
}

func (s *Service) handleCouponsOwned(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.Read(raw, 20)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	if status != "" && status != "unused" && status != "used" && status != "expired" {
		return respondBadRequest(r, "优惠券状态无效")
	}
	onlyUsableRaw, _ := paging.QueryFirst(raw, "only_usable")
	onlyUsable := onlyUsableRaw == "true"

	now := time.Now().UTC()
	where := activeCouponsFrom
	args := []any{userID}
	if status != "" {
		where += " AND (CASE WHEN g.status IN ('unused', 'reserved') AND g.expired_at <= ? THEN 'expired' WHEN g.status = 'reserved' THEN 'unused' ELSE CAST(g.status AS CHAR) END) = ?"
		args = append(args, now, status)
	}
	if onlyUsable {
		where += " AND g.status = 'unused' AND g.expired_at > ?"
		args = append(args, now)
	}

	var total int64
	if err := s.db.QueryRowContext(r.Context(), "SELECT COUNT(*)"+where, args...).Scan(&total); err != nil {
		slog.Warn("用户优惠券计数失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "优惠券暂时无法读取")
	}

	rows, err := s.db.QueryContext(
		r.Context(),
		`SELECT g.coupon_id, c.name, g.id AS grant_id, CAST(c.discount_type AS CHAR) AS discount_type,
		 c.min_charge_cents, g.expired_at, CAST(g.status AS CHAR) AS stored_status,
		 c.discount_value_cents, CAST(c.discount_percent * 100 AS SIGNED) AS discount_bp`+
			where+" ORDER BY g.status, g.expired_at, g.id LIMIT ? OFFSET ?",
		append(args, page.Size, page.Offset())...,
	)
	if err != nil {
		slog.Warn("用户优惠券列表查询失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "优惠券暂时无法读取")
	}
	defer func() { _ = rows.Close() }()

	items := make([]userOwnedCoupon, 0)
	for rows.Next() {
		var c userOwnedCoupon
		var storedStatus string
		var valCents, bp sql.NullInt64
		if err := rows.Scan(
			&c.CouponID, &c.Name, &c.GrantID, &c.DiscountType,
			&c.MinChargeCents, &c.ExpiresAt, &storedStatus, &valCents, &bp,
		); err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "优惠券暂时无法读取")
		}
		c.ExpiresAt = c.ExpiresAt.UTC()
		c.ExpiredAt = c.ExpiresAt
		effectiveStatus := storedStatus
		if (effectiveStatus == "unused" || effectiveStatus == "reserved") && !c.ExpiresAt.After(now) {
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
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "优惠券暂时无法读取")
	}
	return respondOK(r, map[string]any{
		"items":     items,
		"count":     total,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

// ==================== 公开公告 ====================

func (s *Service) handleAnnouncementsList(r *web.Request) *web.Response {
	page, err := paging.Read(r.Request.URL.RawQuery, 20)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	items, err := announcement.ListActive(r.Context(), s.db, page.Size, page.Offset(), nil)
	if err != nil {
		slog.Warn("公开公告查询未完成", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "公告暂时无法读取")
	}
	total, err := announcement.CountGlobalActive(r.Context(), s.db)
	if err != nil {
		slog.Warn("公开公告计数未完成", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "公告暂时无法读取")
	}
	return respondOK(r, map[string]any{
		"items":     items,
		"page":      page.Number,
		"page_size": page.Size,
		"total":     total,
	})
}

// ==================== 设备报修 ====================

func (s *Service) handleFaultReport(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	in, ok := decodeJSON[fault.Submission](r, 64<<10)
	if !ok {
		return respondBadRequest(r, "报修请求无效")
	}
	if err := in.Validate(); err != nil {
		return respondBadRequest(r, err.Error())
	}
	reportID, err := fault.SaveUserReport(r.Context(), s.db, userID, in)
	if err != nil {
		slog.Warn("用户报修保存未完成", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	return respondOK(r, map[string]string{
		"id":     strconv.FormatUint(reportID, 10),
		"status": "open",
	})
}

func (s *Service) handleFaultsList(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	page, err := paging.Read(r.Request.URL.RawQuery, 20)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	items, total, err := fault.ListUser(r.Context(), s.db, userID, page)
	if err != nil {
		slog.Warn("用户报修读取未完成", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "报修记录暂时无法读取")
	}
	return respondOK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleFaultHistory(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	reportID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "报修编号无效")
	}
	items, err := fault.HistoryUser(r.Context(), s.db, userID, reportID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return respondWithCode(r, http.StatusNotFound, 1004, "报修记录不存在")
		}
		slog.Warn("用户报修进度读取未完成", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "处理进度暂时无法读取")
	}
	return respondOK(r, map[string]any{"items": items})
}

// ==================== 订单评价 ====================

func (s *Service) handleFeedbackSubmit(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	rawOrderID := r.PathValue("order_id")
	trimmed := strings.TrimSpace(rawOrderID)
	if trimmed == "" || len(trimmed) > 64 {
		return respondBadRequest(r, "订单号无效")
	}
	orderID, err := feedback.ResolveUserOrderID(r.Context(), s.db, userID, rawOrderID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return respondWithCode(r, http.StatusNotFound, 1004, "订单不存在")
		}
		slog.Warn("评价订单查询未完成", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	in, ok := decodeJSON[feedback.Submission](r, 32<<10)
	if !ok {
		return respondBadRequest(r, "反馈请求无效")
	}
	if msg := in.Validate(); msg != "" {
		return respondBadRequest(r, msg)
	}
	fbID, err := feedback.SaveUserFeedback(r.Context(), s.db, userID, orderID, in)
	if err != nil {
		if errors.Is(err, feedback.ErrOrderNotFound) {
			return respondWithCode(r, http.StatusNotFound, 1004, "订单不存在或不可评价")
		}
		if errors.Is(err, feedback.ErrAlreadyExists) {
			return respondWithCode(r, http.StatusConflict, 2009, "该订单已评价")
		}
		slog.Warn("用户评价未提交", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "反馈提交失败，请稍后重试")
	}
	return respondOK(r, map[string]any{
		"submitted":   true,
		"feedback_id": fbID,
	})
}

// ==================== 匿名扫码与报价 ====================

type scanResolveInput struct {
	Code   string `json:"code"`
	PortID string `json:"port_id"`
}

func (s *Service) handleScanResolve(r *web.Request) *web.Response {
	in, ok := decodeJSON[scanResolveInput](r, 8<<10)
	if !ok {
		return respondBadRequest(r, "invalid scan request")
	}
	code, valid := device.CanonicalScanCode(in.Code)
	if !valid {
		return respondBadRequest(r, "invalid scan code")
	}
	scan, err := device.LookupScan(r.Context(), s.db, s.gateway, code)
	if err != nil {
		return respondScanError(r, err)
	}
	return respondOK(r, scan)
}

func (s *Service) handleScanPort(r *web.Request) *web.Response {
	in, ok := decodeJSON[scanResolveInput](r, 8<<10)
	if !ok {
		return respondBadRequest(r, "invalid scan request")
	}
	if !device.CodeValid(in.PortID) {
		return respondBadRequest(r, "invalid scan code")
	}
	scan, err := device.LookupScan(r.Context(), s.db, s.gateway, in.PortID)
	if err != nil {
		return respondScanError(r, err)
	}
	if scan.Kind != "port" || scan.Port == nil {
		return respondWithCode(r, http.StatusNotFound, 1004, "port not found")
	}
	return respondOK(r, scan.Port)
}

type scanOffersInput struct {
	PortID string `json:"port_id"`
}

func (s *Service) handleScanOffers(r *web.Request) *web.Response {
	in, ok := decodeJSON[scanOffersInput](r, 8<<10)
	if !ok || !device.CodeValid(in.PortID) {
		return respondBadRequest(r, "端口编码无效")
	}
	scan, err := device.LookupScan(r.Context(), s.db, s.gateway, in.PortID)
	if err != nil {
		if errors.Is(err, device.ErrScanNotFound) {
			return respondWithCode(r, http.StatusNotFound, 1004, "端口不存在")
		}
		slog.Warn("报价读取扫码端口失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "设备信息暂不可读取，请稍后重试")
	}
	if scan.Kind != "port" || scan.Port == nil {
		return respondWithCode(r, http.StatusNotFound, 1004, "端口不存在")
	}
	if scan.DeviceStatus != "enabled" {
		return respondWithCode(r, http.StatusConflict, 2001, "设备已暂停服务，请选择其他设备")
	}
	rule, err := pricing.LoadActiveRule(r.Context(), s.db, scan.StationID, scan.DeviceID)
	if err != nil {
		slog.Warn("扫码端口计费方案暂不可读", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "充电方案暂时无法读取")
	}
	if err := pricing.CheckDeviceAdapter(r.Context(), s.db, scan.StationID, scan.DeviceID); err != nil {
		return respondWithCode(r, http.StatusConflict, 2009, err.Error())
	}
	items, err := rule.Scheme.Offers(rule.ID, scan.StationID, rule.Device)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "充电方案暂时无法读取")
	}
	return respondOK(r, map[string]any{
		"station_id":     scan.StationID,
		"port_id":        in.PortID,
		"items":          items,
		"display":        rule.Scheme.Display,
		"stop_when_full": rule.Scheme.Stop.StopWhenFull,
	})
}

func respondScanError(r *web.Request, err error) *web.Response {
	if errors.Is(err, device.ErrScanNotFound) {
		return respondWithCode(r, http.StatusNotFound, 1004, "scan code not found")
	}
	slog.Warn("设备扫码未完成", "error", err)
	return respondWithCode(r, http.StatusServiceUnavailable, 5001, "device lookup unavailable")
}
