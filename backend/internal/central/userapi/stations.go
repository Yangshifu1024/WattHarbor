package userapi

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"

	"go.laravel.com/web"

	"wattharbor/internal/domain/station"
)

func (s *Service) handleStationsNearby(r *web.Request) *web.Response {
	if s.db == nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "站点暂时无法读取")
	}
	raw := r.Request.URL.RawQuery
	reply, err := station.ListNearby(r.Context(), s.db, s.gateway, raw)
	if err != nil {
		var coordErr station.ErrInvalidCoordinates
		if errors.As(err, &coordErr) {
			return respondBadRequest(r, coordErr.Message)
		}
		slog.Warn("公开站点查询未完成", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "站点暂时无法读取")
	}
	return respondOK(r, reply)
}

func (s *Service) handleStationDetail(r *web.Request) *web.Response {
	stationID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "站点 ID 无效")
	}
	if s.db == nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "站点暂时无法读取")
	}
	detail, err := station.GetDetail(r.Context(), s.db, s.gateway, stationID)
	if errors.Is(err, sql.ErrNoRows) {
		return respondWithCode(r, http.StatusNotFound, 1004, "站点不存在")
	}
	if err != nil {
		slog.Warn("公开站点详情查询未完成", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, err.Error())
	}
	return respondOK(r, detail)
}
