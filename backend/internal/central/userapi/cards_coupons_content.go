package userapi

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"

	"wattharbor/internal/domain/announcement"
	"wattharbor/internal/domain/card"
	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/fault"
	"wattharbor/internal/domain/feedback"
	"wattharbor/internal/domain/insurance"
	"wattharbor/internal/domain/marketing"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
)

// ==================== 在线卡 ====================

type userCardChangeRequest struct {
	Status string `json:"status"`
}

// Rules 声明用户自助变更卡状态仅允许 lost 或 unbound。
func (req *userCardChangeRequest) Rules() validation.Rules {
	return validation.For(req,
		rule.Field(&req.Status,
			rule.Message(rule.Required, "仅可挂失或解绑自己的卡"),
			rule.Message(rule.In("lost", "unbound"), "仅可挂失或解绑自己的卡"),
		),
	)
}

func (s *Service) handleCardsList(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	items, err := card.ListUser(r.Context(), s.db, userID)
	if err != nil {
		slog.Warn("读取用户在线卡失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "卡信息暂不可用"))
	}
	return httpx.OK(r, map[string]any{"items": items})
}

func (s *Service) handleCardStatus(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	in, err := httpx.Validate[userCardChangeRequest](r, 4<<10)
	if err != nil {
		return web.Fail(err)
	}
	cardNo := r.PathValue("card_no")
	if err := card.ChangeUserStatus(r.Context(), s.db, cardNo, userID, in.Status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return web.Fail(httpx.NewError(http.StatusNotFound, 1004, "卡不存在"))
		}
		slog.Warn("保存用户在线卡状态失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "卡状态暂不可保存"))
	}
	return httpx.OK(r, map[string]string{"status": in.Status})
}

// ==================== 优惠券 ====================

func (s *Service) handleCouponsAvailable(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	items, err := marketing.ListUserAvailableCoupons(r.Context(), s.db, userID)
	if err != nil {
		slog.Warn("用户优惠券查询失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "优惠券暂时无法读取"))
	}
	return httpx.OK(r, map[string]any{"items": items})
}

func (s *Service) handleCouponsOwned(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.Read(raw, 20)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, err.Error()))
	}
	status, _ := paging.QueryFirst(raw, "status")
	if status != "" && status != "unused" && status != "used" && status != "expired" {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "优惠券状态无效"))
	}
	onlyUsableRaw, _ := paging.QueryFirst(raw, "only_usable")
	req := marketing.UserOwnedCouponsRequest{
		UserID:     userID,
		Status:     status,
		OnlyUsable: onlyUsableRaw == "true",
		Now:        time.Now().UTC(),
	}

	total, err := marketing.CountUserOwnedCoupons(r.Context(), s.db, req)
	if err != nil {
		slog.Warn("用户优惠券计数失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "优惠券暂时无法读取"))
	}
	items, err := marketing.ListUserOwnedCoupons(r.Context(), s.db, req, page)
	if err != nil {
		slog.Warn("用户优惠券列表查询失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "优惠券暂时无法读取"))
	}
	return httpx.OK(r, map[string]any{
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
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, err.Error()))
	}
	items, err := announcement.ListActive(r.Context(), s.db, page.Size, page.Offset(), nil)
	if err != nil {
		slog.Warn("公开公告查询未完成", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "公告暂时无法读取"))
	}
	total, err := announcement.CountGlobalActive(r.Context(), s.db)
	if err != nil {
		slog.Warn("公开公告计数未完成", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "公告暂时无法读取"))
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"page":      page.Number,
		"page_size": page.Size,
		"total":     total,
	})
}

// ==================== 设备报修 ====================

func (s *Service) handleFaultReport(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	in, err := httpx.Validate[fault.Submission](r, 64<<10)
	if err != nil {
		return web.Fail(err)
	}
	reportID, err := fault.SaveUserReport(r.Context(), s.db, userID, in)
	if err != nil {
		var invalid fault.InputErr
		if errors.As(err, &invalid) {
			return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, invalid.Error()))
		}
		slog.Warn("用户报修保存未完成", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试"))
	}
	return httpx.OK(r, map[string]string{
		"id":     strconv.FormatUint(reportID, 10),
		"status": "open",
	})
}

func (s *Service) handleFaultsList(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	page, err := paging.Read(r.Request.URL.RawQuery, 20)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, err.Error()))
	}
	items, total, err := fault.ListUser(r.Context(), s.db, userID, page)
	if err != nil {
		slog.Warn("用户报修读取未完成", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "报修记录暂时无法读取"))
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleFaultHistory(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	reportID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "报修编号无效"))
	}
	items, err := fault.HistoryUser(r.Context(), s.db, userID, reportID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return web.Fail(httpx.NewError(http.StatusNotFound, 1004, "报修记录不存在"))
		}
		slog.Warn("用户报修进度读取未完成", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "处理进度暂时无法读取"))
	}
	return httpx.OK(r, map[string]any{"items": items})
}

// ==================== 订单评价 ====================

func (s *Service) handleFeedbackList(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.Read(raw, 20)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, err.Error()))
	}
	statusRaw, _ := paging.QueryFirst(raw, "status")
	status := strings.TrimSpace(statusRaw)
	switch status {
	case "", "pending", "processed", "closed":
	default:
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "反馈状态无效"))
	}
	if s.db == nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "反馈记录暂时无法读取"))
	}
	items, total, err := feedback.ListUser(r.Context(), s.db, userID, page, status)
	if err != nil {
		slog.Warn("用户反馈列表查询失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "反馈记录暂时无法读取"))
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleFeedbackSubmit(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	rawOrderID := r.PathValue("order_id")
	trimmed := strings.TrimSpace(rawOrderID)
	if trimmed == "" || len(trimmed) > 64 {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "订单号无效"))
	}
	orderID, err := feedback.ResolveUserOrderID(r.Context(), s.db, userID, rawOrderID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return web.Fail(httpx.NewError(http.StatusNotFound, 1004, "订单不存在"))
		}
		slog.Warn("评价订单查询未完成", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试"))
	}
	in, err := httpx.Validate[feedback.Submission](r, 32<<10)
	if err != nil {
		return web.Fail(err)
	}
	if msg := in.Validate(); msg != "" {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, msg))
	}
	fbID, err := feedback.SaveUserFeedback(r.Context(), s.db, userID, orderID, in)
	if err != nil {
		if errors.Is(err, feedback.ErrOrderNotFound) {
			return web.Fail(httpx.NewError(http.StatusNotFound, 1004, "订单不存在或不可评价"))
		}
		if errors.Is(err, feedback.ErrAlreadyExists) {
			return web.Fail(httpx.NewError(http.StatusConflict, 2009, "该订单已评价"))
		}
		slog.Warn("用户评价未提交", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "反馈提交失败，请稍后重试"))
	}
	return httpx.OK(r, map[string]any{
		"submitted":   true,
		"feedback_id": fbID,
	})
}

// ==================== 匿名扫码与报价 ====================

type scanResolveRequest struct {
	Code string `json:"code"`
}

// Rules 声明扫码解析请求中的码值必填。
func (req *scanResolveRequest) Rules() validation.Rules {
	return validation.For(req,
		rule.Field(&req.Code, rule.Message(rule.Required, "invalid scan code")),
	)
}

type scanPortRequest struct {
	PortID string `json:"port_id"`
}

// Rules 声明扫码端口请求中的端口编码必填。
func (req *scanPortRequest) Rules() validation.Rules {
	return validation.For(req,
		rule.Field(&req.PortID, rule.Message(rule.Required, "invalid scan code")),
	)
}

func (s *Service) handleScanResolve(r *web.Request) *web.Response {
	in, err := httpx.Validate[scanResolveRequest](r, 8<<10)
	if err != nil {
		return web.Fail(err)
	}
	code, valid := device.CanonicalScanCode(in.Code)
	if !valid {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "invalid scan code"))
	}
	scan, err := device.LookupScan(r.Context(), s.db, s.gateway, code)
	if err != nil {
		return web.Fail(mapScanError(err))
	}
	return httpx.OK(r, scan)
}

func (s *Service) handleScanPort(r *web.Request) *web.Response {
	in, err := httpx.Validate[scanPortRequest](r, 8<<10)
	if err != nil {
		return web.Fail(err)
	}
	if !device.CodeValid(in.PortID) {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "invalid scan code"))
	}
	scan, err := device.LookupScan(r.Context(), s.db, s.gateway, in.PortID)
	if err != nil {
		return web.Fail(mapScanError(err))
	}
	if scan.Kind != "port" || scan.Port == nil {
		return web.Fail(httpx.NewError(http.StatusNotFound, 1004, "port not found"))
	}
	return httpx.OK(r, scan.Port)
}

type scanOffersRequest struct {
	PortID string `json:"port_id"`
}

// Rules 声明扫码报价请求中的端口编码必填。
func (req *scanOffersRequest) Rules() validation.Rules {
	return validation.For(req,
		rule.Field(&req.PortID, rule.Message(rule.Required, "端口编码无效")),
	)
}

func (s *Service) handleScanOffers(r *web.Request) *web.Response {
	in, err := httpx.Validate[scanOffersRequest](r, 8<<10)
	if err != nil {
		return web.Fail(err)
	}
	if !device.CodeValid(in.PortID) {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "端口编码无效"))
	}
	scan, err := device.LookupScan(r.Context(), s.db, s.gateway, in.PortID)
	if err != nil {
		if errors.Is(err, device.ErrScanNotFound) {
			return web.Fail(httpx.NewError(http.StatusNotFound, 1004, "端口不存在"))
		}
		slog.Warn("报价读取扫码端口失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "设备信息暂不可读取，请稍后重试"))
	}
	if scan.Kind != "port" || scan.Port == nil {
		return web.Fail(httpx.NewError(http.StatusNotFound, 1004, "端口不存在"))
	}
	if scan.DeviceStatus != "enabled" {
		return web.Fail(httpx.NewError(http.StatusConflict, 2001, "设备已暂停服务，请选择其他设备"))
	}
	rule, err := pricing.LoadActiveRule(r.Context(), s.db, scan.StationID, scan.DeviceID)
	if err != nil {
		if errors.Is(err, pricing.ErrActiveRuleMissing) {
			return web.Fail(httpx.NewError(http.StatusConflict, 2004, "当前站点暂未发布充电方案"))
		}
		slog.Warn("扫码端口计费方案暂不可读", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "充电方案暂时无法读取"))
	}
	if err := pricing.CheckDeviceAdapter(r.Context(), s.db, scan.StationID, scan.DeviceID); err != nil {
		return web.Fail(httpx.NewError(http.StatusConflict, 2009, err.Error()))
	}
	items, err := rule.Scheme.Offers(rule.ID, scan.StationID, rule.Device)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "充电方案暂时无法读取"))
	}
	policy, err := insurance.ReadEffectivePolicy(r.Context(), s.db, scan.StationID)
	if err != nil {
		slog.Warn("扫码端口读取充电保险策略失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "充电方案暂时无法读取"))
	}
	if !policy.Enabled {
		for i := range items {
			items[i].InsuranceFeeCents = 0
		}
	}
	return httpx.OK(r, map[string]any{
		"station_id":     scan.StationID,
		"port_id":        in.PortID,
		"items":          items,
		"display":        rule.Scheme.Display,
		"stop_when_full": rule.Scheme.Stop.StopWhenFull,
		"insurance":      policy,
	})
}

func mapScanError(err error) error {
	if errors.Is(err, device.ErrScanNotFound) {
		return httpx.NewError(http.StatusNotFound, 1004, "scan code not found")
	}
	slog.Warn("设备扫码未完成", "error", err)
	return httpx.NewError(http.StatusServiceUnavailable, 5001, "device lookup unavailable")
}
