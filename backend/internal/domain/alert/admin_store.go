package alert

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/paging"
)

// AdminListRequest 描述后台告警分页筛选条件。
type AdminListRequest struct {
	Page     paging.Page
	Status   string
	Severity string
	DeviceID string
}

// AlertEntity 为后台告警列表行；CreatedAt 为 UTC。
type AlertEntity struct {
	ID        uint64    `json:"id"`
	DeviceID  string    `json:"device_id"`
	Severity  string    `json:"severity"`
	Metric    string    `json:"metric"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

// AckTargetEntity 为确认告警时锁定的告警行关键字段；CreatedMonth 为分区键。
type AckTargetEntity struct {
	DeviceID     string
	Status       string
	CreatedMonth time.Time
}

// ListAdmin 按数据范围与筛选条件分页列出告警（编号倒序）；受限范围通过 device_meta 关联过滤，无数据返回空切片。
func ListAdmin(ctx context.Context, db *sql.DB, ds scope.DataScope, req AdminListRequest) ([]AlertEntity, int64, error) {
	fromWhere := " FROM alert_event a"
	var args []any
	if !ds.Unrestricted {
		fromWhere += " JOIN device_meta d ON d.live_device_id = a.device_id WHERE TRUE"
		scFrag, scArgs := ds.RestrictDevices("d")
		fromWhere += scFrag
		args = append(args, scArgs...)
	} else {
		fromWhere += " WHERE TRUE"
	}
	if req.Status != "" {
		fromWhere += " AND a.status = ?"
		args = append(args, req.Status)
	}
	if req.Severity != "" {
		fromWhere += " AND a.severity = ?"
		args = append(args, req.Severity)
	}
	if req.DeviceID != "" {
		fromWhere += " AND a.device_id LIKE ? ESCAPE '!'"
		args = append(args, paging.LikePattern(req.DeviceID))
	}

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+fromWhere, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	query := "SELECT a.id, a.device_id, CAST(a.severity AS CHAR) AS severity, a.metric, CAST(a.status AS CHAR) AS status, a.created_at" +
		fromWhere + " ORDER BY a.id DESC LIMIT ? OFFSET ?"
	rows, err := db.QueryContext(ctx, query, append(slices.Clone(args), req.Page.Size, req.Page.Offset())...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]AlertEntity, 0)
	for rows.Next() {
		var it AlertEntity
		if err := rows.Scan(&it.ID, &it.DeviceID, &it.Severity, &it.Metric, &it.Status, &it.CreatedAt); err != nil {
			return nil, 0, err
		}
		it.CreatedAt = it.CreatedAt.UTC()
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// LockForAck 在调用方事务内以 FOR UPDATE 锁定告警行；不存在时返回 sql.ErrNoRows。
func LockForAck(ctx context.Context, tx *sql.Tx, alertID uint64) (AckTargetEntity, error) {
	var t AckTargetEntity
	err := tx.QueryRowContext(
		ctx,
		"SELECT device_id, CAST(status AS CHAR), created_month FROM alert_event WHERE id = ? LIMIT 1 FOR UPDATE",
		alertID,
	).Scan(&t.DeviceID, &t.Status, &t.CreatedMonth)
	return t, err
}

// CheckDeviceInScope 在调用方事务内以 FOR SHARE 核对设备落在受限数据范围内；
// 不在范围或设备不存在时返回 sql.ErrNoRows。调用方仅在范围受限时调用。
func CheckDeviceInScope(ctx context.Context, tx *sql.Tx, deviceID string, ds scope.DataScope) error {
	scFrag, scArgs := ds.RestrictDevices("d")
	var hit uint64
	return tx.QueryRowContext(
		ctx,
		"SELECT id FROM device_meta d WHERE d.live_device_id = ?"+scFrag+" FOR SHARE",
		append([]any{deviceID}, scArgs...)...,
	).Scan(&hit)
}

// Acknowledge 在调用方事务内把告警置为 acknowledged 并记录确认人与 UTC 确认时间；
// createdMonth 为分区键，调用方须已持有行锁。
func Acknowledge(ctx context.Context, tx *sql.Tx, adminID, alertID uint64, createdMonth time.Time) error {
	_, err := tx.ExecContext(
		ctx,
		"UPDATE alert_event SET status = 'acknowledged', acked_by = ?, acked_at = UTC_TIMESTAMP(3) WHERE id = ? AND created_month = ?",
		adminID, alertID, createdMonth.UTC().Format("2006-01-02"),
	)
	return err
}
