package adminapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"go.laravel.com/db"
	"go.laravel.com/web"

	"wattharbor/internal/domain/alert"
	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

// ==================== 设备告警 ====================

func (s *Service) handleAlertsList(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	page, filters, badMsg := parseStrictListQuery(r.Request.URL.RawQuery, 20, "status", "severity", "device_id")
	if badMsg != "" {
		return failInvalid(badMsg)
	}
	status := filters["status"]
	if status != "" && status != "active" && status != "acknowledged" && status != "resolved" && status != "auto_resolved" {
		return failInvalid("告警状态无效")
	}
	severity := filters["severity"]
	if severity != "" && severity != "warning" && severity != "critical" && severity != "fatal" {
		return failInvalid("告警严重程度无效")
	}
	deviceID := strings.TrimSpace(filters["device_id"])
	if utf8.RuneCountInString(deviceID) > 64 {
		return failInvalid("设备编号过长")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	items, total, err := alert.ListAdmin(r.Context(), s.db, ds, alert.AdminListRequest{
		Page:     page,
		Status:   status,
		Severity: severity,
		DeviceID: deviceID,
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

func (s *Service) handleAlertAck(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	alertID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		// 锁顺序：管理员档案 → 告警行 → 数据范围 → 设备元数据（共享锁）。
		current, err := identity.LockManagementProfileCtx(txCtx, profile, rbac.PermAlertAck)
		if err != nil {
			return lockedProfileError(err)
		}
		target, err := alert.LockForAckCtx(txCtx, alertID)
		if errors.Is(err, sql.ErrNoRows) {
			return notFoundError()
		}
		if err != nil {
			return storageUnavailableError()
		}
		ds, err := scope.LockCtx(txCtx, current.ID)
		if err != nil {
			return storageUnavailableError()
		}
		if !ds.Unrestricted {
			err := alert.CheckDeviceInScopeCtx(txCtx, target.DeviceID, ds)
			if errors.Is(err, sql.ErrNoRows) {
				return notFoundError()
			}
			if err != nil {
				return storageUnavailableError()
			}
		}

		if target.Status == "active" {
			if err := alert.AcknowledgeCtx(txCtx, current.ID, alertID); err != nil {
				return storageUnavailableError()
			}
			if err := audit.AppendCtx(txCtx, audit.Actor{
				ID:       current.ID,
				Username: current.Username,
				ClientIP: s.clientIP(r),
			}, audit.Change{
				Module:    "alert",
				Action:    "ack",
				TargetID:  alertID,
				RequestID: httpx.RequestID(r),
				Before:    map[string]string{"status": "active"},
				After:     map[string]string{"status": "acknowledged"},
			}); err != nil {
				return storageUnavailableError()
			}
			return nil
		}
		if target.Status != "acknowledged" {
			return httpx.NewError(http.StatusConflict, 2009, deviceConflictMsg)
		}
		return nil
	})
	if err != nil {
		return web.Fail(err)
	}
	return httpx.OK(r, map[string]bool{"acknowledged": true})
}
