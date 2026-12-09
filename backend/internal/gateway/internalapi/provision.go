package internalapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"go.laravel.com/web"

	"wattharbor/internal/protocol/dc589"
)

const provisionMaxBodyBytes = 64 << 10

type provisionDevice struct {
	DeviceID  string  `json:"device_id"`
	VendorID  uint64  `json:"vendor_id"`
	StationID uint64  `json:"station_id"`
	PortCount uint8   `json:"port_count"`
	Model     *string `json:"model"`
}

func (d provisionDevice) valid() bool {
	if len(d.DeviceID) < 8 || len(d.DeviceID) > 32 {
		return false
	}
	for i := 0; i < len(d.DeviceID); i++ {
		c := d.DeviceID[i]
		isAlnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlnum && c != '_' && c != '-' {
			return false
		}
	}
	if d.VendorID == 0 || d.StationID == 0 || d.PortCount == 0 {
		return false
	}
	if d.Model != nil && runeCount(*d.Model) > 128 {
		return false
	}
	return true
}

func (d provisionDevice) equal(o provisionDevice) bool {
	if d.DeviceID != o.DeviceID || d.VendorID != o.VendorID || d.StationID != o.StationID || d.PortCount != o.PortCount {
		return false
	}
	if (d.Model == nil) != (o.Model == nil) {
		return false
	}
	if d.Model != nil && *d.Model != *o.Model {
		return false
	}
	return true
}

var errProvisionConflict = errors.New("provision conflict")

func (h *handler) provisionRequest(r *web.Request) *web.Response {
	var batch struct {
		Devices []provisionDevice `json:"devices"`
	}
	if err := decodeJSONBody(r, provisionMaxBodyBytes, &batch, false); err != nil ||
		len(batch.Devices) < 1 || len(batch.Devices) > 100 {
		return badReqResp(r, "invalid device batch")
	}

	seen := make(map[string]struct{}, len(batch.Devices))
	for _, dev := range batch.Devices {
		lower := strings.ToLower(dev.DeviceID)
		if !dev.valid() {
			return badReqResp(r, "invalid device parameters")
		}
		if _, dup := seen[lower]; dup {
			return badReqResp(r, "invalid device parameters")
		}
		seen[lower] = struct{}{}
	}

	tx, err := h.deps.DB.BeginTx(r.Context(), nil)
	if err != nil {
		slog.Warn("开启批量开通事务失败", "error", err)
		return unavailResp(r, 5003, "设备配置暂时不可用")
	}
	defer func() { _ = tx.Rollback() }()

	for _, dev := range batch.Devices {
		if err := provisionOneDevice(r.Context(), tx, dev); err != nil {
			if errors.Is(err, errProvisionConflict) || errors.Is(err, sql.ErrNoRows) {
				return conflictResp(r, 2009, "设备已存在且参数不同，或厂商无效（dc589 最多 20 路）")
			}
			slog.Warn("设备批量开通失败", "error", err)
			return unavailResp(r, 5003, "设备配置暂时不可用")
		}
	}

	if err := tx.Commit(); err != nil {
		slog.Warn("提交批量开通事务失败", "error", err)
		return unavailResp(r, 5003, "设备配置暂时不可用")
	}
	return okResp(r, map[string]any{"provisioned": len(batch.Devices)})
}

func provisionOneDevice(ctx context.Context, tx *sql.Tx, dev provisionDevice) error {
	var vendorStatus, adapter string
	err := tx.QueryRowContext(
		ctx,
		`SELECT CAST(status AS CHAR), adapter_class FROM vendor WHERE id = ? AND deleted_at IS NULL FOR SHARE`,
		dev.VendorID,
	).Scan(&vendorStatus, &adapter)
	if err != nil {
		return err
	}
	if vendorStatus != "enabled" || (adapter == "dc589" && dev.PortCount > dc589.MaxPortCount) {
		return errProvisionConflict
	}

	reqRaw, err := json.Marshal(dev)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO device_provision (device_id, request_json) VALUES (?, ?) ON DUPLICATE KEY UPDATE device_id = device_id`,
		dev.DeviceID, string(reqRaw),
	); err != nil {
		return err
	}

	var registeredRaw string
	if err := tx.QueryRowContext(
		ctx,
		`SELECT CAST(request_json AS CHAR) FROM device_provision WHERE device_id = ? FOR UPDATE`,
		dev.DeviceID,
	).Scan(&registeredRaw); err != nil {
		return err
	}
	var original provisionDevice
	if err := json.Unmarshal([]byte(registeredRaw), &original); err != nil || !original.equal(dev) {
		return errProvisionConflict
	}

	var exVendor uint64
	var exStation sql.NullInt64
	var exPorts uint8
	err = tx.QueryRowContext(
		ctx,
		`SELECT vendor_id, station_id, port_count FROM device WHERE device_id = ? LIMIT 1`,
		dev.DeviceID,
	).Scan(&exVendor, &exStation, &exPorts)
	if err == nil {
		if exVendor != dev.VendorID || !exStation.Valid || uint64(exStation.Int64) != dev.StationID || exPorts != dev.PortCount {
			return errProvisionConflict
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO device (device_id, vendor_id, station_id, port_count, model, status) VALUES (?, ?, ?, ?, ?, 'enabled')`,
		dev.DeviceID, dev.VendorID, dev.StationID, dev.PortCount, dev.Model,
	); err != nil {
		return err
	}

	placeholders := make([]string, dev.PortCount)
	args := make([]any, 0, int(dev.PortCount)*4)
	for p := uint8(1); p <= dev.PortCount; p++ {
		placeholders[p-1] = "(?, ?, ?, 'idle')"
		args = append(args, dev.DeviceID, p, fmt.Sprintf("%s-%d", dev.DeviceID, p))
	}
	portSQL := fmt.Sprintf("INSERT INTO device_port (device_id, port_no, port_code, status) VALUES %s", strings.Join(placeholders, ", "))
	_, err = tx.ExecContext(ctx, portSQL, args...)
	return err
}
