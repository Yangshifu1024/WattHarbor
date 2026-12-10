package adminapi

import (
	"log/slog"
	"net/http"
	"time"

	"go.laravel.com/web"

	"wattharbor/internal/domain/charging"
	"wattharbor/internal/platform/httpx"
)

func (s *Service) handleDashboardRead(r *web.Request) *web.Response {
	if s.db == nil {
		return failAPI(http.StatusServiceUnavailable, 5003, "仪表盘数据暂不可用")
	}
	ds, denied := s.currentDataScope(r)
	if denied != nil {
		return denied
	}
	metrics, err := charging.GetDashboardMetrics(r.Context(), s.db, time.Now().UTC(), ds)
	if err != nil {
		slog.Warn("经营看板数据暂不可读", "error", err)
		return failAPI(http.StatusServiceUnavailable, 5003, "仪表盘数据暂不可用")
	}
	return httpx.OK(r, metrics)
}
