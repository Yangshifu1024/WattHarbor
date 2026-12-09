package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"wattharbor/internal/protocol/dc589"
)

// ErrProvisionConflict 表示设备已以不同参数登记/存在，或厂商未启用、端口数超出适配器上限。
var ErrProvisionConflict = errors.New("provision conflict")

// ProvisionDeviceRequest 是一台待开通设备的参数；其 JSON 形态原样冻结到 device_provision.request_json，
// 用于幂等比对，字段与标签不可随意修改。Model 为 nil 表示未提供型号。
type ProvisionDeviceRequest struct {
	DeviceID  string  `json:"device_id"`
	VendorID  uint64  `json:"vendor_id"`
	StationID uint64  `json:"station_id"`
	PortCount uint8   `json:"port_count"`
	Model     *string `json:"model"`
}

// Valid 校验设备号为 8–32 位字母数字/下划线/连字符、各主键与端口数非零、型号不超过 128 个字符。
func (d ProvisionDeviceRequest) Valid() bool {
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
	if d.Model != nil && len([]rune(*d.Model)) > 128 {
		return false
	}
	return true
}

func (d ProvisionDeviceRequest) equal(o ProvisionDeviceRequest) bool {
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

// ProvisionDevices 在单个事务内逐台开通设备（登记请求、创建设备及全部端口），任一失败整体回滚。
// 参数冲突返回 ErrProvisionConflict，厂商不存在返回包装的 sql.ErrNoRows，其余为数据库错误。
func ProvisionDevices(ctx context.Context, db *sql.DB, devices []ProvisionDeviceRequest) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启批量开通事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, dev := range devices {
		if err := provisionOneDevice(ctx, tx, dev); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交批量开通事务: %w", err)
	}
	return nil
}

func provisionOneDevice(ctx context.Context, tx *sql.Tx, dev ProvisionDeviceRequest) error {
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
		return ErrProvisionConflict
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
	var original ProvisionDeviceRequest
	if err := json.Unmarshal([]byte(registeredRaw), &original); err != nil || !original.equal(dev) {
		return ErrProvisionConflict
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
			return ErrProvisionConflict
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
