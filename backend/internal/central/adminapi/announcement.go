package adminapi

import (
	"net/http"

	"go.laravel.com/web"

	"wattharbor/internal/domain/announcement"
	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

// ==================== 公告 ====================

func (s *Service) handleAnnouncementsList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermAnnouncementRead); err != nil {
		return respondAuthFailure(r, err)
	}
	items, err := announcement.ListAdmin(r.Context(), s.db)
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return httpx.OK(r, map[string]any{"items": items})
}

func (s *Service) handleAnnouncementCreate(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermAnnouncementCreate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	input, badMsg := decodeStrictJSON[announcement.PublishRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	start, err := input.Validate()
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermAnnouncementCreate)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	id, err := input.Insert(r.Context(), tx, current.ID, start)
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err := audit.Append(r.Context(), tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}, audit.Change{
		Module:    "announcement",
		Action:    "create",
		TargetID:  id,
		RequestID: httpx.RequestID(r),
		Before:    nil,
		After:     input.AuditSnapshot(current.ID),
	}); err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err := tx.Commit(); err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return httpx.OK(r, map[string]any{"id": id, "status": "published"})
}
