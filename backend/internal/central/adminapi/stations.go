package adminapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

const stationFields = `SELECT id, name, address, CAST(longitude AS CHAR) AS longitude,
 CAST(latitude AS CHAR) AS latitude, CAST(status AS CHAR) AS status, contact_phone FROM station`

type stationItem struct {
	ID           uint64  `json:"id"`
	Name         string  `json:"name"`
	Address      *string `json:"address"`
	Longitude    float64 `json:"longitude"`
	Latitude     float64 `json:"latitude"`
	Status       string  `json:"status"`
	ContactPhone *string `json:"contact_phone"`
}

type stationInput struct {
	Code         *string  `json:"code"`
	Name         *string  `json:"name"`
	Address      *string  `json:"address"`
	Longitude    *float64 `json:"longitude"`
	Latitude     *float64 `json:"latitude"`
	Status       *string  `json:"status"`
	ContactPhone *string  `json:"contact_phone"`
}

func (in stationInput) validate(id uint64) (stationItem, string) {
	if in.Code != nil {
		return stationItem{}, "编码已移除：站点统一使用主键 ID，请勿提交 code 字段"
	}
	const invalid = "站点参数无效：请检查名称、经纬度和状态"
	if in.Name == nil || in.Longitude == nil || in.Latitude == nil || in.Status == nil {
		return stationItem{}, invalid
	}
	lon, lat := *in.Longitude, *in.Latitude
	if lon < -180.0 || lon > 180.0 || lat < -90.0 || lat > 90.0 {
		return stationItem{}, invalid
	}
	name := strings.TrimSpace(*in.Name)
	status := *in.Status
	if name == "" || utf8.RuneCountInString(name) > 128 || !validStationStatus(status) {
		return stationItem{}, invalid
	}
	if in.Address != nil && utf8.RuneCountInString(*in.Address) > 255 {
		return stationItem{}, invalid
	}
	if in.ContactPhone != nil && utf8.RuneCountInString(*in.ContactPhone) > 32 {
		return stationItem{}, invalid
	}
	return stationItem{
		ID:           id,
		Name:         name,
		Address:      in.Address,
		Longitude:    lon,
		Latitude:     lat,
		Status:       status,
		ContactPhone: in.ContactPhone,
	}, ""
}

func validStationStatus(s string) bool {
	return s == "active" || s == "disabled" || s == "construction"
}

func scanStation(scanner interface {
	Scan(dest ...any) error
}) (stationItem, error) {
	var item stationItem
	var addr, phone sql.NullString
	var lonStr, latStr string
	if err := scanner.Scan(&item.ID, &item.Name, &addr, &lonStr, &latStr, &item.Status, &phone); err != nil {
		return stationItem{}, err
	}
	lon, err := strconv.ParseFloat(lonStr, 64)
	if err != nil {
		return stationItem{}, err
	}
	lat, err := strconv.ParseFloat(latStr, 64)
	if err != nil {
		return stationItem{}, err
	}
	item.Longitude = lon
	item.Latitude = lat
	if addr.Valid {
		v := addr.String
		item.Address = &v
	}
	if phone.Valid {
		v := phone.String
		item.ContactPhone = &v
	}
	return item, nil
}

func findStation(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, id uint64, lock bool) (stationItem, error) {
	query := stationFields + " WHERE id = ? AND deleted_at IS NULL"
	if lock {
		query += " FOR UPDATE"
	}
	return scanStation(q.QueryRowContext(ctx, query, id))
}

func (s *Service) handleStationsList(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermStationRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	keywordRaw, _ := paging.QueryFirst(raw, "keyword")
	keyword := strings.TrimSpace(keywordRaw)
	if utf8.RuneCountInString(keyword) > 128 || (status != "" && !validStationStatus(status)) {
		return httpx.Invalid(r, "关键词过长或状态无效")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondStationError(r, err)
	}

	where := " WHERE deleted_at IS NULL"
	var args []any
	frag, sArgs := ds.RestrictStations("id")
	where += frag
	args = append(args, sArgs...)
	if status != "" {
		where += " AND status = ?"
		args = append(args, status)
	}
	if keyword != "" {
		pat := paging.LikePattern(keyword)
		where += " AND (name LIKE ? ESCAPE '!' OR address LIKE ? ESCAPE '!')"
		args = append(args, pat, pat)
	}

	var total int64
	if err := s.db.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM station"+where, args...).Scan(&total); err != nil {
		return respondStationError(r, err)
	}
	rows, err := s.db.QueryContext(
		r.Context(),
		stationFields+where+" ORDER BY id DESC LIMIT ? OFFSET ?",
		append(slices.Clone(args), page.Size, page.Offset())...,
	)
	if err != nil {
		return respondStationError(r, err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]stationItem, 0)
	for rows.Next() {
		item, err := scanStation(rows)
		if err != nil {
			return respondStationError(r, err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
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
	profile, err := s.requirePermission(r, rbac.PermStationRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	stationID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondStationError(r, err)
	}
	if !ds.AllowsStation(stationID) {
		return httpx.Error(r, http.StatusForbidden, 1003, "该站点不在您的数据范围内")
	}
	item, err := findStation(r.Context(), s.db, stationID, false)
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
	profile, err := s.requirePermission(r, perm)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	var stationID uint64
	if isUpdate {
		var ok bool
		stationID, ok = httpx.PathPositiveUint64(r, "id")
		if !ok {
			return httpx.Invalid(r, "ID 必须为正整数")
		}
	}
	input, badMsg := decodeStrictJSON[stationInput](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	item, invalidMsg := input.validate(stationID)
	if invalidMsg != "" {
		return httpx.Invalid(r, invalidMsg)
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondStationError(r, err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, perm)
	if err != nil {
		return respondLockedProfileError(r, err)
	}

	var before any
	if isUpdate {
		ds, err := scope.Read(r.Context(), tx, current.ID)
		if err != nil {
			return respondStationError(r, err)
		}
		if !ds.AllowsStation(stationID) {
			return httpx.Error(r, http.StatusForbidden, 1003, "该站点不在您的数据范围内")
		}
		prev, err := findStation(r.Context(), tx, stationID, true)
		if err != nil {
			return respondStationError(r, err)
		}
		dsLocked, err := scope.Lock(r.Context(), tx, current.ID)
		if err != nil {
			return respondStationError(r, err)
		}
		if !dsLocked.AllowsStation(stationID) {
			return httpx.Error(r, http.StatusForbidden, 1003, "该站点不在您的数据范围内")
		}
		before = prev
	}

	action := "update"
	if !isUpdate {
		action = "create"
		res, err := tx.ExecContext(
			r.Context(),
			"INSERT INTO station (name, address, longitude, latitude, status, contact_phone) VALUES (?, ?, ?, ?, ?, ?)",
			item.Name, item.Address, item.Longitude, item.Latitude, item.Status, item.ContactPhone,
		)
		if err != nil {
			return respondStationError(r, err)
		}
		lastID, err := res.LastInsertId()
		if err != nil {
			return respondStationError(r, err)
		}
		item.ID = uint64(lastID)
	} else {
		if _, err := tx.ExecContext(
			r.Context(),
			"UPDATE station SET name = ?, address = ?, longitude = ?, latitude = ?, status = ?, contact_phone = ? WHERE id = ?",
			item.Name, item.Address, item.Longitude, item.Latitude, item.Status, item.ContactPhone, stationID,
		); err != nil {
			return respondStationError(r, err)
		}
	}

	if err := audit.Append(r.Context(), tx, audit.Actor{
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
	}); err != nil {
		return respondStationError(r, err)
	}
	if err := tx.Commit(); err != nil {
		return respondStationError(r, err)
	}
	return httpx.OK(r, item)
}

func respondStationError(r *web.Request, err error) *web.Response {
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}

func respondLockedProfileError(r *web.Request, err error) *web.Response {
	if errors.Is(err, identity.ErrCredentials) || errors.Is(err, identity.ErrPermission) || errors.Is(err, identity.ErrLocked) {
		return respondAuthFailure(r, err)
	}
	return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}
