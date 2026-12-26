package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	mysqldriver "github.com/go-sql-driver/mysql"

	"wattharbor/internal/protocol/dc589"
)

const (
	// ConfigSyncUnconfigured 表示设备尚未下发过期望参数配置。
	ConfigSyncUnconfigured = "unconfigured"
	// ConfigSyncPending 表示存在待同步到设备的期望参数配置。
	ConfigSyncPending = "pending"
	// ConfigSyncSynced 表示期望参数配置已成功同步至设备。
	ConfigSyncSynced = "synced"
	// ConfigSyncFailed 表示设备明确拒绝了部分参数，需人工调整后重试。
	ConfigSyncFailed = "failed"

	defaultIdleHeartbeatSecs     uint16 = 60
	defaultChargingHeartbeatSecs uint16 = 15
	minIdleHeartbeatSecs         uint16 = 10
	maxIdleHeartbeatSecs         uint16 = 300
	minChargingHeartbeatSecs     uint16 = 5
	maxChargingHeartbeatSecs     uint16 = 60
)

// DesiredDeviceConfig 为 device_config_state.desired_config_json 的持久化结构。
type DesiredDeviceConfig struct {
	Local                    dc589.LocalConfigSpec `json:"local"`
	RemovePowerDeciWatts     uint16                `json:"remove_power_deciwatts"`
	IdleHeartbeatSeconds     uint16                `json:"idle_heartbeat_seconds"`
	ChargingHeartbeatSeconds uint16                `json:"charging_heartbeat_seconds"`
}

// DeviceConfigStateEntity 表示 Gateway 视角读取的设备参数同步状态实体。
type DeviceConfigStateEntity struct {
	DeviceID                     string
	ProtocolAdapter              string
	DesiredVersion               uint64
	Desired                      *DesiredDeviceConfig
	ReportedLocal                *dc589.LocalConfigSpec
	ReportedRemovePowerDeciwatts *uint16
	ReportedAt                   *time.Time
	SyncStatus                   string
	LocalSyncStatus              string
	RemovePowerSyncStatus        string
	HeartbeatSyncStatus          string
	SyncedVersion                uint64
	LastErrorCode                *uint8
	LastErrorMsg                 *string
	LastSyncedAt                 *time.Time
}

// ConfigSyncUpdateRequest 描述一次参数同步回执按 desired_version 条件写回的字段。
type ConfigSyncUpdateRequest struct {
	LocalSyncStatus       string
	RemovePowerSyncStatus string
	HeartbeatSyncStatus   string
	SyncStatus            string
	SyncedVersion         uint64
	LastErrorCode         *uint8
	LastErrorMsg          *string
	LastSyncedAt          *time.Time
}

// ReadDeviceConfigState 读取指定设备的期望配置、实机快照与同步状态；不存在时返回 (zero, false, nil)。
func ReadDeviceConfigState(ctx context.Context, db *sql.DB, deviceID string) (DeviceConfigStateEntity, bool, error) {
	if db == nil {
		return DeviceConfigStateEntity{}, false, nil
	}
	var (
		out               DeviceConfigStateEntity
		desiredRaw        sql.NullString
		reportedLocalRaw  sql.NullString
		reportedRemovePow sql.NullInt64
		reportedAt        sql.NullTime
		errCode           sql.NullInt64
		errMsg            sql.NullString
		lastSyncedAt      sql.NullTime
	)
	err := db.QueryRowContext(
		ctx,
		`SELECT device_id, protocol_adapter, desired_version, desired_config_json,
		        reported_local_json, reported_remove_power_deciwatts, reported_at,
		        CAST(sync_status AS CHAR), CAST(local_sync_status AS CHAR),
		        CAST(remove_power_sync_status AS CHAR), CAST(heartbeat_sync_status AS CHAR),
		        synced_version, last_error_code, last_error_msg, last_synced_at
		 FROM device_config_state
		 WHERE device_id = ?`,
		deviceID,
	).Scan(
		&out.DeviceID, &out.ProtocolAdapter, &out.DesiredVersion, &desiredRaw,
		&reportedLocalRaw, &reportedRemovePow, &reportedAt,
		&out.SyncStatus, &out.LocalSyncStatus,
		&out.RemovePowerSyncStatus, &out.HeartbeatSyncStatus,
		&out.SyncedVersion, &errCode, &errMsg, &lastSyncedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return DeviceConfigStateEntity{}, false, nil
	}
	if err != nil {
		return DeviceConfigStateEntity{}, false, fmt.Errorf("读取设备参数状态: %w", err)
	}
	if desiredRaw.Valid && desiredRaw.String != "" && desiredRaw.String != "null" {
		var d DesiredDeviceConfig
		if err := json.Unmarshal([]byte(desiredRaw.String), &d); err != nil {
			return DeviceConfigStateEntity{}, false, fmt.Errorf("解析期望参数配置: %w", err)
		}
		out.Desired = &d
	}
	if reportedLocalRaw.Valid && reportedLocalRaw.String != "" && reportedLocalRaw.String != "null" {
		var l dc589.LocalConfigSpec
		if err := json.Unmarshal([]byte(reportedLocalRaw.String), &l); err != nil {
			return DeviceConfigStateEntity{}, false, fmt.Errorf("解析实机本地参数快照: %w", err)
		}
		out.ReportedLocal = &l
	}
	if reportedRemovePow.Valid && reportedRemovePow.Int64 >= 0 {
		v := uint16(reportedRemovePow.Int64)
		out.ReportedRemovePowerDeciwatts = &v
	}
	if reportedAt.Valid {
		t := reportedAt.Time.UTC()
		out.ReportedAt = &t
	}
	if errCode.Valid && errCode.Int64 >= 0 {
		v := uint8(errCode.Int64)
		out.LastErrorCode = &v
	}
	if errMsg.Valid {
		v := errMsg.String
		out.LastErrorMsg = &v
	}
	if lastSyncedAt.Valid {
		t := lastSyncedAt.Time.UTC()
		out.LastSyncedAt = &t
	}
	return out, true, nil
}

// ReadDeviceHeartbeatConfig 读取设备期望的空闲与充电中心跳周期；缺失或越界时安全回退默认 60s / 15s。
func ReadDeviceHeartbeatConfig(ctx context.Context, db *sql.DB, deviceID string) (uint16, uint16, error) {
	if db == nil {
		return defaultIdleHeartbeatSecs, defaultChargingHeartbeatSecs, nil
	}
	state, ok, err := ReadDeviceConfigState(ctx, db, deviceID)
	if err != nil {
		return defaultIdleHeartbeatSecs, defaultChargingHeartbeatSecs, err
	}
	if !ok || state.Desired == nil {
		return defaultIdleHeartbeatSecs, defaultChargingHeartbeatSecs, nil
	}
	idle := state.Desired.IdleHeartbeatSeconds
	charging := state.Desired.ChargingHeartbeatSeconds
	if idle < minIdleHeartbeatSecs || idle > maxIdleHeartbeatSecs {
		idle = defaultIdleHeartbeatSecs
	}
	if charging < minChargingHeartbeatSecs || charging > maxChargingHeartbeatSecs {
		charging = defaultChargingHeartbeatSecs
	}
	return idle, charging, nil
}

// HasChargingPort 核验指定设备当前是否存在在充端口、实时占用记录、订单占用或进行中启停命令。
func HasChargingPort(ctx context.Context, db *sql.DB, deviceID string) (bool, error) {
	if db == nil {
		return false, nil
	}
	var active int64
	err := db.QueryRowContext(
		ctx,
		`SELECT (
			EXISTS(SELECT 1 FROM device_port WHERE device_id = ? AND deleted_at IS NULL AND (status = 'charging' OR current_order_id IS NOT NULL))
			OR EXISTS(SELECT 1 FROM active_port_charge WHERE device_id = ?)
			OR EXISTS(SELECT 1 FROM charge_command WHERE device_id = ? AND status IN ('pending', 'sent', 'stopping'))
		)`,
		deviceID, deviceID, deviceID,
	).Scan(&active)
	if err != nil {
		return false, fmt.Errorf("检查设备在充状态: %w", err)
	}
	return active != 0, nil
}

// SaveReportedConfig 写入或刷新从实机读取到的 C6 本地参数与 E1 移除检测功率快照，不改写期望配置版本。
func SaveReportedConfig(
	ctx context.Context,
	db *sql.DB,
	deviceID string,
	local *dc589.LocalConfigSpec,
	removePower *uint16,
	reportedAt time.Time,
) error {
	if db == nil {
		return nil
	}
	var localJSON any
	if local != nil {
		raw, err := json.Marshal(local)
		if err != nil {
			return fmt.Errorf("编码实机本地参数快照: %w", err)
		}
		localJSON = string(raw)
	}
	var rpVal any
	if removePower != nil {
		rpVal = *removePower
	}
	ts := mysqlTime(reportedAt)

	res, err := db.ExecContext(
		ctx,
		`UPDATE device_config_state
		 SET reported_local_json = COALESCE(?, reported_local_json),
		     reported_remove_power_deciwatts = COALESCE(?, reported_remove_power_deciwatts),
		     reported_at = ?,
		     updated_at = ?
		 WHERE device_id = ?`,
		localJSON, rpVal, ts, ts, deviceID,
	)
	if err != nil {
		return fmt.Errorf("更新实机参数快照: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected > 0 {
		return nil
	}

	_, err = db.ExecContext(
		ctx,
		`INSERT INTO device_config_state
		 (device_id, protocol_adapter, desired_version, reported_local_json, reported_remove_power_deciwatts,
		  reported_at, sync_status, local_sync_status, remove_power_sync_status, heartbeat_sync_status,
		  synced_version, created_at, updated_at)
		 VALUES (?, 'dc589', 0, ?, ?, ?, 'unconfigured', 'unconfigured', 'unconfigured', 'unconfigured', 0, ?, ?)`,
		deviceID, localJSON, rpVal, ts, ts, ts,
	)
	if err == nil {
		return nil
	}
	if isDuplicateKeyOrConstraint(err) {
		_, err = db.ExecContext(
			ctx,
			`UPDATE device_config_state
			 SET reported_local_json = COALESCE(?, reported_local_json),
			     reported_remove_power_deciwatts = COALESCE(?, reported_remove_power_deciwatts),
			     reported_at = ?,
			     updated_at = ?
			 WHERE device_id = ?`,
			localJSON, rpVal, ts, ts, deviceID,
		)
	}
	if err != nil {
		return fmt.Errorf("写入实机参数快照: %w", err)
	}
	return nil
}

// UpdateConfigSyncOutcome 按 desired_version 条件回写设备参数同步状态，避免旧版本任务覆盖新期望配置。
func UpdateConfigSyncOutcome(
	ctx context.Context,
	db *sql.DB,
	deviceID string,
	desiredVersion uint64,
	req ConfigSyncUpdateRequest,
) (bool, error) {
	if db == nil {
		return false, nil
	}
	now := mysqlTime(time.Now().UTC())
	var syncedAt any
	if req.LastSyncedAt != nil {
		syncedAt = mysqlTime(*req.LastSyncedAt)
	}
	var lastErrMsg any
	if req.LastErrorMsg != nil {
		lastErrMsg = truncateRunes(*req.LastErrorMsg, 255)
	}
	res, err := db.ExecContext(
		ctx,
		`UPDATE device_config_state
		 SET sync_status = ?,
		     local_sync_status = ?,
		     remove_power_sync_status = ?,
		     heartbeat_sync_status = ?,
		     synced_version = ?,
		     last_error_code = ?,
		     last_error_msg = ?,
		     last_synced_at = COALESCE(?, last_synced_at),
		     updated_at = ?
		 WHERE device_id = ? AND desired_version = ?`,
		req.SyncStatus,
		req.LocalSyncStatus,
		req.RemovePowerSyncStatus,
		req.HeartbeatSyncStatus,
		req.SyncedVersion,
		req.LastErrorCode,
		lastErrMsg,
		syncedAt,
		now,
		deviceID,
		desiredVersion,
	)
	if err != nil {
		return false, fmt.Errorf("更新设备参数同步状态: %w", err)
	}
	affected, _ := res.RowsAffected()
	return affected > 0, nil
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for idx := range s {
		if count == maxRunes {
			return s[:idx]
		}
		count++
	}
	return s
}

func isDuplicateKeyOrConstraint(err error) bool {
	var me *mysqldriver.MySQLError
	if errors.As(err, &me) && me.Number == 1062 {
		return true
	}
	return false
}
