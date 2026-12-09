package adminapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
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
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

const deviceConflictMsg = "当前记录状态不允许此操作，请刷新后重试"

type deviceUpdateRequest struct {
	Model             *json.RawMessage `json:"model"`
	SerialNo          *json.RawMessage `json:"serial_no"`
	WarrantyUntil     *json.RawMessage `json:"warranty_until"`
	Tags              *json.RawMessage `json:"tags"`
	ExpectedUpdatedAt *json.RawMessage `json:"expected_updated_at"`
}

type deviceStatusRequest struct {
	Status *string `json:"status"`
}

func (in deviceUpdateRequest) parse() (model, serialNo *string, warranty *time.Time, tags []string, expected time.Time, bad string) {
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

func (s *Service) enrichDevices(ctx context.Context, items []device.AdminEntity) {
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
		return httpx.Invalid(r, err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	keywordRaw, _ := paging.QueryFirst(raw, "keyword")
	keyword := strings.TrimSpace(keywordRaw)
	if utf8.RuneCountInString(keyword) > 128 ||
		(status != "" && status != "enabled" && status != "disabled" && status != "retired" && status != "fault") {
		return httpx.Invalid(r, "关键词过长或状态无效")
	}
	stationID, ok := parseSingleStationQuery(raw)
	if !ok {
		return httpx.Invalid(r, "station_id 必须为正整数")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondDeviceError(r, err)
	}
	if stationID != nil && !ds.AllowsStation(*stationID) {
		return httpx.Error(r, http.StatusForbidden, 1003, "该站点不在您的数据范围内")
	}

	items, total, err := device.ListAdmin(r.Context(), s.db, device.AdminListRequest{
		Scope:     ds,
		StationID: stationID,
		Status:    status,
		Keyword:   keyword,
		Limit:     page.Size,
		Offset:    page.Offset(),
	})
	if err != nil {
		return respondDeviceError(r, err)
	}
	s.enrichDevices(r.Context(), items)
	return httpx.OK(r, map[string]any{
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
		return httpx.Invalid(r, "设备编号无效")
	}
	if len(deviceID) > 64 {
		return httpx.Invalid(r, "设备编号过长")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondDeviceError(r, err)
	}
	row, err := device.FindAdmin(r.Context(), s.db, deviceID, ds, false)
	if err != nil {
		return respondDeviceError(r, err)
	}
	items := []device.AdminEntity{row}
	s.enrichDevices(r.Context(), items)
	return httpx.OK(r, items[0])
}

func (s *Service) handleDeviceUpdate(r *web.Request) *web.Response {
	input, badMsg := decodeStrictJSON[deviceUpdateRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	model, serialNo, warranty, tags, expected, invalidMsg := input.parse()
	if invalidMsg != "" {
		return httpx.Invalid(r, invalidMsg)
	}
	return s.saveDeviceMutation(r, false, "", model, serialNo, warranty, tags, expected)
}

func (s *Service) handleDeviceStatus(r *web.Request) *web.Response {
	input, badMsg := decodeStrictJSON[deviceStatusRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	if input.Status == nil || (*input.Status != "enabled" && *input.Status != "disabled") {
		return httpx.Invalid(r, "运营状态只允许启用或禁用")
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
		return httpx.Invalid(r, "设备编号无效")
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
	row, err := device.FindAdmin(r.Context(), tx, deviceID, ds, true)
	if err != nil {
		return respondDeviceError(r, err)
	}
	dsLocked, err := scope.Lock(r.Context(), tx, current.ID)
	if err != nil {
		return respondDeviceError(r, err)
	}
	if !dsLocked.AllowsDevice(row.StationID, row.VendorID) {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}

	if isStatus {
		if row.Status != "enabled" && row.Status != "disabled" {
			return httpx.Error(r, http.StatusConflict, 2009, deviceConflictMsg)
		}
	} else if !row.UpdatedAt.Equal(expectedUpdatedAt) {
		return httpx.Error(r, http.StatusConflict, 2009, "当前记录状态不允许此操作，请刷新后重试：设备资料已被修改，请刷新后重试")
	}

	before := row
	nextTS := row.UpdatedAt.Add(time.Millisecond)
	if nextTS.Year() > 9999 {
		return httpx.Error(r, http.StatusConflict, 2009, deviceConflictMsg)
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
		if err := device.UpdateAdminStatus(r.Context(), tx, row.ID, row.Status, row.UpdatedAt); err != nil {
			return respondDeviceError(r, err)
		}
	} else {
		action = "device.update"
		row.Model = model
		row.SerialNo = serialNo
		row.WarrantyUntil = warranty
		row.Tags = tags
		if err := device.UpdateAdminProfile(r.Context(), tx, row.ID, model, serialNo, warranty, tags, row.UpdatedAt); err != nil {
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
		RequestID: httpx.RequestID(r),
		Before:    before,
		After:     row,
	}); err != nil {
		return respondDeviceError(r, err)
	}
	if err := tx.Commit(); err != nil {
		return respondDeviceError(r, err)
	}

	items := []device.AdminEntity{row}
	if !isStatus {
		s.enrichDevices(r.Context(), items)
	}
	return httpx.OK(r, items[0])
}

func respondDeviceError(r *web.Request, err error) *web.Response {
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}
