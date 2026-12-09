package userapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"

	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/feedback"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
)

type stopChargeRequest struct {
	OrderNo string `json:"order_no"`
}

// Rules 声明停机请求中的订单号必填与长度约束。
func (req *stopChargeRequest) Rules() validation.Rules {
	return validation.For(req,
		rule.Field(&req.OrderNo,
			rule.Message(rule.Required, "invalid order number"),
			rule.Message(rule.Max(64), "invalid order number"),
		),
	)
}

func queryOrderNumber(rawQuery string) string {
	if v, ok := paging.QueryFirst(rawQuery, "order_id"); ok && strings.TrimSpace(v) != "" {
		return v
	}
	if v, ok := paging.QueryFirst(rawQuery, "order_no"); ok {
		return v
	}
	return ""
}

func (s *Service) handleChargeStop(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	in, err := httpx.Validate[stopChargeRequest](r, 16<<10)
	if err != nil {
		return web.Fail(err)
	}
	if s.gateway == nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "gateway configuration invalid"))
	}
	acc, err := charging.RequestStop(r.Context(), s.gateway, in.OrderNo, userID, "user_app")
	if err != nil {
		switch {
		case errors.Is(err, charging.ErrStopConflict):
			return web.Fail(httpx.NewError(http.StatusConflict, 2000, "order is not stoppable"))
		case errors.Is(err, charging.ErrStopInvalid):
			return web.Fail(httpx.NewError(http.StatusBadGateway, 5003, "invalid gateway response"))
		case errors.Is(err, charging.ErrStopRejected):
			return web.Fail(httpx.NewError(http.StatusBadGateway, 5003, "gateway stop not accepted"))
		default:
			slog.Warn("用户停机无法连接 Gateway", "error", err)
			return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "gateway unavailable"))
		}
	}
	return httpx.OK(r, acc)
}

func (s *Service) handleChargeOngoing(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	if s.db == nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "订单暂时无法读取"))
	}
	sum, err := charging.GetUserOngoing(r.Context(), s.db, userID)
	if err != nil {
		slog.Warn("读取用户订单失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "订单暂时无法读取"))
	}
	if sum == nil {
		return httpx.OK(r, map[string]string{
			"order_no":        "",
			"business_status": "",
			"payment_status":  "",
			"refund_status":   "",
		})
	}
	return httpx.OK(r, sum)
}

func (s *Service) handleChargeHistory(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.Read(raw, 20)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, err.Error()))
	}
	bizRaw, _ := paging.QueryFirst(raw, "business_status")
	bizStatus := strings.TrimSpace(bizRaw)
	payRaw, _ := paging.QueryFirst(raw, "payment_status")
	payStatus := strings.TrimSpace(payRaw)

	switch bizStatus {
	case "", "pending_start", "charging", "completed", "failed", "cancelled":
	default:
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "订单状态无效"))
	}
	switch payStatus {
	case "", "pending", "paid", "refunded", "partial_refunded":
	default:
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "订单状态无效"))
	}
	if s.db == nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "订单暂时无法读取"))
	}

	items, total, err := charging.ListUserHistory(r.Context(), s.db, userID, page, bizStatus, payStatus)
	if err != nil {
		slog.Warn("读取用户历史订单失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "订单暂时无法读取"))
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleChargeDetail(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	if s.db == nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "订单暂时无法读取"))
	}
	view, err := charging.GetUserOrderDetail(r.Context(), s.db, userID, r.PathValue("order_no"))
	if err != nil {
		return web.Fail(mapUserOrderErr(err))
	}
	fb, err := feedback.GetUserOrderFeedback(r.Context(), s.db, userID, view.OrderID)
	if err != nil {
		slog.Warn("读取订单评价状态失败", "order_no", view.OrderNo, "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "订单暂时无法读取"))
	}
	if fb != nil {
		view.FeedbackSubmitted = true
		view.Feedback = &charging.UserFeedbackReply{
			ID:           fb.ID,
			Rating:       fb.Rating,
			Category:     fb.Category,
			Content:      fb.Content,
			Status:       fb.Status,
			ReplyContent: fb.ReplyContent,
			RepliedAt:    fb.RepliedAt,
			CreatedAt:    fb.CreatedAt,
		}
	}
	return httpx.OK(r, view)
}

func (s *Service) handleChargeOngoingCurve(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	if s.db == nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "订单暂时无法读取"))
	}
	raw := r.Request.URL.RawQuery
	window, _ := paging.QueryFirst(raw, "window")
	curve, err := charging.GetUserLiveCurve(r.Context(), s.db, s.gateway, userID, queryOrderNumber(raw), window)
	if err != nil {
		if errors.Is(err, charging.ErrUserOrderInvalid) || errors.Is(err, charging.ErrUserOrderNotFound) {
			return web.Fail(mapUserOrderErr(err))
		}
		if strings.Contains(err.Error(), "window 须为") {
			return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, err.Error()))
		}
		slog.Warn("读取用户实时充电曲线失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "充电曲线暂时无法读取，请稍后重试"))
	}
	return httpx.OK(r, curve)
}

func (s *Service) handleChargeHistoricalCurve(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	if s.db == nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "订单暂时无法读取"))
	}
	raw := r.Request.URL.RawQuery
	gran, _ := paging.QueryFirst(raw, "granularity")
	curve, err := charging.GetUserHistoricalCurve(r.Context(), s.db, s.gateway, userID, r.PathValue("order_no"), gran)
	if err != nil {
		switch {
		case errors.Is(err, charging.ErrUserOrderInvalid), errors.Is(err, charging.ErrUserOrderNotFound):
			return web.Fail(mapUserOrderErr(err))
		case errors.Is(err, charging.ErrUserOrderStateConflict), errors.Is(err, charging.ErrUserOrderSpanInvalid):
			return web.Fail(httpx.NewError(http.StatusConflict, 2009, err.Error()))
		case errors.Is(err, charging.ErrUserCurveTooWide), errors.Is(err, charging.ErrUserCurvePointsExceeded):
			return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, err.Error()))
		case strings.Contains(err.Error(), "granularity 须为"):
			return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, err.Error()))
		default:
			slog.Warn("读取用户历史充电曲线失败", "error", err)
			return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "历史充电曲线暂时无法读取"))
		}
	}
	return httpx.OK(r, curve)
}

func (s *Service) handleChargeOngoingSnapshot(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	if s.db == nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "订单暂时无法读取"))
	}
	snap, err := charging.GetUserOrderSnapshot(r.Context(), s.db, s.gateway, userID, queryOrderNumber(r.Request.URL.RawQuery))
	if err != nil {
		return web.Fail(mapUserOrderErr(err))
	}
	return httpx.OK(r, snap)
}

func mapUserOrderErr(err error) error {
	switch {
	case errors.Is(err, charging.ErrUserOrderInvalid):
		return httpx.NewError(http.StatusBadRequest, 1005, "订单号无效")
	case errors.Is(err, charging.ErrUserOrderNotFound):
		return httpx.NewError(http.StatusNotFound, 1004, "充电订单不存在")
	default:
		slog.Warn("读取用户订单失败", "error", err)
		return httpx.NewError(http.StatusServiceUnavailable, 5003, "订单暂时无法读取")
	}
}
