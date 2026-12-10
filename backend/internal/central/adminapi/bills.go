package adminapi

import (
	"strconv"
	"strings"

	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

func (s *Service) handleBillsList(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	page, filters, bad := parseStrictListQuery(r.Request.URL.RawQuery, 20, "station_id", "number", "issued_from", "issued_to")
	if bad != "" {
		return failInvalid(bad)
	}
	var station *uint64
	if raw := filters["station_id"]; raw != "" {
		id, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || id == 0 {
			return failInvalid("站点编号须为正整数")
		}
		station = &id
	}
	number := strings.TrimSpace(filters["number"])
	from, fromErr := dbtime.ParseOptionalRFC3339(filters["issued_from"])
	to, toErr := dbtime.ParseOptionalRFC3339(filters["issued_to"])
	if len(number) > 64 || fromErr != nil || toErr != nil ||
		(from != nil && to != nil && !to.After(*from)) {
		return failInvalid("请提供有效的账单号或签发时间范围")
	}
	ctx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	ds, err := scope.ReadCtx(ctx, profile.ID)
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	items, total, err := charging.ListAdminBills(ctx, s.db, charging.AdminBillRequest{
		Page: page, StationID: station, Number: number, From: from, To: to, DataScope: ds,
	})
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	if err := audit.AppendCtx(ctx, audit.Actor{ID: profile.ID, Username: profile.Username, ClientIP: s.clientIP(r)}, audit.Change{
		Module: "billing", Action: "list_bills", RequestID: httpx.RequestID(r),
		After: map[string]any{
			"page": page.Number, "page_size": page.Size, "station_id": station, "returned": len(items),
			"number": number, "issued_from": filters["issued_from"], "issued_to": filters["issued_to"],
		},
	}); err != nil {
		return web.Fail(storageUnavailableError())
	}
	return httpx.OK(r, map[string]any{"items": items, "total": total, "page": page.Number, "page_size": page.Size})
}
