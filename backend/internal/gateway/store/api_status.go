package store

import (
	"context"
	"database/sql"
	"time"

	"go.laravel.com/db"
)

func scanPortQuery() *db.Query {
	return db.Table("device_port as p").
		Join("device as d", "d.device_id", "=", "p.device_id").
		Join("vendor as v", "v.id", "=", "d.vendor_id").
		Select("p.port_code", "p.device_id", "p.port_no").
		SelectRaw("CAST(p.status AS CHAR) AS port_status").
		Select("p.current_order_id", "d.last_seen_at", "d.station_id").
		WhereNull("p.deleted_at").
		WhereEq("d.status", "enabled").
		WhereNull("d.deleted_at").
		WhereEq("v.status", "enabled").
		WhereNull("v.deleted_at")
}

// ScanPortEntity 是扫码解析得到的启用端口：端口码、设备、端口号、端口状态、当前订单号（NULL 表示空闲）、
// 设备最近在线时间与所属站点（均可空）。
type ScanPortEntity struct {
	PortCode     string
	DeviceID     string
	PortNo       uint8
	PortStatus   string
	CurrentOrder sql.NullString
	LastSeenAt   sql.NullTime
	StationID    sql.NullInt64
}

func scanScanPort(scanner interface{ Scan(dest ...any) error }) (ScanPortEntity, error) {
	var e ScanPortEntity
	err := scanner.Scan(&e.PortCode, &e.DeviceID, &e.PortNo, &e.PortStatus, &e.CurrentOrder, &e.LastSeenAt, &e.StationID)
	return e, err
}

// ScanPortByCode 按端口码查询启用设备与厂商下的端口；不存在时返回 sql.ErrNoRows。
func ScanPortByCode(ctx context.Context, sqlDB *sql.DB, code string) (ScanPortEntity, error) {
	_, text, args, err := builderSQL(ctx, sqlDB, scanPortQuery().WhereEq("p.port_code", code).Limit(1))
	if err != nil {
		return ScanPortEntity{}, err
	}
	return scanScanPort(sqlDB.QueryRowContext(ctx, text, args...))
}

// ScanPortsByDevice 按端口号升序列出启用设备与厂商下某设备的全部端口；无结果返回空切片。
func ScanPortsByDevice(ctx context.Context, sqlDB *sql.DB, deviceID string) ([]ScanPortEntity, error) {
	_, text, args, err := builderSQL(ctx, sqlDB, scanPortQuery().WhereEq("d.device_id", deviceID).OrderBy("p.port_no"))
	if err != nil {
		return nil, err
	}
	rows, err := sqlDB.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	ports := make([]ScanPortEntity, 0)
	for rows.Next() {
		e, err := scanScanPort(rows)
		if err != nil {
			return nil, err
		}
		ports = append(ports, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ports, nil
}

// DeviceMetaEntity 是设备摘要的元信息：厂商名（厂商已删为 NULL）、最近心跳、信号强度及其时间（均可空）。
type DeviceMetaEntity struct {
	DeviceID        string
	VendorName      sql.NullString
	LastHeartbeatAt sql.NullTime
	SignalStrength  sql.NullInt64
	SignalAt        sql.NullTime
}

// DevicePortStatusEntity 是设备摘要中的一个端口：设备上报状态码及时间（可空）、平台端口状态、当前订单、
// 设备最近在线时间，以及设备与厂商是否均启用。
type DevicePortStatusEntity struct {
	DeviceID         string
	PortNo           uint8
	ReportedStatus   sql.NullInt64
	ReportedStatusAt sql.NullTime
	PortStatus       string
	CurrentOrder     sql.NullString
	LastSeenAt       sql.NullTime
	Enabled          bool
}

// ListDeviceMetas 读取给定设备号中未删除设备的元信息；ids 须非空，IN 列表逐值绑定。
func ListDeviceMetas(ctx context.Context, sqlDB *sql.DB, ids []string) ([]DeviceMetaEntity, error) {
	q := db.Table("device as d").
		LeftJoinOn("vendor as v", func(q *db.Query) *db.Query {
			return q.WhereColumn("v.id", "=", "d.vendor_id").WhereNull("v.deleted_at")
		}).
		Select("d.device_id", "v.vendor_name", "d.last_heartbeat_at", "d.signal_strength", "d.signal_at").
		WhereNull("d.deleted_at").
		WhereIn("d.device_id", ids)
	_, text, args, err := builderSQL(ctx, sqlDB, q)
	if err != nil {
		return nil, err
	}
	rows, err := sqlDB.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]DeviceMetaEntity, 0)
	for rows.Next() {
		var e DeviceMetaEntity
		if err := rows.Scan(&e.DeviceID, &e.VendorName, &e.LastHeartbeatAt, &e.SignalStrength, &e.SignalAt); err != nil {
			return nil, err
		}
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// ListDevicePortStatuses 按设备号、端口号升序读取给定设备的未删除端口状态；ids 须非空，IN 列表逐值绑定。
func ListDevicePortStatuses(ctx context.Context, sqlDB *sql.DB, ids []string) ([]DevicePortStatusEntity, error) {
	q := db.Table("device_port as p").
		JoinOn("device as d", func(q *db.Query) *db.Query {
			return q.WhereColumn("d.device_id", "=", "p.device_id").WhereNull("d.deleted_at")
		}).
		LeftJoinOn("vendor as v", func(q *db.Query) *db.Query {
			return q.WhereColumn("v.id", "=", "d.vendor_id").WhereNull("v.deleted_at")
		}).
		Select("p.device_id", "p.port_no", "p.reported_status", "p.reported_status_at").
		SelectRaw("CAST(p.status AS CHAR) AS port_status").
		Select("p.current_order_id", "d.last_seen_at").
		SelectRaw("CASE WHEN d.status = 'enabled' AND v.status = 'enabled' THEN 1 ELSE 0 END AS enabled").
		WhereNull("p.deleted_at").
		WhereIn("p.device_id", ids).
		OrderBy("p.device_id").
		OrderBy("p.port_no")
	_, text, args, err := builderSQL(ctx, sqlDB, q)
	if err != nil {
		return nil, err
	}
	rows, err := sqlDB.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]DevicePortStatusEntity, 0)
	for rows.Next() {
		var e DevicePortStatusEntity
		var enabled int64
		if err := rows.Scan(&e.DeviceID, &e.PortNo, &e.ReportedStatus, &e.ReportedStatusAt, &e.PortStatus,
			&e.CurrentOrder, &e.LastSeenAt, &enabled); err != nil {
			return nil, err
		}
		e.Enabled = enabled != 0
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// ActiveSeenDeviceEntity 表示已启用且曾上报过注册或心跳的设备及其最近在线时间（UTC）。
type ActiveSeenDeviceEntity struct {
	DeviceID   string
	LastSeenAt time.Time
}

// ListActiveSeenDevices 列出已启用且曾上线过的设备及最近在线时间，用于离线告警判定。
func ListActiveSeenDevices(ctx context.Context, db *sql.DB) ([]ActiveSeenDeviceEntity, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT d.device_id, d.last_seen_at
		 FROM device d
		 JOIN vendor v ON v.id = d.vendor_id
		 WHERE d.deleted_at IS NULL AND d.status = 'enabled'
		   AND v.deleted_at IS NULL AND v.status = 'enabled'
		   AND d.last_seen_at IS NOT NULL
		 ORDER BY d.device_id`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]ActiveSeenDeviceEntity, 0)
	for rows.Next() {
		var e ActiveSeenDeviceEntity
		var seenAt time.Time
		if err := rows.Scan(&e.DeviceID, &seenAt); err != nil {
			return nil, err
		}
		e.LastSeenAt = seenAt.UTC()
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}
