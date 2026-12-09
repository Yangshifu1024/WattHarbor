package adminapi

import (
	"context"

	"go.laravel.com/db"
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
	page, filters, badMsg := parseStrictListQuery(r.Request.URL.RawQuery, 20, "status", "scope")
	if badMsg != "" {
		return failInvalid(badMsg)
	}
	status := filters["status"]
	if status != "" && status != "draft" && status != "published" && status != "expired" {
		return failInvalid("公告状态无效")
	}
	annScope := filters["scope"]
	if annScope != "" && annScope != "global" && annScope != "station" && annScope != "city" {
		return failInvalid("公告范围无效")
	}
	items, total, err := announcement.ListAdmin(r.Context(), s.db, announcement.AdminListRequest{
		Page:   page,
		Status: status,
		Scope:  annScope,
	})
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleAnnouncementCreate(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	input, err := httpx.ValidateStrict[announcement.PublishRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	start, err := input.Validate()
	if err != nil {
		return failInvalid(err.Error())
	}
	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	var id uint64
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, rbac.PermAnnouncementCreate)
		if err != nil {
			return lockedProfileError(err)
		}
		insertedID, err := input.InsertCtx(txCtx, current.ID, start)
		if err != nil {
			return storageUnavailableError()
		}
		if err := audit.AppendCtx(txCtx, audit.Actor{
			ID:       current.ID,
			Username: current.Username,
			ClientIP: s.clientIP(r),
		}, audit.Change{
			Module:    "announcement",
			Action:    "create",
			TargetID:  insertedID,
			RequestID: httpx.RequestID(r),
			Before:    nil,
			After:     input.AuditSnapshot(current.ID),
		}); err != nil {
			return storageUnavailableError()
		}
		id = insertedID
		return nil
	})
	if err != nil {
		return web.Fail(err)
	}
	return httpx.OK(r, map[string]any{"id": id, "status": "published"})
}
