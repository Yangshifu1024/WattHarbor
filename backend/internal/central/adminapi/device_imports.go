package adminapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

const importGatewayFailMsg = "网关未确认导入，请核对厂商与设备参数后重试；dc589 最多 20 路"

func validImportUUID(id string) bool {
	if len(id) != 32 && len(id) != 36 {
		return false
	}
	_, err := uuid.Parse(id)
	return err == nil
}

// validateImportRequest 校验导入批次参数：UUID 编号、1–100 台设备、设备编号唯一且字符合法、计费方式可识别。
func validateImportRequest(in *device.ImportRequest) error {
	if !validImportUUID(in.ImportID) || len(in.Devices) < 1 || len(in.Devices) > 100 {
		return &codedAccountErr{status: http.StatusBadRequest, code: 1005, message: "导入编号无效或设备数不在 1–100 范围"}
	}
	seen := make(map[string]struct{}, len(in.Devices))
	for _, d := range in.Devices {
		if len(d.DeviceID) < 8 || len(d.DeviceID) > 32 || !validDeviceIDChars(d.DeviceID) ||
			d.PortCount == 0 || d.VendorID == 0 || d.StationID == 0 {
			return &codedAccountErr{status: http.StatusBadRequest, code: 1005, message: "设备编号、端口数、厂商或站点无效/重复"}
		}
		lower := strings.ToLower(d.DeviceID)
		if _, dup := seen[lower]; dup {
			return &codedAccountErr{status: http.StatusBadRequest, code: 1005, message: "设备编号、端口数、厂商或站点无效/重复"}
		}
		seen[lower] = struct{}{}
		if d.Model != nil && utf8.RuneCountInString(*d.Model) > 128 {
			return &codedAccountErr{status: http.StatusBadRequest, code: 1005, message: "设备编号、端口数、厂商或站点无效/重复"}
		}
		cm := strings.TrimSpace(d.ChargeMode)
		if cm != "" && !pricing.KnownMode(cm) {
			return &codedAccountErr{
				status:  http.StatusBadRequest,
				code:    1005,
				message: fmt.Sprintf("设备 %s 的计费方式无效", d.DeviceID),
			}
		}
	}
	return nil
}

func validDeviceIDChars(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-') {
			return false
		}
	}
	return true
}

func (s *Service) handleDeviceImportsList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermDeviceImport); err != nil {
		return respondAuthFailure(r, err)
	}
	page, filters, badMsg := parseStrictListQuery(r.Request.URL.RawQuery, 20, "status")
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	status := filters["status"]
	if status != "" && status != "pending" && status != "completed" && status != "failed" {
		return httpx.Invalid(r, "导入批次状态无效")
	}
	items, total, err := device.ListImports(r.Context(), s.db, page, status)
	if err != nil {
		return respondImportError(r, err)
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleDeviceImportCreate(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermDeviceImport)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	input, badMsg := decodeStrictJSON[device.ImportRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	if err := validateImportRequest(&input); err != nil {
		return respondImportError(r, err)
	}

	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondImportError(r, err)
	}
	if !importDevicesAllowed(ds, input.Devices) {
		return httpx.Error(r, http.StatusForbidden, 1003, "导入设备的站点或厂商不在您的数据范围内")
	}
	if err := s.fillImportProtocols(r.Context(), httpx.RequestID(r), input.Devices); err != nil {
		return respondImportError(r, err)
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondImportError(r, err)
	}
	defer func() { _ = tx.Rollback() }()

	created, err := device.InsertImport(r.Context(), tx, input.ImportID, profile.ID, input.Devices)
	if err != nil {
		return respondImportError(r, err)
	}

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermDeviceImport)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	dsLocked, err := scope.Lock(r.Context(), tx, current.ID)
	if err != nil {
		return respondImportError(r, err)
	}
	if !importDevicesAllowed(dsLocked, input.Devices) {
		return httpx.Error(r, http.StatusForbidden, 1003, "导入设备的站点或厂商不在您的数据范围内")
	}

	actor := audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}
	if err := device.AcceptImport(r.Context(), tx, actor, input, created, importPricingReason); err != nil {
		return respondImportError(r, err)
	}
	if err := tx.Commit(); err != nil {
		return respondImportError(r, err)
	}

	job, err := s.executeDeviceImport(r.Context(), profile, s.clientIP(r), input.ImportID)
	if err != nil {
		return respondImportError(r, err)
	}
	if job.Status == "failed" {
		return httpx.WebRespond(httpx.RequestID(r), http.StatusServiceUnavailable, 5003, importGatewayFailMsg, job)
	}
	return httpx.OK(r, job)
}

func (s *Service) handleDeviceImportRetry(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermDeviceImport)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	importID := r.PathValue("import_id")
	if !validImportUUID(importID) {
		return httpx.Invalid(r, "导入编号无效")
	}
	job, err := s.executeDeviceImport(r.Context(), profile, s.clientIP(r), importID)
	if err != nil {
		return respondImportError(r, err)
	}
	if job.Status == "failed" {
		return httpx.WebRespond(httpx.RequestID(r), http.StatusServiceUnavailable, 5003, importGatewayFailMsg, job)
	}
	return httpx.OK(r, job)
}

func (s *Service) fillImportProtocols(ctx context.Context, reqID string, items []device.ImportDeviceRequest) error {
	if s.gateway == nil {
		return &gatewayRemoteError{unavailable: true}
	}
	cache := make(map[uint64]struct {
		adapter string
		caps    pricing.ProtocolCapabilities
	})
	for i := range items {
		vid := items[i].VendorID
		entry, ok := cache[vid]
		if !ok {
			v, remoteErr := getGatewayVendor(ctx, s.gateway, reqID, vid)
			if remoteErr != nil {
				return remoteErr
			}
			if v.Status != "enabled" || v.Protocol != "tcp" {
				return &codedAccountErr{status: http.StatusBadRequest, code: 1005, message: "请选择已启用且支持的通信协议厂商"}
			}
			caps, err := pricing.ProtocolCapabilitiesForAdapter(v.AdapterClass)
			if err != nil {
				return &codedAccountErr{status: http.StatusBadRequest, code: 1005, message: err.Error()}
			}
			entry = struct {
				adapter string
				caps    pricing.ProtocolCapabilities
			}{adapter: v.AdapterClass, caps: caps}
			cache[vid] = entry
		}
		items[i].ProtocolAdapter = entry.adapter
		if err := items[i].ValidatePorts(); err != nil {
			return err
		}
		items[i].ReportsEnergy = entry.caps.ReportsEnergy
		items[i].ReportsSegmentedPower = entry.caps.ReportsSegmentedPower
	}
	return nil
}

func importDevicesAllowed(ds scope.DataScope, items []device.ImportDeviceRequest) bool {
	for i := range items {
		st, vd := items[i].StationID, items[i].VendorID
		if !ds.AllowsDevice(&st, &vd) {
			return false
		}
	}
	return true
}

// importPricingReason 判定站点生效计费规则 spec_json 能否由导入设备执行，返回不兼容原因；
// 无法解析时返回空串（跳过校验），与受理前的历史行为一致。
func importPricingReason(specRaw string) string {
	var rule struct {
		Mode   string          `json:"mode"`
		Scheme *pricing.Scheme `json:"scheme"`
	}
	if json.Unmarshal([]byte(specRaw), &rule) != nil {
		return ""
	}
	var reason string
	if rule.Scheme != nil {
		if err := rule.Scheme.ValidateInput(); err != nil {
			reason = err.Error()
		}
	} else if !pricing.KnownMode(rule.Mode) {
		reason = fmt.Sprintf("无法识别的计费方式：%s", rule.Mode)
	}
	return reason
}

func (s *Service) executeDeviceImport(ctx context.Context, original *identity.AdminProfile, ip, importID string) (device.ImportJobEntity, error) {
	tx, err := mysql.BeginReadCommitted(ctx, s.db)
	if err != nil {
		return device.ImportJobEntity{}, err
	}
	defer func() { _ = tx.Rollback() }()

	job, devs, err := device.LockImportJob(ctx, tx, importID)
	if err != nil {
		return device.ImportJobEntity{}, err
	}
	current, err := identity.LockManagementProfile(ctx, tx, original, rbac.PermDeviceImport)
	if err != nil {
		return device.ImportJobEntity{}, err
	}
	ds, err := scope.Lock(ctx, tx, current.ID)
	if err != nil {
		return device.ImportJobEntity{}, err
	}
	if !importDevicesAllowed(ds, devs) {
		return device.ImportJobEntity{}, &codedAccountErr{status: http.StatusForbidden, code: 1003, message: "导入设备的站点或厂商不在您的数据范围内"}
	}
	if job.Status == "completed" {
		return job, nil
	}

	ordered := device.SortImportDevices(devs)
	for _, d := range ordered {
		if err := device.ClaimIdentity(ctx, tx, d); err != nil {
			return device.ImportJobEntity{}, err
		}
	}
	actor := audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: ip,
	}
	if provisionGatewayDevices(ctx, s.gateway, ordered) == nil {
		if err := device.CompleteImport(ctx, tx, actor, job, ordered); err != nil {
			return device.ImportJobEntity{}, err
		}
		job.Status = "completed"
		job.LastError = nil
	} else {
		if err := device.MarkImportFailed(ctx, tx, job.ImportID, importGatewayFailMsg); err != nil {
			return device.ImportJobEntity{}, err
		}
		job.Status = "failed"
		msg := importGatewayFailMsg
		job.LastError = &msg
	}
	if err := tx.Commit(); err != nil {
		return device.ImportJobEntity{}, err
	}
	return job, nil
}

func provisionGatewayDevices(ctx context.Context, gw *serviceclient.Client, items []device.ImportDeviceRequest) error {
	if gw == nil {
		return errors.New("Gateway 未配置")
	}
	type provisionDeviceRequest struct {
		DeviceID  string  `json:"device_id"`
		StationID uint64  `json:"station_id"`
		VendorID  uint64  `json:"vendor_id"`
		PortCount uint8   `json:"port_count"`
		Model     *string `json:"model"`
	}
	batch := make([]provisionDeviceRequest, len(items))
	for i, d := range items {
		batch[i] = provisionDeviceRequest{
			DeviceID:  d.DeviceID,
			StationID: d.StationID,
			VendorID:  d.VendorID,
			PortCount: d.PortCount,
			Model:     d.Model,
		}
	}
	type provisionReply struct {
		Provisioned int `json:"provisioned"`
	}
	reply, err := serviceclient.DoJSON[provisionReply](
		ctx, gw, http.MethodPost,
		[]string{"api", "v1", "internal", "devices", "provision"},
		nil, map[string]any{"devices": batch},
	)
	if err != nil || reply.Provisioned != len(items) {
		return errors.New("Gateway 未确认完整批次")
	}
	return nil
}

func respondImportError(r *web.Request, err error) *web.Response {
	var coded *codedAccountErr
	if errors.As(err, &coded) {
		return httpx.Error(r, coded.status, coded.code, coded.message)
	}
	var importErr *device.ImportError
	if errors.As(err, &importErr) {
		switch importErr.Kind {
		case device.ImportInvalid:
			return httpx.Error(r, http.StatusBadRequest, 1005, importErr.Message)
		case device.ImportPricingConflict:
			return httpx.Error(r, http.StatusConflict, 1009, importErr.Message)
		default:
			return httpx.Error(r, http.StatusConflict, 2009, importErr.Message)
		}
	}
	var remote *gatewayRemoteError
	if errors.As(err, &remote) {
		return remote.respond(r)
	}
	if errors.Is(err, identity.ErrCredentials) || errors.Is(err, identity.ErrPermission) || errors.Is(err, identity.ErrLocked) {
		return respondAuthFailure(r, err)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}
