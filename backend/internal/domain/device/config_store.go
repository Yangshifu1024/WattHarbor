package device

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"go.laravel.com/db"

	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/protocol/dc589"
)

type deviceConfigStateEntity struct {
	DeviceID                     string     `db:"device_id"`
	ProtocolAdapter              string     `db:"protocol_adapter"`
	DesiredVersion               uint64     `db:"desired_version"`
	DesiredConfigJSON            *string    `db:"desired_config_json"`
	SourceTemplateID             *uint64    `db:"source_template_id"`
	SourceTemplateName           *string    `db:"source_template_name"`
	ReportedLocalJSON            *string    `db:"reported_local_json"`
	ReportedRemovePowerDeciwatts *uint16    `db:"reported_remove_power_deciwatts"`
	ReportedAt                   *time.Time `db:"reported_at"`
	SyncStatus                   string     `db:"sync_status"`
	LocalSyncStatus              string     `db:"local_sync_status"`
	RemovePowerSyncStatus        string     `db:"remove_power_sync_status"`
	HeartbeatSyncStatus          string     `db:"heartbeat_sync_status"`
	SyncedVersion                uint64     `db:"synced_version"`
	LastErrorCode                *uint8     `db:"last_error_code"`
	LastErrorMsg                 *string    `db:"last_error_msg"`
	LastSyncedAt                 *time.Time `db:"last_synced_at"`
	UpdatedAt                    time.Time  `db:"updated_at"`
}

func (row deviceConfigStateEntity) toEntity() (DeviceConfigStateEntity, error) {
	out := DeviceConfigStateEntity{
		DeviceID:                     row.DeviceID,
		ProtocolAdapter:              row.ProtocolAdapter,
		DesiredVersion:               row.DesiredVersion,
		SourceTemplateID:             row.SourceTemplateID,
		SourceTemplateName:           row.SourceTemplateName,
		ReportedRemovePowerDeciwatts: row.ReportedRemovePowerDeciwatts,
		SyncStatus:                   row.SyncStatus,
		LocalSyncStatus:              row.LocalSyncStatus,
		RemovePowerSyncStatus:        row.RemovePowerSyncStatus,
		HeartbeatSyncStatus:          row.HeartbeatSyncStatus,
		SyncedVersion:                row.SyncedVersion,
		LastErrorCode:                row.LastErrorCode,
		LastErrorMsg:                 row.LastErrorMsg,
	}
	if row.DesiredConfigJSON != nil && *row.DesiredConfigJSON != "" && *row.DesiredConfigJSON != "null" {
		var d DeviceConfigSpec
		if err := json.Unmarshal([]byte(*row.DesiredConfigJSON), &d); err != nil {
			return DeviceConfigStateEntity{}, fmt.Errorf("解析期望参数配置: %w", err)
		}
		out.Desired = &d
	}
	if row.ReportedLocalJSON != nil && *row.ReportedLocalJSON != "" && *row.ReportedLocalJSON != "null" {
		var l dc589.LocalConfigSpec
		if err := json.Unmarshal([]byte(*row.ReportedLocalJSON), &l); err != nil {
			return DeviceConfigStateEntity{}, fmt.Errorf("解析实机参数快照: %w", err)
		}
		out.ReportedLocal = &l
	}
	if row.ReportedAt != nil {
		t := dbtime.UTCMillis(*row.ReportedAt)
		out.ReportedAt = &t
	}
	if row.LastSyncedAt != nil {
		t := dbtime.UTCMillis(*row.LastSyncedAt)
		out.LastSyncedAt = &t
	}
	if !row.UpdatedAt.IsZero() {
		t := dbtime.UTCMillis(row.UpdatedAt)
		out.UpdatedAt = &t
	}
	return out, nil
}

// FindConfigState 读取单台设备的期望配置、实机快照与同步状态；尚未生成状态行时返回 unconfigured 视图。
func FindConfigState(ctx context.Context, sqlDB *sql.DB, deviceID, protocolAdapter string) (DeviceConfigStateEntity, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return DeviceConfigStateEntity{}, err
		}
	}
	return FindConfigStateCtx(ctx, deviceID, protocolAdapter, false)
}

// FindConfigStateCtx 在当前数据库上下文读取单台设备参数状态；lock 为 true 时加行锁。
func FindConfigStateCtx(ctx context.Context, deviceID, protocolAdapter string, lock bool) (DeviceConfigStateEntity, error) {
	query := `SELECT device_id, protocol_adapter, desired_version, desired_config_json,
		source_template_id, source_template_name, reported_local_json,
		reported_remove_power_deciwatts, reported_at,
		CAST(sync_status AS CHAR) AS sync_status,
		CAST(local_sync_status AS CHAR) AS local_sync_status,
		CAST(remove_power_sync_status AS CHAR) AS remove_power_sync_status,
		CAST(heartbeat_sync_status AS CHAR) AS heartbeat_sync_status,
		synced_version, last_error_code, last_error_msg, last_synced_at, updated_at
		FROM device_config_state WHERE device_id = ?`
	if lock && db.From(ctx).Dialect() != db.SQLite {
		query += " FOR UPDATE"
	}
	row, err := db.SelectOne[deviceConfigStateEntity](ctx, query, deviceID)
	if errors.Is(err, sql.ErrNoRows) {
		return DeviceConfigStateEntity{
			DeviceID:              deviceID,
			ProtocolAdapter:       protocolAdapter,
			DesiredVersion:        0,
			SyncStatus:            "unconfigured",
			LocalSyncStatus:       "unconfigured",
			RemovePowerSyncStatus: "unconfigured",
			HeartbeatSyncStatus:   "unconfigured",
			SyncedVersion:         0,
		}, nil
	}
	if err != nil {
		return DeviceConfigStateEntity{}, err
	}
	return row.toEntity()
}

// HasActiveCharging 核验指定设备当前是否存在在充端口、未结束启停命令或进行中订单。
func HasActiveCharging(ctx context.Context, sqlDB *sql.DB, deviceID string) (bool, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return false, err
		}
	}
	return HasActiveChargingCtx(ctx, deviceID)
}

// HasActiveChargingCtx 核验指定设备是否存在在充端口、实时端口占用或进行中启停命令。
func HasActiveChargingCtx(ctx context.Context, deviceID string) (bool, error) {
	active, err := db.SelectOne[int64](
		ctx,
		`SELECT (
			EXISTS(SELECT 1 FROM device_port WHERE device_id = ? AND deleted_at IS NULL AND (status = 'charging' OR current_order_id IS NOT NULL))
			OR EXISTS(SELECT 1 FROM active_port_charge WHERE device_id = ?)
			OR EXISTS(SELECT 1 FROM charge_command WHERE device_id = ? AND status IN ('pending', 'sent', 'stopping'))
		)`,
		deviceID, deviceID, deviceID,
	)
	if err != nil {
		return false, err
	}
	return active != 0, nil
}

// SaveDesiredConfigCtx 事务内校验 expectedVersion 后保存期望配置并重置各子项同步状态为 pending。
func SaveDesiredConfigCtx(
	ctx context.Context,
	actorID uint64,
	deviceID string,
	protocolAdapter string,
	spec DeviceConfigSpec,
	expectedVersion uint64,
	sourceTemplateID *uint64,
	sourceTemplateName *string,
) (before, after DeviceConfigStateEntity, err error) {
	before, err = FindConfigStateCtx(ctx, deviceID, protocolAdapter, true)
	if err != nil {
		return DeviceConfigStateEntity{}, DeviceConfigStateEntity{}, err
	}
	if before.DesiredVersion != expectedVersion {
		return DeviceConfigStateEntity{}, DeviceConfigStateEntity{}, ErrConfigVersionConflict
	}
	return upsertDesiredConfigRowCtx(ctx, actorID, deviceID, protocolAdapter, before, spec, sourceTemplateID, sourceTemplateName)
}

func upsertDesiredConfigRowCtx(
	ctx context.Context,
	actorID uint64,
	deviceID string,
	protocolAdapter string,
	before DeviceConfigStateEntity,
	spec DeviceConfigSpec,
	sourceTemplateID *uint64,
	sourceTemplateName *string,
) (DeviceConfigStateEntity, DeviceConfigStateEntity, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return DeviceConfigStateEntity{}, DeviceConfigStateEntity{}, fmt.Errorf("编码期望参数 JSON: %w", err)
	}
	now := dbtime.UTCMillis(time.Now().UTC())
	nextVer := before.DesiredVersion + 1
	updateExisting := func(expectedVer uint64) error {
		res, uerr := db.Exec(
			ctx,
			`UPDATE device_config_state
			 SET protocol_adapter = ?,
			     desired_version = ?,
			     desired_config_json = ?,
			     source_template_id = ?,
			     source_template_name = ?,
			     sync_status = 'pending',
			     local_sync_status = 'pending',
			     remove_power_sync_status = 'pending',
			     heartbeat_sync_status = 'pending',
			     last_error_code = NULL,
			     last_error_msg = NULL,
			     updated_by = ?,
			     updated_at = ?
			 WHERE device_id = ? AND desired_version = ?`,
			protocolAdapter, nextVer, string(raw), sourceTemplateID, sourceTemplateName, actorID, now, deviceID, expectedVer,
		)
		if uerr != nil {
			return uerr
		}
		if aff, _ := res.RowsAffected(); aff == 0 {
			return ErrConfigVersionConflict
		}
		return nil
	}

	if before.DesiredVersion == 0 && before.UpdatedAt == nil {
		if _, err := db.Exec(
			ctx,
			`INSERT INTO device_config_state
			 (device_id, protocol_adapter, desired_version, desired_config_json, source_template_id, source_template_name,
			  sync_status, local_sync_status, remove_power_sync_status, heartbeat_sync_status,
			  synced_version, updated_by, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, 'pending', 'pending', 'pending', 'pending', 0, ?, ?, ?)`,
			deviceID, protocolAdapter, nextVer, string(raw), sourceTemplateID, sourceTemplateName, actorID, now, now,
		); err != nil {
			if !isTemplateDupErr(err) {
				return DeviceConfigStateEntity{}, DeviceConfigStateEntity{}, err
			}
			// 并发窗口内可能被 Gateway SaveReportedConfig 抢先插入 desired_version=0 快照行；回锁后核对版本并按条件更新以保留实机快照。
			cur, ferr := FindConfigStateCtx(ctx, deviceID, protocolAdapter, true)
			if ferr != nil {
				return DeviceConfigStateEntity{}, DeviceConfigStateEntity{}, ferr
			}
			if cur.DesiredVersion != before.DesiredVersion {
				return DeviceConfigStateEntity{}, DeviceConfigStateEntity{}, ErrConfigVersionConflict
			}
			if uerr := updateExisting(before.DesiredVersion); uerr != nil {
				return DeviceConfigStateEntity{}, DeviceConfigStateEntity{}, uerr
			}
		}
	} else if err := updateExisting(before.DesiredVersion); err != nil {
		return DeviceConfigStateEntity{}, DeviceConfigStateEntity{}, err
	}
	after, err := FindConfigStateCtx(ctx, deviceID, protocolAdapter, false)
	if err != nil {
		return DeviceConfigStateEntity{}, DeviceConfigStateEntity{}, err
	}
	return before, after, nil
}

// ResetConfigSyncPendingCtx 在不改写期望配置内容的前提下将待同步/失败状态重置为 pending 以便重试下发。
func ResetConfigSyncPendingCtx(ctx context.Context, actorID uint64, deviceID, protocolAdapter string) (DeviceConfigStateEntity, error) {
	before, err := FindConfigStateCtx(ctx, deviceID, protocolAdapter, true)
	if err != nil {
		return DeviceConfigStateEntity{}, err
	}
	if before.Desired == nil || before.SyncStatus == "unconfigured" {
		return DeviceConfigStateEntity{}, ErrInvalidConfig
	}
	now := dbtime.UTCMillis(time.Now().UTC())
	if _, err := db.Exec(
		ctx,
		`UPDATE device_config_state
		 SET sync_status = 'pending',
		     local_sync_status = 'pending',
		     remove_power_sync_status = 'pending',
		     heartbeat_sync_status = 'pending',
		     last_error_code = NULL,
		     last_error_msg = NULL,
		     updated_by = ?,
		     updated_at = ?
		 WHERE device_id = ?`,
		actorID, now, deviceID,
	); err != nil {
		return DeviceConfigStateEntity{}, err
	}
	return FindConfigStateCtx(ctx, deviceID, protocolAdapter, false)
}

type configTemplateDBEntity struct {
	ID              uint64    `db:"id"`
	Name            string    `db:"name"`
	ProtocolAdapter string    `db:"protocol_adapter"`
	Description     *string   `db:"description"`
	ConfigJSON      string    `db:"config_json"`
	CreatedBy       uint64    `db:"created_by"`
	UpdatedBy       uint64    `db:"updated_by"`
	CreatedAt       time.Time `db:"created_at"`
	UpdatedAt       time.Time `db:"updated_at"`
}

func (r configTemplateDBEntity) toEntity() (ConfigTemplateEntity, error) {
	var spec DeviceConfigSpec
	if err := json.Unmarshal([]byte(r.ConfigJSON), &spec); err != nil {
		return ConfigTemplateEntity{}, fmt.Errorf("解析参数模板 JSON: %w", err)
	}
	return ConfigTemplateEntity{
		ID:              r.ID,
		Name:            r.Name,
		ProtocolAdapter: r.ProtocolAdapter,
		Description:     r.Description,
		Config:          spec,
		CreatedBy:       r.CreatedBy,
		UpdatedBy:       r.UpdatedBy,
		CreatedAt:       dbtime.UTCMillis(r.CreatedAt),
		UpdatedAt:       dbtime.UTCMillis(r.UpdatedAt),
	}, nil
}

// ListConfigTemplates 分页查询未删除的设备参数模板。
func ListConfigTemplates(ctx context.Context, sqlDB *sql.DB, page paging.Page, keyword string) ([]ConfigTemplateEntity, int64, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	where := "deleted_at IS NULL"
	var args []any
	if kw := strings.TrimSpace(keyword); kw != "" {
		where += " AND (name LIKE ? ESCAPE '!' OR description LIKE ? ESCAPE '!')"
		like := paging.LikePattern(kw)
		args = append(args, like, like)
	}
	total, err := db.SelectOne[int64](ctx, "SELECT COUNT(*) FROM device_config_template WHERE "+where, args...)
	if err != nil {
		return nil, 0, err
	}
	listArgs := append(append([]any(nil), args...), page.Size, page.Offset())
	rows, err := db.Select[configTemplateDBEntity](
		ctx,
		`SELECT id, name, protocol_adapter, description, config_json, created_by, updated_by, created_at, updated_at
		 FROM device_config_template
		 WHERE `+where+` ORDER BY id DESC LIMIT ? OFFSET ?`,
		listArgs...,
	)
	if err != nil {
		return nil, 0, err
	}
	items := make([]ConfigTemplateEntity, 0, len(rows))
	for _, row := range rows {
		ent, err := row.toEntity()
		if err != nil {
			return nil, 0, err
		}
		items = append(items, ent)
	}
	return items, total, nil
}

// FindConfigTemplate 按主键 ID 查询未删除的设备参数模板。
func FindConfigTemplate(ctx context.Context, sqlDB *sql.DB, id uint64) (ConfigTemplateEntity, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return ConfigTemplateEntity{}, err
		}
	}
	return FindConfigTemplateCtx(ctx, id, false)
}

// FindConfigTemplateCtx 在事务或普通上下文中读取未删除参数模板。
func FindConfigTemplateCtx(ctx context.Context, id uint64, lock bool) (ConfigTemplateEntity, error) {
	q := `SELECT id, name, protocol_adapter, description, config_json, created_by, updated_by, created_at, updated_at
		FROM device_config_template WHERE id = ? AND deleted_at IS NULL`
	if lock && db.From(ctx).Dialect() != db.SQLite {
		q += " FOR UPDATE"
	}
	row, err := db.SelectOne[configTemplateDBEntity](ctx, q, id)
	if err != nil {
		return ConfigTemplateEntity{}, err
	}
	return row.toEntity()
}

// CreateConfigTemplateCtx 新建设备参数模板；重名冲突返回 ErrTemplateNameConflict。
func CreateConfigTemplateCtx(
	ctx context.Context,
	actorID uint64,
	name string,
	description *string,
	spec DeviceConfigSpec,
) (ConfigTemplateEntity, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return ConfigTemplateEntity{}, err
	}
	now := dbtime.UTCMillis(time.Now().UTC())
	res, err := db.Exec(
		ctx,
		`INSERT INTO device_config_template
		 (name, protocol_adapter, description, config_json, created_by, updated_by, created_at, updated_at)
		 VALUES (?, 'dc589', ?, ?, ?, ?, ?, ?)`,
		name, description, string(raw), actorID, actorID, now, now,
	)
	if err != nil {
		if isTemplateDupErr(err) {
			return ConfigTemplateEntity{}, ErrTemplateNameConflict
		}
		return ConfigTemplateEntity{}, err
	}
	id, err := res.LastInsertId()
	if err != nil || id <= 0 {
		return ConfigTemplateEntity{}, errors.New("获取新模板 ID 失败")
	}
	return FindConfigTemplateCtx(ctx, uint64(id), false)
}

// UpdateConfigTemplateCtx 事务内按 expectedUpdatedAt 乐观锁更新设备参数模板。
func UpdateConfigTemplateCtx(
	ctx context.Context,
	actorID uint64,
	id uint64,
	name string,
	description *string,
	spec DeviceConfigSpec,
	expectedUpdatedAt time.Time,
) (before, after ConfigTemplateEntity, err error) {
	before, err = FindConfigTemplateCtx(ctx, id, true)
	if err != nil {
		return ConfigTemplateEntity{}, ConfigTemplateEntity{}, err
	}
	expectedTS := dbtime.UTCMillis(expectedUpdatedAt)
	if !before.UpdatedAt.Equal(expectedTS) {
		return ConfigTemplateEntity{}, ConfigTemplateEntity{}, ErrConfigVersionConflict
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return ConfigTemplateEntity{}, ConfigTemplateEntity{}, err
	}
	now := dbtime.UTCMillis(time.Now().UTC())
	if !now.After(before.UpdatedAt) {
		now = before.UpdatedAt.Add(time.Millisecond)
	}
	res, err := db.Exec(
		ctx,
		`UPDATE device_config_template
		 SET name = ?, description = ?, config_json = ?, updated_by = ?, updated_at = ?
		 WHERE id = ? AND deleted_at IS NULL AND updated_at = ?`,
		name, description, string(raw), actorID, now, id, expectedTS,
	)
	if err != nil {
		if isTemplateDupErr(err) {
			return ConfigTemplateEntity{}, ConfigTemplateEntity{}, ErrTemplateNameConflict
		}
		return ConfigTemplateEntity{}, ConfigTemplateEntity{}, err
	}
	if aff, _ := res.RowsAffected(); aff == 0 {
		return ConfigTemplateEntity{}, ConfigTemplateEntity{}, ErrConfigVersionConflict
	}
	after, err = FindConfigTemplateCtx(ctx, id, false)
	if err != nil {
		return ConfigTemplateEntity{}, ConfigTemplateEntity{}, err
	}
	return before, after, nil
}

// DeleteConfigTemplateCtx 软删除参数模板并返回删除前实体供审计记录。
func DeleteConfigTemplateCtx(ctx context.Context, actorID uint64, id uint64) (ConfigTemplateEntity, error) {
	before, err := FindConfigTemplateCtx(ctx, id, true)
	if err != nil {
		return ConfigTemplateEntity{}, err
	}
	now := dbtime.UTCMillis(time.Now().UTC())
	if _, err := db.Exec(
		ctx,
		`UPDATE device_config_template SET deleted_at = ?, updated_by = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`,
		now, actorID, now, id,
	); err != nil {
		return ConfigTemplateEntity{}, err
	}
	return before, nil
}

// ResolveBatchTargetDevicesCtx 在当前管理员数据范围内解析并锁定批量下发目标设备（必须全量匹配且为 dc589）。
func ResolveBatchTargetDevicesCtx(
	ctx context.Context,
	ds scope.DataScope,
	deviceIDs []string,
	stationID *uint64,
) ([]AdminEntity, error) {
	scFrag, scArgs := ds.RestrictDevices("d")
	var (
		query string
		args  []any
	)
	if stationID != nil && *stationID > 0 {
		if !ds.AllowsStation(*stationID) {
			return nil, sql.ErrNoRows
		}
		query = adminDeviceFields + adminDeviceFrom + " AND d.station_id = ? AND d.status <> 'retired'" + scFrag + " ORDER BY d.id ASC"
		args = append([]any{*stationID}, scArgs...)
	} else {
		dedup := make([]string, 0, len(deviceIDs))
		seen := make(map[string]struct{}, len(deviceIDs))
		for _, id := range deviceIDs {
			t := strings.TrimSpace(id)
			if t == "" {
				continue
			}
			if _, ok := seen[t]; ok {
				continue
			}
			seen[t] = struct{}{}
			dedup = append(dedup, t)
		}
		if len(dedup) == 0 {
			return nil, fmt.Errorf("%w：请选择至少一台目标设备", ErrInvalidConfig)
		}
		ph := strings.Repeat("?,", len(dedup))
		ph = ph[:len(ph)-1]
		query = adminDeviceFields + adminDeviceFrom + " AND d.live_device_id IN (" + ph + ")" + scFrag + " ORDER BY d.id ASC"
		for _, id := range dedup {
			args = append(args, id)
		}
		args = append(args, scArgs...)
		if db.From(ctx).Dialect() != db.SQLite {
			query += " FOR UPDATE OF d"
		}
		rows, err := db.Select[adminDeviceEntity](ctx, query, args...)
		if err != nil {
			return nil, err
		}
		if len(rows) != len(dedup) {
			return nil, sql.ErrNoRows
		}
		return convertBatchTargets(rows)
	}

	if db.From(ctx).Dialect() != db.SQLite {
		query += " FOR UPDATE OF d"
	}
	rows, err := db.Select[adminDeviceEntity](ctx, query, args...)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("%w：该站点下没有可配置的有效设备", ErrInvalidConfig)
	}
	if len(rows) > MaxBatchConfigTargets {
		return nil, fmt.Errorf("%w：站点设备数（%d）超过单批上限 %d 台，请勾选设备分批下发", ErrInvalidConfig, len(rows), MaxBatchConfigTargets)
	}
	return convertBatchTargets(rows)
}

func convertBatchTargets(rows []adminDeviceEntity) ([]AdminEntity, error) {
	out := make([]AdminEntity, 0, len(rows))
	for _, r := range rows {
		ent := r.toAdminEntity()
		if ent.ProtocolAdapter != "" && ent.ProtocolAdapter != "dc589" {
			return nil, fmt.Errorf("%w：%s", ErrUnsupportedProtocol, ent.DeviceID)
		}
		if ent.Status == "retired" {
			return nil, fmt.Errorf("%w：设备 %s 已退役，不可配置参数", ErrInvalidConfig, ent.DeviceID)
		}
		out = append(out, ent)
	}
	return out, nil
}

// BatchSaveDesiredConfigCtx 在单事务内按快照语义批量写入每台设备的期望配置并置为 pending。
func BatchSaveDesiredConfigCtx(
	ctx context.Context,
	actorID uint64,
	targets []AdminEntity,
	spec DeviceConfigSpec,
	sourceTemplateID *uint64,
	sourceTemplateName *string,
) error {
	for _, dev := range targets {
		adapter := dev.ProtocolAdapter
		if adapter == "" {
			adapter = "dc589"
		}
		before, err := FindConfigStateCtx(ctx, dev.DeviceID, adapter, true)
		if err != nil {
			return err
		}
		if _, _, err := upsertDesiredConfigRowCtx(ctx, actorID, dev.DeviceID, adapter, before, spec, sourceTemplateID, sourceTemplateName); err != nil {
			return err
		}
	}
	return nil
}

func isTemplateDupErr(err error) bool {
	var me *mysqldriver.MySQLError
	if errors.As(err, &me) && me.Number == 1062 {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "duplicate entry")
}
