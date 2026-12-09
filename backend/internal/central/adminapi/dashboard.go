package adminapi

import (
	"log/slog"
	"net/http"
	"time"

	"go.laravel.com/web"

	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/platform/httpx"
)

func (s *Service) handleDashboardRead(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermDashboardRead); err != nil {
		return respondAuthFailure(r, err)
	}
	if s.db == nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "仪表盘数据暂不可用")
	}
	metrics, err := charging.GetDashboardMetrics(r.Context(), s.db, time.Now().UTC())
	if err != nil {
		slog.Warn("经营看板数据暂不可读", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "仪表盘数据暂不可用")
	}
	return httpx.OK(r, metrics)
}
