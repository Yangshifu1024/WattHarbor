package adminapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

const (
	deviceFields = `SELECT d.id, d.device_id, d.station_id, d.vendor_id, d.model, d.serial_no,
 CAST(d.status AS CHAR) AS status, d.warranty_until, d.tags_json, d.updated_at, d.charge_mode,
 d.protocol_adapter, s.name AS station_name`
	deviceFrom = ` FROM device_meta d
 LEFT JOIN station s ON s.id = d.station_id AND s.deleted_at IS NULL
 WHERE d.deleted_at IS NULL`
	deviceConflictMsg = "当前记录状态不允许此操作，请刷新后重试"
)

type deviceItem struct {
	ID                    uint64        `json:"id"`
	DeviceID              string        `json:"device_id"`
	StationID             *uint64       `json:"station_id"`
	StationName           *string       `json:"station_name"`
	VendorID              *uint64       `json:"vendor_id"`
	VendorName            *string       `json:"vendor_name"`
	LastHeartbeatAt       *time.Time    `json:"last_heartbeat_at"`
	SignalStrength        *uint8        `json:"signal_strength"`
	SignalAt              *time.Time    `json:"signal_at"`
	Ports                 []device.Port `json:"ports"`
	RuntimeAvailable      bool          `json:"runtime_available"`
	Model                 *string       `json:"model"`
	SerialNo              *string       `json:"serial_no"`
	WarrantyUntil         *time.Time    `json:"warranty_until"`
	Tags                  []string      `json:"tags"`
	Status                string        `json:"status"`
	UpdatedAt             time.Time     `json:"updated_at"`
	ProtocolAdapter       string        `json:"protocol_adapter"`
	ChargeMode            string        `json:"charge_mode"`
	ReportsEnergy         bool          `json:"reports_energy"`
	ReportsSegmentedPower bool          `json:"reports_segmented_power"`
}

type deviceUpdateInput struct {
	Model             *json.RawMessage `json:"model"`
	SerialNo          *json.RawMessage `json:"serial_no"`
	WarrantyUntil     *json.RawMessage `json:"warranty_until"`
	Tags              *json.RawMessage `json:"tags"`
	ExpectedUpdatedAt *json.RawMessage `json:"expected_updated_at"`
}

type deviceStatusInput struct {
	Status *string `json:"status"`
}

func (in deviceUpdateInput) parse() (model, serialNo *string, warranty *time.Time, tags []string, expected time.Time, bad string) {
	if in.Model == nil || in.SerialNo == nil || in.WarrantyUntil == nil || in.Tags == nil || in.ExpectedUpdatedAt == nil {
		return nil, nil, nil, nil, time.Time{}, "请完整提交设备资料和原更新时间"
	}
	model, bad = parseOptionalText(*in.Model)
	if bad != "" {
		return
	}
	serialNo, bad = parseOptionalText(*in.SerialNo)
	if bad != "" {
		return
	}
	warranty, bad = parseOptionalISO8601(*in.WarrantyUntil)
	if bad != "" {
		return
	}
	var rawTags []*string
	if err := json.Unmarshal(*in.Tags, &rawTags); err != nil || rawTags == nil || len(rawTags) > 20 {
		return nil, nil, nil, nil, time.Time{}, "标签必须是数组，最多 20 项"
	}
	seen := make(map[string]struct{}, len(rawTags))
	tags = make([]string, 0, len(rawTags))
	for _, rt := range rawTags {
		val := ""
		if rt != nil {
			val = strings.TrimSpace(*rt)
		}
		if val == "" || utf8.RuneCountInString(val) > 32 {
			return nil, nil, nil, nil, time.Time{}, "标签不能为空、重复或超过 32 个字符"
		}
		if _, dup := seen[val]; dup {
			return nil, nil, nil, nil, time.Time{}, "标签不能为空、重复或超过 32 个字符"
		}
		seen[val] = struct{}{}
		tags = append(tags, val)
	}
	expPtr, expBad := parseOptionalISO8601(*in.ExpectedUpdatedAt)
	if expBad != "" || expPtr == nil {
		return nil, nil, nil, nil, time.Time{}, "请提供设备原更新时间 expected_updated_at"
	}
	return model, serialNo, warranty, tags, *expPtr, ""
}

func parseOptionalText(raw json.RawMessage) (*string, string) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, "型号和序列号必须是文本或 null"
	}
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > 128 {
		return nil, "型号和序列号不能超过 128 个字符"
	}
	if s == "" {
		return nil, ""
	}
	return &s, ""
}

func parseOptionalISO8601(raw json.RawMessage) (*time.Time, string) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, "日期必须是带时区的 ISO 8601 时间或 null"
	}
	parsed, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil, "日期必须是带时区的 ISO 8601 时间或 null"
	}
	utc := dbtime.UTCMillis(parsed)
	if utc.Year() < 1000 || utc.Year() > 9999 {
		return nil, "日期年份必须在 1000 至 9999 之间"
	}
	return &utc, ""
}

func scanDevice(scanner interface {
	Scan(dest ...any) error
}) (deviceItem, error) {
	var d deviceItem
	var stationID, vendorID sql.NullInt64
	var stationName, model, serialNo, tagsRaw sql.NullString
	var warranty sql.NullTime
	var updatedAt time.Time
	if err := scanner.Scan(
		&d.ID, &d.DeviceID, &stationID, &vendorID, &model, &serialNo,
		&d.Status, &warranty, &tagsRaw, &updatedAt, &d.ChargeMode, &d.ProtocolAdapter, &stationName,
	); err != nil {
		return deviceItem{}, err
	}
	if stationID.Valid && stationID.Int64 > 0 {
		v := uint64(stationID.Int64)
		d.StationID = &v
	}
	if vendorID.Valid && vendorID.Int64 > 0 {
		v := uint64(vendorID.Int64)
		d.VendorID = &v
	}
	if stationName.Valid {
		v := stationName.String
		d.StationName = &v
	}
	if model.Valid {
		v := model.String
		d.Model = &v
	}
	if serialNo.Valid {
		v := serialNo.String
		d.SerialNo = &v
	}
	if warranty.Valid {
		t := dbtime.UTCMillis(warranty.Time)
		d.WarrantyUntil = &t
	}
	d.UpdatedAt = dbtime.UTCMillis(updatedAt)
	d.Ports = []device.Port{}
	d.Tags = []string{}
	if tagsRaw.Valid && tagsRaw.String != "" {
		var parsed []*string
		if json.Unmarshal([]byte(tagsRaw.String), &parsed) == nil {
			for _, p := range parsed {
				if p != nil {
					d.Tags = append(d.Tags, *p)
				} else {
					d.Tags = append(d.Tags, "")
				}
			}
		}
	}
	return d, nil
}

func scopeDeviceSQL(ds scope.DataScope) (string, []any) {
	sFrag, sArgs := ds.RestrictStations("d.station_id")
	vFrag, vArgs := ds.RestrictVendors("d.vendor_id")
	return sFrag + vFrag, append(sArgs, vArgs...)
}

func findDevice(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, deviceID string, ds scope.DataScope, lock bool) (deviceItem, error) {
	scFrag, scArgs := scopeDeviceSQL(ds)
	query := deviceFields + deviceFrom + " AND d.live_device_id = ?" + scFrag
	if lock {
		query += " FOR UPDATE OF d"
	}
	args := append([]any{deviceID}, scArgs...)
	return scanDevice(q.QueryRowContext(ctx, query, args...))
}

func (s *Service) enrichDevices(ctx context.Context, items []deviceItem) {
	if len(items) == 0 {
		return
	}
	ids := make([]string, len(items))
	for i := range items {
		ids[i] = items[i].DeviceID
	}
	summaries := device.ReadSummaries(ctx, s.gateway, ids)
	for i := range items {
		caps, err := pricing.ProtocolCapabilitiesForAdapter(items[i].ProtocolAdapter)
		if err == nil {
			items[i].ReportsEnergy = caps.ReportsEnergy
			items[i].ReportsSegmentedPower = caps.ReportsSegmentedPower
		}
		if sum, ok := summaries[items[i].DeviceID]; ok {
			items[i].VendorName = sum.VendorName
			if sum.LastHeartbeatAt != nil {
				t := sum.LastHeartbeatAt.UTC()
				items[i].LastHeartbeatAt = &t
			}
			items[i].SignalStrength = sum.SignalStrength
			if sum.SignalAt != nil {
				t := sum.SignalAt.UTC()
				items[i].SignalAt = &t
			}
			if sum.Ports != nil {
				items[i].Ports = sum.Ports
			}
			items[i].RuntimeAvailable = true
		}
	}
}

func parseSingleStationQuery(rawQuery string) (*uint64, bool) {
	vals := rValuesFromRaw(rawQuery, "station_id")
	if len(vals) == 0 {
		return nil, true
	}
	if len(vals) > 1 {
		return nil, false
	}
	val, ok := parsePositiveUint64Str(vals[0])
	if !ok {
		return nil, false
	}
	return &val, true
}

func rValuesFromRaw(rawQuery, target string) []string {
	if rawQuery == "" {
		return nil
	}
	var out []string
	for _, pair := range strings.Split(rawQuery, "&") {
		if pair == "" {
			continue
		}
		k, v, _ := strings.Cut(pair, "=")
		if k == target {
			out = append(out, v)
		}
	}
	return out
}

func parsePositiveUint64Str(s string) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil || v == 0 || v > 1<<63-1 {
		return 0, false
	}
	return v, true
}

func (s *Service) handleDevicesList(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermDeviceRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	keywordRaw, _ := paging.QueryFirst(raw, "keyword")
	keyword := strings.TrimSpace(keywordRaw)
	if utf8.RuneCountInString(keyword) > 128 ||
		(status != "" && status != "enabled" && status != "disabled" && status != "retired" && status != "fault") {
		return respondBadRequest(r, "关键词过长或状态无效")
	}
	stationID, ok := parseSingleStationQuery(raw)
	if !ok {
		return respondBadRequest(r, "station_id 必须为正整数")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondDeviceError(r, err)
	}
	if stationID != nil && !ds.AllowsStation(*stationID) {
		return respondWithCode(r, http.StatusForbidden, 1003, "该站点不在您的数据范围内")
	}

	scFrag, scArgs := scopeDeviceSQL(ds)
	where := scFrag
	args := slices.Clone(scArgs)
	if stationID != nil {
		where += " AND d.station_id = ?"
		args = append(args, *stationID)
	}
	if status != "" {
		where += " AND d.status = ?"
		args = append(args, status)
	}
	if keyword != "" {
		pat := paging.LikePattern(keyword)
		where += " AND (d.device_id LIKE ? ESCAPE '!' OR d.model LIKE ? ESCAPE '!' OR s.name LIKE ? ESCAPE '!')"
		args = append(args, pat, pat, pat)
	}

	var total int64
	if err := s.db.QueryRowContext(r.Context(), "SELECT COUNT(*)"+deviceFrom+where, args...).Scan(&total); err != nil {
		return respondDeviceError(r, err)
	}
	rows, err := s.db.QueryContext(
		r.Context(),
		deviceFields+deviceFrom+where+" ORDER BY d.id DESC LIMIT ? OFFSET ?",
		append(slices.Clone(args), page.Size, page.Offset())...,
	)
	if err != nil {
		return respondDeviceError(r, err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]deviceItem, 0)
	for rows.Next() {
		item, err := scanDevice(rows)
		if err != nil {
			return respondDeviceError(r, err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return respondDeviceError(r, err)
	}
	s.enrichDevices(r.Context(), items)
	return respondOK(r, map[string]any{
		"items":       items,
		"total":       total,
		"page":        page.Number,
		"page_size":   page.Size,
		"permissions": profile.Permissions,
	})
}

func (s *Service) handleDeviceDetail(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermDeviceRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	deviceID := r.PathValue("id")
	if deviceID == "" {
		return respondBadRequest(r, "设备编号无效")
	}
	if len(deviceID) > 64 {
		return respondBadRequest(r, "设备编号过长")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondDeviceError(r, err)
	}
	row, err := findDevice(r.Context(), s.db, deviceID, ds, false)
	if err != nil {
		return respondDeviceError(r, err)
	}
	items := []deviceItem{row}
	s.enrichDevices(r.Context(), items)
	return respondOK(r, items[0])
}

func (s *Service) handleDeviceUpdate(r *web.Request) *web.Response {
	input, badMsg := decodeStrictJSON[deviceUpdateInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	model, serialNo, warranty, tags, expected, invalidMsg := input.parse()
	if invalidMsg != "" {
		return respondBadRequest(r, invalidMsg)
	}
	return s.saveDeviceMutation(r, false, "", model, serialNo, warranty, tags, expected)
}

func (s *Service) handleDeviceStatus(r *web.Request) *web.Response {
	input, badMsg := decodeStrictJSON[deviceStatusInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	if input.Status == nil || (*input.Status != "enabled" && *input.Status != "disabled") {
		return respondBadRequest(r, "运营状态只允许启用或禁用")
	}
	return s.saveDeviceMutation(r, true, *input.Status, nil, nil, nil, nil, time.Time{})
}

func (s *Service) saveDeviceMutation(
	r *web.Request,
	isStatus bool,
	newStatus string,
	model, serialNo *string,
	warranty *time.Time,
	tags []string,
	expectedUpdatedAt time.Time,
) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermDeviceOperate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	deviceID := r.PathValue("id")
	if deviceID == "" || len(deviceID) > 64 {
		return respondBadRequest(r, "设备编号无效")
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondDeviceError(r, err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermDeviceOperate)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	ds, err := scope.Read(r.Context(), tx, current.ID)
	if err != nil {
		return respondDeviceError(r, err)
	}
	row, err := findDevice(r.Context(), tx, deviceID, ds, true)
	if err != nil {
		return respondDeviceError(r, err)
	}
	dsLocked, err := scope.Lock(r.Context(), tx, current.ID)
	if err != nil {
		return respondDeviceError(r, err)
	}
	if !dsLocked.AllowsDevice(row.StationID, row.VendorID) {
		return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}

	if isStatus {
		if row.Status != "enabled" && row.Status != "disabled" {
			return respondWithCode(r, http.StatusConflict, 2009, deviceConflictMsg)
		}
	} else if !row.UpdatedAt.Equal(expectedUpdatedAt) {
		return respondWithCode(r, http.StatusConflict, 2009, "当前记录状态不允许此操作，请刷新后重试：设备资料已被修改，请刷新后重试")
	}

	before := row
	nextTS := row.UpdatedAt.Add(time.Millisecond)
	if nextTS.Year() > 9999 {
		return respondWithCode(r, http.StatusConflict, 2009, deviceConflictMsg)
	}
	nowTS := dbtime.UTCMillis(time.Now().UTC())
	if nowTS.After(nextTS) {
		nextTS = nowTS
	}
	row.UpdatedAt = nextTS

	var action string
	if isStatus {
		action = "device.status"
		row.Status = newStatus
		if _, err := tx.ExecContext(
			r.Context(),
			"UPDATE device_meta SET status = ?, updated_at = ? WHERE id = ?",
			row.Status, dbtime.FormatMySQLParam(row.UpdatedAt), row.ID,
		); err != nil {
			return respondDeviceError(r, err)
		}
	} else {
		action = "device.update"
		row.Model = model
		row.SerialNo = serialNo
		row.WarrantyUntil = warranty
		row.Tags = tags
		tagsJSON, err := json.Marshal(tags)
		if err != nil {
			return respondDeviceError(r, err)
		}
		var wParam any
		if warranty != nil {
			wParam = dbtime.FormatMySQLParam(*warranty)
		}
		if _, err := tx.ExecContext(
			r.Context(),
			"UPDATE device_meta SET model = ?, serial_no = ?, warranty_until = ?, tags_json = ?, updated_at = ? WHERE id = ?",
			model, serialNo, wParam, string(tagsJSON), dbtime.FormatMySQLParam(row.UpdatedAt), row.ID,
		); err != nil {
			return respondDeviceError(r, err)
		}
	}

	if err := audit.Append(r.Context(), tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}, audit.Change{
		Module:    "device",
		Action:    action,
		TargetID:  row.ID,
		RequestID: requestID(r),
		Before:    before,
		After:     row,
	}); err != nil {
		return respondDeviceError(r, err)
	}
	if err := tx.Commit(); err != nil {
		return respondDeviceError(r, err)
	}

	items := []deviceItem{row}
	if !isStatus {
		s.enrichDevices(r.Context(), items)
	}
	return respondOK(r, items[0])
}

func respondDeviceError(r *web.Request, err error) *web.Response {
	if errors.Is(err, sql.ErrNoRows) {
		return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}
