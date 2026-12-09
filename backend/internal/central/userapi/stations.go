package userapi

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"

	"go.laravel.com/web"

	"wattharbor/internal/domain/station"
	"wattharbor/internal/platform/httpx"
)

func (s *Service) handleStationsNearby(r *web.Request) *web.Response {
	if s.db == nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "站点暂时无法读取"))
	}
	raw := r.Request.URL.RawQuery
	reply, err := station.ListNearby(r.Context(), s.db, s.gateway, raw)
	if err != nil {
		var coordErr station.ErrInvalidCoordinates
		if errors.As(err, &coordErr) {
			return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, coordErr.Message))
		}
		slog.Warn("公开站点查询未完成", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "站点暂时无法读取"))
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleStationDetail(r *web.Request) *web.Response {
	stationID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "站点 ID 无效"))
	}
	if s.db == nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "站点暂时无法读取"))
	}
	detail, err := station.GetDetail(r.Context(), s.db, s.gateway, stationID)
	if errors.Is(err, sql.ErrNoRows) {
		return web.Fail(httpx.NewError(http.StatusNotFound, 1004, "站点不存在"))
	}
	if err != nil {
		slog.Warn("公开站点详情查询未完成", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, err.Error()))
	}
	return httpx.OK(r, detail)
}
