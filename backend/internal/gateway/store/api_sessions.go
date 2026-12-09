package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// IdleSessionEntity 是一条未结束且长时间无活动的设备会话；时间均为 UTC，远端地址 NULL 输出空串。
type IdleSessionEntity struct {
	SessionID    string    `json:"session_id"`
	DeviceID     string    `json:"device_id"`
	Protocol     string    `json:"protocol"`
	RemoteAddr   string    `json:"remote_addr"`
	StartedAt    time.Time `json:"started_at"`
	LastActiveAt time.Time `json:"last_active_at"`
}

// ListIdleSessions 按最后活动时间升序读取最后活动早于 cutoff 的未结束会话，最多 limit 条。
func ListIdleSessions(ctx context.Context, db *sql.DB, cutoff time.Time, limit int) ([]IdleSessionEntity, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT session_id, device_id, CAST(protocol AS CHAR) AS protocol, remote_addr, started_at, last_active_at
		 FROM device_session WHERE ended_at IS NULL AND last_active_at < ? ORDER BY last_active_at LIMIT ?`,
		mysqlTime(cutoff), limit,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]IdleSessionEntity, 0)
	for rows.Next() {
		var e IdleSessionEntity
		var remote sql.NullString
		var started, active time.Time
		if err := rows.Scan(&e.SessionID, &e.DeviceID, &e.Protocol, &remote, &started, &active); err != nil {
			return nil, err
		}
		e.RemoteAddr = remote.String
		e.StartedAt = started.UTC()
		e.LastActiveAt = active.UTC()
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// CloseIdleSessions 在单个事务内把最后活动早于 cutoff 的至多 limit 条未结束会话
// 以 abandoned 原因结束于 now（UTC 毫秒），返回实际结束的行数。
func CloseIdleSessions(ctx context.Context, db *sql.DB, now, cutoff time.Time, limit int) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(
		ctx,
		`SELECT id, created_month FROM device_session WHERE ended_at IS NULL AND last_active_at < ? LIMIT ?`,
		mysqlTime(cutoff), limit,
	)
	if err != nil {
		return 0, err
	}
	type cand struct {
		id    uint64
		month time.Time
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.month); err != nil {
			_ = rows.Close()
			return 0, err
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	at := mysqlTime(now)
	var closed int64
	for _, c := range cands {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE device_session SET ended_at = ?, close_reason = 'abandoned'
			 WHERE id = ? AND created_month = ? AND ended_at IS NULL`,
			at, c.id, c.month,
		)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		closed += n
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return closed, nil
}

// FaultEventEntity 是一条未处理的 dc589 故障事件；接收时间为 UTC，Payload 为原始事件 JSON。
type FaultEventEntity struct {
	ID         uint64    `json:"id"`
	EventKey   string    `json:"event_key"`
	DeviceID   string    `json:"device_id"`
	ReceivedAt time.Time `json:"received_at"`
	Payload    string    `json:"payload"`
}

// ListPendingFaults 按主键升序读取至多 limit 条未处理的 dc589 故障事件。
func ListPendingFaults(ctx context.Context, db *sql.DB, limit int) ([]FaultEventEntity, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT id, event_key, device_id, received_at, CAST(event_json AS CHAR) AS payload FROM device_event
		 WHERE event_type = 'fault' AND protocol_name = 'dc589' AND processed_at IS NULL ORDER BY id LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	reports := make([]FaultEventEntity, 0)
	for rows.Next() {
		var e FaultEventEntity
		var recAt time.Time
		if err := rows.Scan(&e.ID, &e.EventKey, &e.DeviceID, &recAt, &e.Payload); err != nil {
			return nil, err
		}
		e.ReceivedAt = recAt.UTC()
		reports = append(reports, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return reports, nil
}

// MarkDeviceEventsProcessed 把给定主键中尚未处理的设备事件标记为已处理（UTC 当前时间），返回影响行数。
// ids 须非空，IN 列表逐值绑定。
func MarkDeviceEventsProcessed(ctx context.Context, db *sql.DB, ids []uint64) (int64, error) {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	q := fmt.Sprintf("UPDATE device_event SET processed_at = UTC_TIMESTAMP(3) WHERE processed_at IS NULL AND id IN (%s)", strings.Join(placeholders, ", "))
	res, err := db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	marked, _ := res.RowsAffected()
	return marked, nil
}

// DeviceEventReceivedAt 读取设备某事件键的接收时间（数据库原值，调用方自行转 UTC）；不存在时 found 为 false。
func DeviceEventReceivedAt(ctx context.Context, db *sql.DB, deviceID, eventKey string) (time.Time, bool, error) {
	var at time.Time
	err := db.QueryRowContext(
		ctx,
		`SELECT received_at FROM device_event WHERE device_id = ? AND event_key = ? LIMIT 1`,
		deviceID, eventKey,
	).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return at, true, nil
}

// LatestHeartbeatAfter 读取设备接收时间晚于 after（UTC 毫秒截断）的最新 dc589 心跳的接收时间与事件 JSON；
// 不存在时 found 为 false。
func LatestHeartbeatAfter(ctx context.Context, db *sql.DB, deviceID string, after time.Time) (receivedAt time.Time, payload string, found bool, err error) {
	err = db.QueryRowContext(
		ctx,
		`SELECT received_at, CAST(event_json AS CHAR) FROM device_event
		 WHERE device_id = ? AND protocol_name = 'dc589' AND event_type = 'heartbeat' AND received_at > ?
		 ORDER BY received_at DESC, id DESC LIMIT 1`,
		deviceID, mysqlTime(after),
	).Scan(&receivedAt, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, "", false, nil
	}
	if err != nil {
		return time.Time{}, "", false, err
	}
	return receivedAt, payload, true, nil
}
