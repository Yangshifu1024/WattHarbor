package store

import (
	"context"
	"database/sql"
)

// OfflineScanDeviceEntity 保存分页离线扫描所需的设备身份与最近上线时间。
type OfflineScanDeviceEntity struct {
	ID              uint64
	DeviceID        string
	LastSeenAt      sql.NullTime
	OfflineEligible bool
}

// ListOfflineScanDevices 以设备主键为游标读取配置中的设备。第一页固定该轮的主键上界。
func ListOfflineScanDevices(ctx context.Context, db *sql.DB, after, through uint64, limit int) ([]OfflineScanDeviceEntity, uint64, error) {
	if through == 0 {
		if err := db.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM device").Scan(&through); err != nil {
			return nil, 0, err
		}
	}
	// 已连接设备仍可恢复旧告警。仅新增离线告警要求设备与厂商均启用。
	rows, err := db.QueryContext(ctx, `SELECT d.id, d.device_id, d.last_seen_at,
		COALESCE(d.status='enabled' AND v.deleted_at IS NULL AND v.status='enabled', FALSE)
		FROM device d LEFT JOIN vendor v ON v.id=d.vendor_id
		WHERE d.id>? AND d.id<=? AND d.deleted_at IS NULL
		ORDER BY d.id LIMIT ?`, after, through, limit)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]OfflineScanDeviceEntity, 0, limit)
	for rows.Next() {
		var device OfflineScanDeviceEntity
		if err := rows.Scan(&device.ID, &device.DeviceID, &device.LastSeenAt, &device.OfflineEligible); err != nil {
			return nil, 0, err
		}
		items = append(items, device)
	}
	return items, through, rows.Err()
}
