package adminapi

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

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
	profile, err := s.requirePermission(r, rbac.PermAlertRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	page, filters, badMsg := parseStrictListQuery(r.Request.URL.RawQuery, 20, "status", "severity", "device_id")
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	status := filters["status"]
	if status != "" && status != "active" && status != "acknowledged" && status != "resolved" && status != "auto_resolved" {
		return httpx.Invalid(r, "告警状态无效")
	}
	severity := filters["severity"]
	if severity != "" && severity != "warning" && severity != "critical" && severity != "fatal" {
		return httpx.Invalid(r, "告警严重程度无效")
	}
	deviceID := strings.TrimSpace(filters["device_id"])
	if utf8.RuneCountInString(deviceID) > 64 {
		return httpx.Invalid(r, "设备编号过长")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	items, total, err := alert.ListAdmin(r.Context(), s.db, ds, alert.AdminListRequest{
		Page:     page,
		Status:   status,
		Severity: severity,
		DeviceID: deviceID,
	})
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleAlertAck(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermAlertAck)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	alertID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	defer func() { _ = tx.Rollback() }()

	// 锁顺序：管理员档案 → 告警行 → 数据范围 → 设备元数据（共享锁）。
	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermAlertAck)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	target, err := alert.LockForAck(r.Context(), tx, alertID)
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	ds, err := scope.Lock(r.Context(), tx, current.ID)
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if !ds.Unrestricted {
		err := alert.CheckDeviceInScope(r.Context(), tx, target.DeviceID, ds)
		if errors.Is(err, sql.ErrNoRows) {
			return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
		}
		if err != nil {
			return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
	}

	if target.Status == "active" {
		if err := alert.Acknowledge(r.Context(), tx, current.ID, alertID, target.CreatedMonth); err != nil {
			return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
		if err := audit.Append(r.Context(), tx, audit.Actor{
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
			return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
		if err := tx.Commit(); err != nil {
			return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
	} else if target.Status != "acknowledged" {
		return httpx.Error(r, http.StatusConflict, 2009, deviceConflictMsg)
	}
	return httpx.OK(r, map[string]bool{"acknowledged": true})
}
