package userapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/customer"
	"wattharbor/internal/kit/paging"
)

type stopRequestInput struct {
	OrderNo string `json:"order_no"`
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
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondProfileAuthFailure(r, authErr)
	}
	in, ok := decodeJSON[stopRequestInput](r, 16<<10)
	if !ok || utf8.RuneCountInString(in.OrderNo) < 1 || utf8.RuneCountInString(in.OrderNo) > 64 {
		return respondBadRequest(r, "invalid order number")
	}
	if s.gateway == nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "gateway configuration invalid")
	}
	acc, err := charging.RequestStop(r.Context(), s.gateway, in.OrderNo, userID, "user_app")
	if err != nil {
		switch {
		case errors.Is(err, charging.ErrStopConflict):
			return respondWithCode(r, http.StatusConflict, 2000, "order is not stoppable")
		case errors.Is(err, charging.ErrStopInvalid):
			return respondWithCode(r, http.StatusBadGateway, 5003, "invalid gateway response")
		case errors.Is(err, charging.ErrStopRejected):
			return respondWithCode(r, http.StatusBadGateway, 5003, "gateway stop not accepted")
		default:
			slog.Warn("用户停机无法连接 Gateway", "error", err)
			return respondWithCode(r, http.StatusServiceUnavailable, 5001, "gateway unavailable")
		}
	}
	return respondOK(r, acc)
}

func (s *Service) handleChargeOngoing(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	if s.db == nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "订单暂时无法读取")
	}
	sum, err := charging.GetUserOngoing(r.Context(), s.db, userID)
	if err != nil {
		slog.Warn("读取用户订单失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "订单暂时无法读取")
	}
	if sum == nil {
		return respondOK(r, map[string]string{
			"order_no":        "",
			"business_status": "",
			"payment_status":  "",
			"refund_status":   "",
		})
	}
	return respondOK(r, sum)
}

func (s *Service) handleChargeHistory(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.Read(raw, 20)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	bizRaw, _ := paging.QueryFirst(raw, "business_status")
	bizStatus := strings.TrimSpace(bizRaw)
	payRaw, _ := paging.QueryFirst(raw, "payment_status")
	payStatus := strings.TrimSpace(payRaw)

	switch bizStatus {
	case "", "pending_start", "charging", "completed", "failed", "cancelled":
	default:
		return respondBadRequest(r, "订单状态无效")
	}
	switch payStatus {
	case "", "pending", "paid", "refunded", "partial_refunded":
	default:
		return respondBadRequest(r, "订单状态无效")
	}
	if s.db == nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "订单暂时无法读取")
	}

	items, total, err := charging.ListUserHistory(r.Context(), s.db, userID, page, bizStatus, payStatus)
	if err != nil {
		slog.Warn("读取用户历史订单失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "订单暂时无法读取")
	}
	return respondOK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleChargeDetail(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	if s.db == nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "订单暂时无法读取")
	}
	view, err := charging.GetUserOrderDetail(r.Context(), s.db, userID, r.PathValue("order_no"))
	if err != nil {
		return respondUserOrderErr(r, err)
	}
	return respondOK(r, view)
}

func (s *Service) handleChargeOngoingCurve(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	if s.db == nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "订单暂时无法读取")
	}
	raw := r.Request.URL.RawQuery
	window, _ := paging.QueryFirst(raw, "window")
	curve, err := charging.GetUserLiveCurve(r.Context(), s.db, s.gateway, userID, queryOrderNumber(raw), window)
	if err != nil {
		if errors.Is(err, charging.ErrUserOrderInvalid) || errors.Is(err, charging.ErrUserOrderNotFound) {
			return respondUserOrderErr(r, err)
		}
		if strings.Contains(err.Error(), "window 须为") {
			return respondBadRequest(r, err.Error())
		}
		slog.Warn("读取用户实时充电曲线失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "充电曲线暂时无法读取，请稍后重试")
	}
	return respondOK(r, curve)
}

func (s *Service) handleChargeHistoricalCurve(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	if s.db == nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "订单暂时无法读取")
	}
	raw := r.Request.URL.RawQuery
	gran, _ := paging.QueryFirst(raw, "granularity")
	curve, err := charging.GetUserHistoricalCurve(r.Context(), s.db, s.gateway, userID, r.PathValue("order_no"), gran)
	if err != nil {
		switch {
		case errors.Is(err, charging.ErrUserOrderInvalid), errors.Is(err, charging.ErrUserOrderNotFound):
			return respondUserOrderErr(r, err)
		case errors.Is(err, charging.ErrUserOrderStateConflict), errors.Is(err, charging.ErrUserOrderSpanInvalid):
			return respondWithCode(r, http.StatusConflict, 2009, err.Error())
		case errors.Is(err, charging.ErrUserCurveTooWide), errors.Is(err, charging.ErrUserCurvePointsExceeded):
			return respondBadRequest(r, err.Error())
		case strings.Contains(err.Error(), "granularity 须为"):
			return respondBadRequest(r, err.Error())
		default:
			slog.Warn("读取用户历史充电曲线失败", "error", err)
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "历史充电曲线暂时无法读取")
		}
	}
	return respondOK(r, curve)
}

func (s *Service) handleChargeOngoingSnapshot(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	if s.db == nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "订单暂时无法读取")
	}
	snap, err := charging.GetUserOrderSnapshot(r.Context(), s.db, s.gateway, userID, queryOrderNumber(r.Request.URL.RawQuery))
	if err != nil {
		return respondUserOrderErr(r, err)
	}
	return respondOK(r, snap)
}

func respondUserOrderErr(r *web.Request, err error) *web.Response {
	switch {
	case errors.Is(err, charging.ErrUserOrderInvalid):
		return respondBadRequest(r, "订单号无效")
	case errors.Is(err, charging.ErrUserOrderNotFound):
		return respondWithCode(r, http.StatusNotFound, 1004, "充电订单不存在")
	default:
		slog.Warn("读取用户订单失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "订单暂时无法读取")
	}
}
