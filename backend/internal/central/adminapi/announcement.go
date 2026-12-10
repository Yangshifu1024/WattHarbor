package adminapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/web"

	"wattharbor/internal/domain/announcement"
	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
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
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	ds, err := scope.Read(r, s.db, profile.ID)
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	items, total, err := announcement.ListAdmin(r.Context(), s.db, announcement.AdminListRequest{
		DataScope: ds,
		Page:      page,
		Status:    status,
		Scope:     annScope,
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
	return s.saveAnnouncement(r, "create")
}

func (s *Service) handleAnnouncementUpdate(r *web.Request) *web.Response {
	return s.saveAnnouncement(r, "update")
}

func (s *Service) handleAnnouncementWithdraw(r *web.Request) *web.Response {
	return s.saveAnnouncement(r, "withdraw")
}

func (s *Service) saveAnnouncement(r *web.Request, action string) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	var id uint64
	if action != "create" {
		var ok bool
		id, ok = httpx.PathPositiveUint64(r, "id")
		if !ok {
			return failInvalid("ID 必须为正整数")
		}
	}
	var input *announcement.PublishRequest
	var start time.Time
	if action != "withdraw" {
		body, err := httpx.ValidateStrict[announcement.PublishRequest](r, r.Limits().Body, true)
		if err != nil {
			return web.Fail(err)
		}
		start, err = body.Validate()
		if err != nil {
			return failInvalid(err.Error())
		}
		input = &body
	}
	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	status := "published"
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, rbac.PermAnnouncementCreate)
		if err != nil {
			return lockedProfileError(err)
		}
		ds, err := scope.LockCtx(txCtx, current.ID)
		if err != nil {
			return err
		}
		if input != nil && !input.AllowsPublish(ds) {
			return httpx.NewError(http.StatusForbidden, 1003, "公告目标不在您的数据范围内")
		}
		var before, after any
		creatorID := current.ID
		if action == "create" {
			id, err = input.InsertCtx(txCtx, current.ID, start)
		} else {
			prev, getErr := announcement.LockAdminCtx(txCtx, id, ds)
			if getErr != nil {
				return getErr
			}
			before, status, creatorID = prev, prev.Status, prev.CreatedBy
			if action == "withdraw" {
				if prev.Status == "expired" {
					return nil
				}
				status = "expired"
			}
			err = announcement.UpdateAdminCtx(txCtx, id, input, start)
		}
		if err != nil {
			return err
		}
		after = map[string]any{"status": status, "created_by": creatorID}
		if input != nil {
			snapshot := input.AuditSnapshot(creatorID)
			snapshot["status"] = status
			after = snapshot
		}
		return audit.AppendCtx(txCtx, audit.Actor{
			ID: current.ID, Username: current.Username, ClientIP: s.clientIP(r),
		}, audit.Change{Module: "announcement", Action: action, TargetID: id, RequestID: httpx.RequestID(r),
			Before: before, After: after})
	})
	if err != nil {
		var apiErr *httpx.APIError
		switch {
		case errors.As(err, &apiErr):
			return web.Fail(apiErr)
		case errors.Is(err, sql.ErrNoRows):
			return web.Fail(notFoundError())
		default:
			return web.Fail(storageUnavailableError())
		}
	}
	return httpx.OK(r, map[string]any{"id": id, "status": status})
}
