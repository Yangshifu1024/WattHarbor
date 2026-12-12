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

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/station"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

type stationRequest struct {
	Code             *string  `json:"code"`
	Name             *string  `json:"name"`
	Address          *string  `json:"address"`
	Longitude        *float64 `json:"longitude"`
	Latitude         *float64 `json:"latitude"`
	Status           *string  `json:"status"`
	InsuranceEnabled *bool    `json:"insurance_enabled"`
	ContactPhone     *string  `json:"contact_phone"`
}

func (in stationRequest) validate(id uint64) (station.AdminEntity, string) {
	if in.Code != nil {
		return station.AdminEntity{}, "编码已移除：站点统一使用主键 ID，请勿提交 code 字段"
	}
	const invalid = "站点参数无效：请检查名称、经纬度和状态"
	if in.Name == nil || in.Longitude == nil || in.Latitude == nil || in.Status == nil {
		return station.AdminEntity{}, invalid
	}
	lon, lat := *in.Longitude, *in.Latitude
	if lon < -180.0 || lon > 180.0 || lat < -90.0 || lat > 90.0 {
		return station.AdminEntity{}, invalid
	}
	name := strings.TrimSpace(*in.Name)
	status := *in.Status
	if name == "" || utf8.RuneCountInString(name) > 128 || !validStationStatus(status) {
		return station.AdminEntity{}, invalid
	}
	if in.Address != nil && utf8.RuneCountInString(*in.Address) > 255 {
		return station.AdminEntity{}, invalid
	}
	if in.ContactPhone != nil && utf8.RuneCountInString(*in.ContactPhone) > 32 {
		return station.AdminEntity{}, invalid
	}
	insuranceEnabled := true
	if in.InsuranceEnabled != nil {
		insuranceEnabled = *in.InsuranceEnabled
	}
	return station.AdminEntity{
		ID:               id,
		Name:             name,
		Address:          in.Address,
		Longitude:        lon,
		Latitude:         lat,
		Status:           status,
		InsuranceEnabled: insuranceEnabled,
		ContactPhone:     in.ContactPhone,
	}, ""
}

func validStationStatus(s string) bool {
	return s == "active" || s == "disabled" || s == "construction"
}

func (s *Service) handleStationsList(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return failInvalid(err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	keywordRaw, _ := paging.QueryFirst(raw, "keyword")
	keyword := strings.TrimSpace(keywordRaw)
	if utf8.RuneCountInString(keyword) > 128 || (status != "" && !validStationStatus(status)) {
		return failInvalid("关键词过长或状态无效")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondStationError(r, err)
	}

	items, total, err := station.ListAdmin(r.Context(), s.db, station.AdminListRequest{
		Scope:   ds,
		Status:  status,
		Keyword: keyword,
		Limit:   page.Size,
		Offset:  page.Offset(),
	})
	if err != nil {
		return respondStationError(r, err)
	}
	return httpx.OK(r, map[string]any{
		"items":       items,
		"total":       total,
		"page":        page.Number,
		"page_size":   page.Size,
		"permissions": profile.Permissions,
	})
}

func (s *Service) handleStationDetail(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	stationID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondStationError(r, err)
	}
	item, err := station.FindScopedAdmin(r.Context(), s.db, stationID, ds)
	if err != nil {
		return respondStationError(r, err)
	}
	return httpx.OK(r, item)
}

func (s *Service) handleStationCreate(r *web.Request) *web.Response {
	return s.saveStation(r, false)
}

func (s *Service) handleStationUpdate(r *web.Request) *web.Response {
	return s.saveStation(r, true)
}

func (s *Service) saveStation(r *web.Request, isUpdate bool) *web.Response {
	perm := rbac.PermStationCreate
	if isUpdate {
		perm = rbac.PermStationUpdate
	}
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	var stationID uint64
	if isUpdate {
		var ok bool
		stationID, ok = httpx.PathPositiveUint64(r, "id")
		if !ok {
			return failInvalid("ID 必须为正整数")
		}
	}
	input, err := httpx.ValidateStrict[stationRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	item, invalidMsg := input.validate(stationID)
	if invalidMsg != "" {
		return failInvalid(invalidMsg)
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondStationError(r, err)
	}
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, perm)
		if err != nil {
			return lockedProfileError(err)
		}

		var before any
		if isUpdate {
			ds, err := scope.LockCtx(txCtx, current.ID)
			if err != nil {
				return err
			}
			if !ds.AllowsStation(stationID) {
				return sql.ErrNoRows
			}
			if len(ds.VendorIDs()) != 0 {
				// 厂商账号只可查看符合设备归属的站点，范围外主键与不存在一致。
				if _, err := station.FindScopedAdmin(txCtx, s.db, stationID, ds); err != nil {
					return err
				}
				return httpx.NewError(http.StatusForbidden, 1003, "厂商范围不能修改站点公共资料")
			}
			prev, err := station.FindAdminCtx(txCtx, stationID, true)
			if err != nil {
				return err
			}
			before = prev
			if input.InsuranceEnabled == nil {
				item.InsuranceEnabled = prev.InsuranceEnabled
			}
		}

		action := "update"
		if !isUpdate {
			ds, err := scope.LockCtx(txCtx, current.ID)
			if err != nil {
				return err
			}
			if !ds.Unrestricted {
				return httpx.NewError(http.StatusForbidden, 1003, "创建新站点需要全局数据范围")
			}
			action = "create"
			id, err := station.InsertAdminCtx(txCtx, item)
			if err != nil {
				return err
			}
			item.ID = id
		} else {
			if err := station.UpdateAdminCtx(txCtx, item); err != nil {
				return err
			}
		}

		return audit.AppendCtx(txCtx, audit.Actor{
			ID:       current.ID,
			Username: current.Username,
			ClientIP: s.clientIP(r),
		}, audit.Change{
			Module:    "station",
			Action:    action,
			TargetID:  item.ID,
			RequestID: httpx.RequestID(r),
			Before:    before,
			After:     item,
		})
	})
	if err != nil {
		return respondStationError(r, err)
	}
	return httpx.OK(r, item)
}

func respondStationError(_ *web.Request, err error) *web.Response {
	var apiErr *httpx.APIError
	if errors.As(err, &apiErr) {
		return web.Fail(apiErr)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return web.Fail(notFoundError())
	}
	return web.Fail(storageUnavailableError())
}

func respondLockedProfileError(_ *web.Request, err error) *web.Response {
	return web.Fail(lockedProfileError(err))
}
