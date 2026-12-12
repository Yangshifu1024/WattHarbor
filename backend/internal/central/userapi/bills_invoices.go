package userapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"go.laravel.com/web"

	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/invoice"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
)

// ==================== 用户账单 ====================

func (s *Service) attachBillReadMarks(r *web.Request, userID uint64, ids []uint64, bills []charging.UserBillReply) {
	if len(ids) == 0 {
		return
	}
	readSet, err := charging.UserBillReadSet(r.Context(), s.db, userID, ids)
	if err != nil {
		slog.Warn("用户账单已读标记暂不可读", "error", err)
		return
	}
	for i, bid := range ids {
		if _, ok := readSet[bid]; ok {
			bills[i].Read = true
		}
	}
}

func (s *Service) handleBillsList(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	page, err := paging.Read(r.Request.URL.RawQuery, 20)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, err.Error()))
	}
	total, err := charging.CountUserBills(r.Context(), s.db, userID)
	if err != nil {
		slog.Warn("用户账单暂不可读", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "账单暂时无法读取"))
	}
	ids, items, err := charging.ListUserBills(r.Context(), s.db, userID, page)
	if err != nil {
		slog.Warn("用户账单暂不可读", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "账单暂时无法读取"))
	}
	s.attachBillReadMarks(r, userID, ids, items)
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleBillDetail(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	billID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "账单编号无效"))
	}
	bid, item, err := charging.GetUserBill(r.Context(), s.db, userID, billID)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusNotFound, 1004, "账单不存在"))
	}
	items := []charging.UserBillReply{item}
	s.attachBillReadMarks(r, userID, []uint64{bid}, items)
	return httpx.OK(r, items[0])
}

func (s *Service) handleBillMarkRead(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	billID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "账单编号无效"))
	}
	if err := charging.MarkUserBillRead(r.Context(), s.db, userID, billID); err != nil {
		if errors.Is(err, charging.ErrUserBillNotFound) {
			return web.Fail(httpx.NewError(http.StatusNotFound, 1004, "账单不存在"))
		}
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "账单状态暂时无法保存"))
	}
	return httpx.OK(r, map[string]any{
		"id":   strconv.FormatUint(billID, 10),
		"read": true,
	})
}

// ==================== 用户发票 ====================

func (s *Service) handleInvoicesList(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	page, err := paging.Read(r.Request.URL.RawQuery, 20)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, err.Error()))
	}
	items, total, err := invoice.ListUser(r.Context(), s.db, userID, page)
	if err != nil {
		slog.Warn("用户发票列表查询失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "发票记录暂时无法读取"))
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleInvoiceApply(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	in, err := httpx.Validate[invoice.Application](r, 16<<10)
	if err != nil {
		return web.Fail(err)
	}
	if badMsg := in.Validate(); badMsg != "" {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, badMsg))
	}
	res, err := invoice.ApplyUser(r.Context(), s.db, userID, in)
	if err != nil {
		switch {
		case errors.Is(err, invoice.ErrOrderMissing):
			return web.Fail(httpx.NewError(http.StatusNotFound, 1004, err.Error()))
		case errors.Is(err, invoice.ErrInsuranceRefundPending):
			return web.Fail(httpx.NewError(http.StatusConflict, 2014, err.Error()))
		case errors.Is(err, invoice.ErrOrderUnfinished),
			errors.Is(err, invoice.ErrOrderUnbilled),
			errors.Is(err, invoice.ErrOrderZero),
			errors.Is(err, invoice.ErrDuplicate):
			return web.Fail(httpx.NewError(http.StatusConflict, 2009, err.Error()))
		default:
			slog.Warn("用户发票申请未保存", "error", err)
			return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试"))
		}
	}
	return httpx.OK(r, res)
}
