package store

import (
	"context"
	"database/sql"
	"time"
)

// DeviceEventPayloadEntity 是一条设备事件的主键与原始事件 JSON。
type DeviceEventPayloadEntity struct {
	ID      uint64 `json:"id"`
	Payload string `json:"payload"`
}

func scanEventPayloads(rows *sql.Rows) ([]DeviceEventPayloadEntity, error) {
	defer func() { _ = rows.Close() }()
	items := make([]DeviceEventPayloadEntity, 0)
	for rows.Next() {
		var item DeviceEventPayloadEntity
		if err := rows.Scan(&item.ID, &item.Payload); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// ListPendingEndEvents 读取最多 50 条未处理、消费者类型为 2/3 且已到退避时间的充电结束事件，
// 按退避时间（无退避用接收时间）与主键排序。
func ListPendingEndEvents(ctx context.Context, db *sql.DB) ([]DeviceEventPayloadEntity, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT e.id, CAST(e.event_json AS CHAR) FROM device_event e
		 LEFT JOIN sync_delivery_retry x ON x.kind = 'end' AND x.delivery_key = CAST(e.id AS CHAR CHARACTER SET ascii) COLLATE ascii_bin
		 WHERE e.event_type = 'charge_end' AND e.processed_at IS NULL AND JSON_EXTRACT(e.event_json, '$.ConsumerType') IN (2, 3)
		 AND (x.next_attempt_at IS NULL OR x.next_attempt_at <= UTC_TIMESTAMP(3))
		 ORDER BY COALESCE(x.next_attempt_at, e.received_at), e.id LIMIT 50`,
	)
	if err != nil {
		return nil, err
	}
	return scanEventPayloads(rows)
}

// ListMeterHeartbeats 读取设备在 (afterID, endID] 主键区间且接收时间位于 [ackAt, endAt] 的心跳事件，
// 按主键升序，最多 limit 条（调用方自行多取 1 条判断是否还有下一页）。时间按 UTC 毫秒截断。
func ListMeterHeartbeats(ctx context.Context, db *sql.DB, deviceID string, afterID, endID uint64, ackAt, endAt time.Time, limit int) ([]DeviceEventPayloadEntity, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT id, CAST(event_json AS CHAR) FROM device_event
		 WHERE device_id = ? AND event_type = 'heartbeat' AND id > ? AND id <= ? AND received_at >= ? AND received_at <= ?
		 ORDER BY id LIMIT ?`,
		deviceID, afterID, endID, mysqlTime(ackAt), mysqlTime(endAt), limit,
	)
	if err != nil {
		return nil, err
	}
	return scanEventPayloads(rows)
}

// ListHeartbeatsSince 读取设备接收时间位于 [start, until] 且主键大于 afterID 的心跳事件，
// 按主键升序，最多 limit 条。时间按 UTC 毫秒截断。
func ListHeartbeatsSince(ctx context.Context, db *sql.DB, deviceID string, start, until time.Time, afterID uint64, limit int) ([]DeviceEventPayloadEntity, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT id, CAST(event_json AS CHAR) FROM device_event
		 WHERE device_id = ? AND event_type = 'heartbeat' AND received_at >= ? AND received_at <= ? AND id > ?
		 ORDER BY id LIMIT ?`,
		deviceID, mysqlTime(start), mysqlTime(until), afterID, limit,
	)
	if err != nil {
		return nil, err
	}
	return scanEventPayloads(rows)
}

// HeartbeatCountExceeds 判断设备在 [start, until] 内的心跳数是否超过 limit（即第 limit+1 条存在）。
func HeartbeatCountExceeds(ctx context.Context, db *sql.DB, deviceID string, start, until time.Time, limit int) (bool, error) {
	var overflowID uint64
	err := db.QueryRowContext(
		ctx,
		`SELECT id FROM device_event WHERE device_id = ? AND event_type = 'heartbeat'
		 AND received_at BETWEEN ? AND ? LIMIT 1 OFFSET ?`,
		deviceID, mysqlTime(start), mysqlTime(until), limit,
	).Scan(&overflowID)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// LatestPortHeartbeat 读取 [start, until] 内含指定端口计量的最新心跳 JSON；不存在时返回 ("", false, nil)。
func LatestPortHeartbeat(ctx context.Context, db *sql.DB, deviceID string, port uint8, start, until time.Time) (string, bool, error) {
	var raw string
	err := db.QueryRowContext(
		ctx,
		`SELECT CAST(event_json AS CHAR) FROM device_event WHERE device_id = ?
		 AND event_type = 'heartbeat' AND received_at BETWEEN ? AND ?
		 AND JSON_CONTAINS(event_json->'$.ChargingPorts', JSON_OBJECT('Port', CAST(? AS UNSIGNED)))
		 ORDER BY received_at DESC, id DESC LIMIT 1`,
		deviceID, mysqlTime(start), mysqlTime(until), port,
	).Scan(&raw)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return raw, true, nil
}
