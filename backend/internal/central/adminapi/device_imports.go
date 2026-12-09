package adminapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

const (
	importGatewayFailMsg = "网关未确认导入，请核对厂商与设备参数后重试；dc589 最多 20 路"
	dc589MaxPortCount    = 20
)

type deviceImportItem struct {
	ProtocolAdapter       string  `json:"protocol_adapter"`
	DeviceID              string  `json:"device_id"`
	VendorID              uint64  `json:"vendor_id"`
	StationID             uint64  `json:"station_id"`
	PortCount             uint8   `json:"port_count"`
	Model                 *string `json:"model"`
	ChargeMode            string  `json:"charge_mode"`
	ReportsEnergy         bool    `json:"reports_energy"`
	ReportsSegmentedPower bool    `json:"reports_segmented_power"`
}

func (d deviceImportItem) validatePorts() error {
	if d.ProtocolAdapter == "dc589" && d.PortCount > dc589MaxPortCount {
		return &codedAccountErr{status: http.StatusBadRequest, code: 1005, message: "dc589 设备最多支持 20 路端口"}
	}
	return nil
}

type deviceImportInput struct {
	ImportID string             `json:"import_id"`
	Devices  []deviceImportItem `json:"devices"`
}

func validImportUUID(id string) bool {
	if len(id) != 32 && len(id) != 36 {
		return false
	}
	_, err := uuid.Parse(id)
	return err == nil
}

func (in *deviceImportInput) validate() error {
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

type deviceImportJob struct {
	ImportID  string  `json:"import_id"`
	Status    string  `json:"status"`
	LastError *string `json:"last_error"`
	ActorID   uint64  `json:"actor_id"`
	Attempts  uint32  `json:"attempts"`
}

func (s *Service) handleDeviceImportsList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermDeviceImport); err != nil {
		return respondAuthFailure(r, err)
	}
	rows, err := s.db.QueryContext(
		r.Context(),
		"SELECT import_id, CAST(status AS CHAR) AS status, last_error, actor_id, attempts FROM device_import ORDER BY created_at DESC LIMIT 100",
	)
	if err != nil {
		return respondImportError(r, err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]deviceImportJob, 0)
	for rows.Next() {
		var j deviceImportJob
		var lastErr sql.NullString
		if err := rows.Scan(&j.ImportID, &j.Status, &lastErr, &j.ActorID, &j.Attempts); err != nil {
			return respondImportError(r, err)
		}
		if lastErr.Valid {
			v := lastErr.String
			j.LastError = &v
		}
		items = append(items, j)
	}
	if err := rows.Err(); err != nil {
		return respondImportError(r, err)
	}
	return respondOK(r, items)
}

func (s *Service) handleDeviceImportCreate(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermDeviceImport)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	input, badMsg := decodeStrictJSON[deviceImportInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	if err := input.validate(); err != nil {
		return respondImportError(r, err)
	}

	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondImportError(r, err)
	}
	if !importDevicesAllowed(ds, input.Devices) {
		return respondWithCode(r, http.StatusForbidden, 1003, "导入设备的站点或厂商不在您的数据范围内")
	}
	if err := s.fillImportProtocols(r.Context(), requestID(r), input.Devices); err != nil {
		return respondImportError(r, err)
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondImportError(r, err)
	}
	defer func() { _ = tx.Rollback() }()

	rawDevices, err := json.Marshal(input.Devices)
	if err != nil {
		return respondImportError(r, err)
	}
	res, err := tx.ExecContext(
		r.Context(),
		"INSERT INTO device_import (import_id, actor_id, request_json, status) VALUES (?, ?, ?, 'pending') ON DUPLICATE KEY UPDATE import_id = import_id",
		input.ImportID, profile.ID, string(rawDevices),
	)
	if err != nil {
		return respondImportError(r, err)
	}
	affected, _ := res.RowsAffected()
	created := affected == 1

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermDeviceImport)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	dsLocked, err := scope.Lock(r.Context(), tx, current.ID)
	if err != nil {
		return respondImportError(r, err)
	}
	if !importDevicesAllowed(dsLocked, input.Devices) {
		return respondWithCode(r, http.StatusForbidden, 1003, "导入设备的站点或厂商不在您的数据范围内")
	}

	actor := audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}
	if err := acceptImportTx(r.Context(), tx, actor, input, created); err != nil {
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
		return httpx.WebRespond(requestID(r), http.StatusServiceUnavailable, 5003, importGatewayFailMsg, job)
	}
	return respondOK(r, job)
}

func (s *Service) handleDeviceImportRetry(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermDeviceImport)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	importID := r.PathValue("import_id")
	if !validImportUUID(importID) {
		return respondBadRequest(r, "导入编号无效")
	}
	job, err := s.executeDeviceImport(r.Context(), profile, s.clientIP(r), importID)
	if err != nil {
		return respondImportError(r, err)
	}
	if job.Status == "failed" {
		return httpx.WebRespond(requestID(r), http.StatusServiceUnavailable, 5003, importGatewayFailMsg, job)
	}
	return respondOK(r, job)
}

func (s *Service) fillImportProtocols(ctx context.Context, reqID string, items []deviceImportItem) error {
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
		if err := items[i].validatePorts(); err != nil {
			return err
		}
		items[i].ReportsEnergy = entry.caps.ReportsEnergy
		items[i].ReportsSegmentedPower = entry.caps.ReportsSegmentedPower
	}
	return nil
}

func importDevicesAllowed(ds scope.DataScope, items []deviceImportItem) bool {
	for i := range items {
		st, vd := items[i].StationID, items[i].VendorID
		if !ds.AllowsDevice(&st, &vd) {
			return false
		}
	}
	return true
}

func acceptImportTx(ctx context.Context, tx *sql.Tx, actor audit.Actor, input deviceImportInput, created bool) error {
	if !created {
		_, stored, err := lockImportJob(ctx, tx, input.ImportID)
		if err != nil {
			return err
		}
		var owner uint64
		if err := tx.QueryRowContext(ctx, "SELECT actor_id FROM device_import WHERE import_id = ?", input.ImportID).Scan(&owner); err != nil {
			return err
		}
		if owner != actor.ID || !reflect.DeepEqual(stored, input.Devices) {
			return &codedAccountErr{status: http.StatusConflict, code: 2009, message: deviceConflictMsg}
		}
		return nil
	}

	stations := make([]uint64, 0, len(input.Devices))
	seenSt := make(map[uint64]struct{}, len(input.Devices))
	for _, d := range input.Devices {
		if _, ok := seenSt[d.StationID]; !ok {
			seenSt[d.StationID] = struct{}{}
			stations = append(stations, d.StationID)
		}
	}
	sort.Slice(stations, func(i, j int) bool { return stations[i] < stations[j] })
	for _, st := range stations {
		var hit uint64
		if err := tx.QueryRowContext(ctx, "SELECT id FROM station WHERE id = ? AND deleted_at IS NULL AND status = 'active' FOR SHARE", st).Scan(&hit); err != nil {
			return err
		}
	}

	ordered := sortImportDevices(input.Devices)
	for _, d := range ordered {
		if err := claimDeviceIdentity(ctx, tx, d); err != nil {
			return err
		}
	}
	if err := checkStationImportPricing(ctx, tx, input.Devices); err != nil {
		return err
	}
	return audit.Append(ctx, tx, actor, audit.Change{
		Module:    "device_import",
		Action:    "create",
		TargetID:  0,
		RequestID: input.ImportID,
		Before:    nil,
		After:     input,
	})
}

func sortImportDevices(items []deviceImportItem) []deviceImportItem {
	out := make([]deviceImportItem, len(items))
	copy(out, items)
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].DeviceID) < strings.ToLower(out[j].DeviceID)
	})
	return out
}

func lockImportJob(ctx context.Context, tx *sql.Tx, importID string) (deviceImportJob, []deviceImportItem, error) {
	var j deviceImportJob
	var lastErr sql.NullString
	var rawReq string
	if err := tx.QueryRowContext(
		ctx,
		"SELECT import_id, CAST(status AS CHAR) AS status, last_error, actor_id, attempts, request_json FROM device_import WHERE import_id = ? FOR UPDATE",
		importID,
	).Scan(&j.ImportID, &j.Status, &lastErr, &j.ActorID, &j.Attempts, &rawReq); err != nil {
		return deviceImportJob{}, nil, err
	}
	if lastErr.Valid {
		v := lastErr.String
		j.LastError = &v
	}
	var devs []deviceImportItem
	if err := json.Unmarshal([]byte(rawReq), &devs); err != nil {
		return deviceImportJob{}, nil, err
	}
	return j, devs, nil
}

func claimDeviceIdentity(ctx context.Context, tx *sql.Tx, d deviceImportItem) error {
	if err := d.validatePorts(); err != nil {
		return err
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO device_import_identity (device_id, request_json) VALUES (?, ?) ON DUPLICATE KEY UPDATE device_id = device_id",
		d.DeviceID, string(raw),
	); err != nil {
		return err
	}
	var storedRaw string
	if err := tx.QueryRowContext(
		ctx,
		"SELECT request_json FROM device_import_identity WHERE device_id = ? FOR UPDATE",
		d.DeviceID,
	).Scan(&storedRaw); err != nil {
		return err
	}
	var orig deviceImportItem
	if err := json.Unmarshal([]byte(storedRaw), &orig); err != nil {
		return &codedAccountErr{status: http.StatusConflict, code: 2009, message: deviceConflictMsg}
	}
	if orig.validatePorts() != nil {
		orig.PortCount = d.PortCount
		if reflect.DeepEqual(d, orig) {
			if _, err := tx.ExecContext(ctx, "UPDATE device_import_identity SET request_json = ? WHERE device_id = ?", string(raw), d.DeviceID); err != nil {
				return err
			}
		}
	}
	if !reflect.DeepEqual(d, orig) {
		return &codedAccountErr{status: http.StatusConflict, code: 2009, message: deviceConflictMsg}
	}
	return nil
}

func checkStationImportPricing(ctx context.Context, tx *sql.Tx, items []deviceImportItem) error {
	checked := make(map[uint64]struct{}, len(items))
	for _, d := range items {
		if _, ok := checked[d.StationID]; ok {
			continue
		}
		var existing uint64
		err := tx.QueryRowContext(ctx, "SELECT id FROM device_meta WHERE live_device_id = ?", d.DeviceID).Scan(&existing)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		checked[d.StationID] = struct{}{}

		var specRaw string
		err = tx.QueryRowContext(
			ctx,
			"SELECT spec_json FROM pricing_rule WHERE station_id = ? AND device_id IS NULL AND status = 'active' AND deleted_at IS NULL ORDER BY version DESC LIMIT 1",
			d.StationID,
		).Scan(&specRaw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		var rule struct {
			Mode   string          `json:"mode"`
			Scheme *pricing.Scheme `json:"scheme"`
		}
		if json.Unmarshal([]byte(specRaw), &rule) != nil {
			continue
		}
		var reason string
		if rule.Scheme != nil {
			if err := rule.Scheme.ValidateInput(); err != nil {
				reason = err.Error()
			}
		} else if !pricing.KnownMode(rule.Mode) {
			reason = fmt.Sprintf("无法识别的计费方式：%s", rule.Mode)
		}
		if reason != "" {
			return &codedAccountErr{
				status:  http.StatusConflict,
				code:    1009,
				message: fmt.Sprintf("设备 %s 无法执行该站点的计费方式：%s，请检查所选通信协议或站点计费方式", d.DeviceID, reason),
			}
		}
	}
	return nil
}

func (s *Service) executeDeviceImport(ctx context.Context, original *identity.AdminProfile, ip, importID string) (deviceImportJob, error) {
	tx, err := mysql.BeginReadCommitted(ctx, s.db)
	if err != nil {
		return deviceImportJob{}, err
	}
	defer func() { _ = tx.Rollback() }()

	job, devs, err := lockImportJob(ctx, tx, importID)
	if err != nil {
		return deviceImportJob{}, err
	}
	current, err := identity.LockManagementProfile(ctx, tx, original, rbac.PermDeviceImport)
	if err != nil {
		return deviceImportJob{}, err
	}
	ds, err := scope.Lock(ctx, tx, current.ID)
	if err != nil {
		return deviceImportJob{}, err
	}
	if !importDevicesAllowed(ds, devs) {
		return deviceImportJob{}, &codedAccountErr{status: http.StatusForbidden, code: 1003, message: "导入设备的站点或厂商不在您的数据范围内"}
	}
	if job.Status == "completed" {
		return job, nil
	}

	ordered := sortImportDevices(devs)
	for _, d := range ordered {
		if err := claimDeviceIdentity(ctx, tx, d); err != nil {
			return deviceImportJob{}, err
		}
	}
	actor := audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: ip,
	}
	if provisionGatewayDevices(ctx, s.gateway, ordered) == nil {
		if err := completeImportTx(ctx, tx, actor, job, ordered); err != nil {
			return deviceImportJob{}, err
		}
		job.Status = "completed"
		job.LastError = nil
	} else {
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE device_import SET status = 'failed', last_error = ?, attempts = attempts + 1 WHERE import_id = ?",
			importGatewayFailMsg, job.ImportID,
		); err != nil {
			return deviceImportJob{}, err
		}
		job.Status = "failed"
		msg := importGatewayFailMsg
		job.LastError = &msg
	}
	if err := tx.Commit(); err != nil {
		return deviceImportJob{}, err
	}
	return job, nil
}

func provisionGatewayDevices(ctx context.Context, gw *serviceclient.Client, items []deviceImportItem) error {
	if gw == nil {
		return errors.New("Gateway 未配置")
	}
	type reqEntry struct {
		DeviceID  string  `json:"device_id"`
		StationID uint64  `json:"station_id"`
		VendorID  uint64  `json:"vendor_id"`
		PortCount uint8   `json:"port_count"`
		Model     *string `json:"model"`
	}
	batch := make([]reqEntry, len(items))
	for i, d := range items {
		batch[i] = reqEntry{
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

func completeImportTx(ctx context.Context, tx *sql.Tx, actor audit.Actor, job deviceImportJob, ordered []deviceImportItem) error {
	for _, d := range ordered {
		var vendorID, stationID sql.NullInt64
		err := tx.QueryRowContext(
			ctx,
			"SELECT vendor_id, station_id FROM device_meta WHERE device_id = ? ORDER BY deleted_at IS NOT NULL, id LIMIT 1 FOR UPDATE",
			d.DeviceID,
		).Scan(&vendorID, &stationID)
		if err == nil {
			if !vendorID.Valid || uint64(vendorID.Int64) != d.VendorID || !stationID.Valid || uint64(stationID.Int64) != d.StationID {
				return &codedAccountErr{status: http.StatusConflict, code: 2009, message: deviceConflictMsg}
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			"INSERT INTO device_meta (device_id, vendor_id, station_id, model, protocol_adapter, charge_mode) VALUES (?, ?, ?, ?, ?, COALESCE(NULLIF(?, ''), DEFAULT(charge_mode)))",
			d.DeviceID, d.VendorID, d.StationID, d.Model, d.ProtocolAdapter, d.ChargeMode,
		); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE device_import SET status = 'completed', last_error = NULL, attempts = attempts + 1, retryable = 0 WHERE import_id = ?",
		job.ImportID,
	); err != nil {
		return err
	}
	return audit.Append(ctx, tx, actor, audit.Change{
		Module:    "device_import",
		Action:    "complete",
		TargetID:  0,
		RequestID: job.ImportID,
		Before:    nil,
		After:     map[string]any{"import_id": job.ImportID, "count": len(ordered)},
	})
}

func respondImportError(r *web.Request, err error) *web.Response {
	var coded *codedAccountErr
	if errors.As(err, &coded) {
		return respondWithCode(r, coded.status, coded.code, coded.message)
	}
	var remote *gatewayRemoteError
	if errors.As(err, &remote) {
		return remote.respond(r)
	}
	if errors.Is(err, identity.ErrCredentials) || errors.Is(err, identity.ErrPermission) || errors.Is(err, identity.ErrLocked) {
		return respondAuthFailure(r, err)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}
