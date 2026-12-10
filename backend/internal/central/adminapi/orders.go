package adminapi

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
)

func (s *Service) handleOrdersList(r *web.Request) *web.Response {
	profile, _, authErr := s.currentAuth(r)
	if authErr != nil {
		return respondAuthFailure(r, authErr)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return failInvalid(err.Error())
	}
	filters, badMsg := parseAdminOrderFilters(raw)
	if badMsg != "" {
		return failInvalid(badMsg)
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondAdminOrderStorageErr(r, err)
	}
	items, total, err := charging.ListAdminOrders(r.Context(), s.db, s.gateway, page, filters, ds)
	if err != nil {
		slog.Warn("后台订单查询未完成", "error", err)
		return web.Fail(storageUnavailableError())
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func parseAdminOrderFilters(raw string) (charging.AdminOrderFilters, string) {
	var f charging.AdminOrderFilters
	kw, _ := paging.QueryFirst(raw, "keyword")
	if utf8.RuneCountInString(strings.TrimSpace(kw)) > 128 {
		return f, "关键词过长"
	}
	f.BusinessStatus, _ = paging.QueryFirst(raw, "business_status")
	f.PaymentStatus, _ = paging.QueryFirst(raw, "payment_status")
	f.StartSource, _ = paging.QueryFirst(raw, "start_source")

	switch f.BusinessStatus {
	case "", "pending_start", "charging", "completed", "failed", "cancelled":
	default:
		return f, "业务状态、支付状态或启动来源无效"
	}
	switch f.PaymentStatus {
	case "", "pending", "paid", "refunded", "partial_refunded":
	default:
		return f, "业务状态、支付状态或启动来源无效"
	}
	switch f.StartSource {
	case "", "payment", "balance", "card":
	default:
		return f, "业务状态、支付状态或启动来源无效"
	}

	f.OrderNo, _ = paging.QueryFirst(raw, "order_no")
	f.DeviceID, _ = paging.QueryFirst(raw, "device_id")
	if len(f.OrderNo) > 64 || len(f.DeviceID) > 64 {
		return f, "订单号或设备号过长"
	}
	if st, ok := paging.QueryFirst(raw, "station_id"); ok && st != "" {
		for i := 0; i < len(st); i++ {
			if st[i] < '0' || st[i] > '9' {
				return f, "站点 ID 无效"
			}
		}
		v, err := strconv.ParseUint(st, 10, 64)
		if err != nil || v == 0 {
			return f, "站点 ID 无效"
		}
		f.StationID = &v
	}

	fromStr, _ := paging.QueryFirst(raw, "started_from")
	toStr, _ := paging.QueryFirst(raw, "started_to")
	fromAt, err := dbtime.ParseOptionalRFC3339(fromStr)
	if err != nil {
		return f, "时间格式须为 ISO 8601"
	}
	toAt, err := dbtime.ParseOptionalRFC3339(toStr)
	if err != nil {
		return f, "时间格式须为 ISO 8601"
	}
	if fromAt != nil && toAt != nil && fromAt.After(*toAt) {
		return f, "开始时间不能晚于结束时间"
	}
	f.StartedFrom = fromAt
	f.StartedTo = toAt
	return f, ""
}

func (s *Service) handleOrderDetail(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	orderID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	var applicant *uint64
	if profile.Permits(string(rbac.PermOrderRefundCreate)) {
		id := profile.ID
		applicant = &id
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondAdminOrderStorageErr(r, err)
	}
	item, err := charging.GetAdminOrderDetail(r.Context(), s.db, s.gateway, orderID, applicant, ds)
	if err != nil {
		return respondAdminOrderStorageErr(r, err)
	}
	return httpx.OK(r, item)
}

func (s *Service) handleOrderTimeline(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	orderID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondAdminOrderStorageErr(r, err)
	}
	events, err := charging.GetAdminOrderTimeline(r.Context(), s.db, orderID, ds)
	if err != nil {
		return respondAdminOrderStorageErr(r, err)
	}
	return httpx.OK(r, map[string]any{
		"order_id": orderID,
		"timeline": events,
	})
}

func (s *Service) handleOrderProcess(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	orderID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	afterID, limit, badMsg := parseAdminProcessQuery(r.Request.URL.RawQuery)
	if badMsg != "" {
		return failInvalid(badMsg)
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondAdminOrderStorageErr(r, err)
	}
	proc, err := charging.GetAdminOrderProcess(r.Context(), s.db, s.gateway, orderID, afterID, limit, ds)
	if errors.Is(err, sql.ErrNoRows) {
		return web.Fail(notFoundError())
	}
	if err != nil {
		slog.Warn("读取 Gateway 订单过程失败", "error", err)
		return failAPI(http.StatusServiceUnavailable, 5003, "充电过程暂时无法读取，请稍后重试")
	}
	return httpx.OK(r, proc)
}

func parseAdminProcessQuery(raw string) (uint64, uint16, string) {
	const numericMsg = "过程游标必须非负，limit 为 1–2000"
	var after uint64
	var limit uint16 = 1000
	for _, name := range []string{"after_id", "limit"} {
		vals := paging.QueryAll(raw, name)
		if len(vals) == 0 {
			continue
		}
		if len(vals) > 1 || vals[0] == "" {
			return 0, 0, "过程游标或分页参数无效"
		}
		val := vals[0]
		for i := 0; i < len(val); i++ {
			if val[i] < '0' || val[i] > '9' {
				return 0, 0, numericMsg
			}
		}
		num, err := strconv.ParseUint(val, 10, 64)
		if err != nil {
			return 0, 0, numericMsg
		}
		if name == "after_id" {
			after = num
		} else {
			if num < 1 || num > 2000 {
				return 0, 0, numericMsg
			}
			limit = uint16(num)
		}
	}
	return after, limit, ""
}

func respondAdminOrderStorageErr(_ *web.Request, err error) *web.Response {
	if errors.Is(err, sql.ErrNoRows) {
		return web.Fail(notFoundError())
	}
	slog.Warn("后台订单查询未完成", "error", err)
	return web.Fail(storageUnavailableError())
}
