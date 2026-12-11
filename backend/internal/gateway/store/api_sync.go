package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"go.laravel.com/db"
)

// StartCommandEntity 是一条启动命令及其回执：端口主键、结果码与确认时间（UTC）可空。
type StartCommandEntity struct {
	CommandID     string     `json:"command_id"`
	StopCommandID string     `json:"stop_command_id"`
	ChargeOrderID uint64     `json:"charge_order_id"`
	OrderNo       string     `json:"order_no"`
	DeviceID      string     `json:"device_id"`
	PortNo        uint8      `json:"port_no"`
	PortID        *uint64    `json:"port_id"`
	Status        string     `json:"status"`
	ResultCode    *uint8     `json:"result_code"`
	AckAt         *time.Time `json:"ack_at"`
}

func scanStartCommand(scanner interface{ Scan(dest ...any) error }) (StartCommandEntity, error) {
	var e StartCommandEntity
	var portID sql.NullInt64
	var resultCode sql.NullInt64
	var ackAt sql.NullTime
	if err := scanner.Scan(
		&e.CommandID, &e.StopCommandID, &e.ChargeOrderID, &e.OrderNo, &e.DeviceID,
		&e.PortNo, &portID, &e.Status, &resultCode, &ackAt,
	); err != nil {
		return StartCommandEntity{}, err
	}
	if portID.Valid && portID.Int64 >= 0 {
		v := uint64(portID.Int64)
		e.PortID = &v
	}
	if resultCode.Valid && resultCode.Int64 >= 0 {
		v := uint8(resultCode.Int64)
		e.ResultCode = &v
	}
	if ackAt.Valid {
		t := ackAt.Time.UTC()
		e.AckAt = &t
	}
	return e, nil
}

// ListUnreportedStartResults 读取最多 50 条已确认/被拒、尚未上报且已到退避时间的启动回执；
// commandID 非空时只取该命令。
func ListUnreportedStartResults(ctx context.Context, sqlDB *sql.DB, commandID string) ([]StartCommandEntity, error) {
	q := db.Table("charge_command as c").
		LeftJoinOn("sync_delivery_retry as x", func(q *db.Query) *db.Query {
			return q.WhereRaw("x.kind = 'start' AND x.delivery_key = CONVERT(c.command_id USING ascii) COLLATE ascii_bin")
		}).
		Select("c.command_id", "c.stop_command_id", "c.charge_order_id", "c.order_no", "c.device_id", "c.port_no", "c.port_id", "c.result_code", "c.ack_at").
		SelectRaw("CAST(c.status AS CHAR) AS status").
		WhereIn("c.status", []string{"acked", "rejected"}).
		WhereEq("c.result_reported", false).
		WhereNotNull("c.result_code").
		WhereNotNull("c.ack_at").
		WhereRaw("(x.next_attempt_at IS NULL OR x.next_attempt_at <= UTC_TIMESTAMP(3))")
	if commandID != "" {
		q = q.WhereEq("c.command_id", commandID)
	}
	_, text, args, err := builderSQL(ctx, sqlDB, q.OrderByRaw("COALESCE(x.next_attempt_at, c.updated_at), c.command_id").Limit(50))
	if err != nil {
		return nil, err
	}
	rows, err := sqlDB.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]StartCommandEntity, 0)
	for rows.Next() {
		item, err := scanStartCommand(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// StartCommandByOrder 读取订单的启动命令；不存在时返回 sql.ErrNoRows。
func StartCommandByOrder(ctx context.Context, sqlDB *sql.DB, chargeOrderID uint64) (StartCommandEntity, error) {
	_, text, args, err := builderSQL(ctx, sqlDB, db.Table("charge_command as c").
		Select("c.command_id", "c.stop_command_id", "c.charge_order_id", "c.order_no", "c.device_id", "c.port_no", "c.port_id", "c.result_code", "c.ack_at").
		SelectRaw("CAST(c.status AS CHAR) AS status").
		WhereEq("c.charge_order_id", chargeOrderID).
		Limit(1))
	if err != nil {
		return StartCommandEntity{}, err
	}
	return scanStartCommand(sqlDB.QueryRowContext(ctx, text, args...))
}

// MarkStartResultsReported 在单个事务内按给定顺序把启动回执标记为已上报，
// 不再待同步的命令同时删除其投递退避记录；返回实际新标记的条数。调用方应先排序去重。
func MarkStartResultsReported(ctx context.Context, db *sql.DB, commandIDs []string) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("开启上报标记事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var marked int64
	for _, key := range commandIDs {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE charge_command SET result_reported = TRUE
			 WHERE command_id = ? AND status IN ('acked', 'rejected') AND result_reported = FALSE`,
			key,
		)
		if err != nil {
			return 0, fmt.Errorf("更新启动上报标记: %w", err)
		}
		n, _ := res.RowsAffected()
		marked += n

		pending, err := PendingStart(ctx, tx, key)
		if err != nil {
			return 0, err
		}
		if !pending {
			if err := deleteRetry(ctx, tx, "start", key); err != nil {
				return 0, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return marked, nil
}

// DeferSyncDelivery 在单个事务内为同步投递（kind 为 start 或 end）登记退避：
// 已无待同步内容时删除退避记录；否则锁定退避行，按尝试次数指数退避（1–30 分钟），
// category 为 invalid/unknown 时转人工复核并延后 1 小时。endID 非 nil 表示结束事件主键。
func DeferSyncDelivery(ctx context.Context, db *sql.DB, kind, key, category string, endID *uint64) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var pending bool
	if endID != nil {
		pending, err = PendingEnd(ctx, tx, *endID)
	} else {
		pending, err = PendingStart(ctx, tx, key)
	}
	if err != nil {
		return err
	}
	if !pending {
		if err := deleteRetry(ctx, tx, kind, key); err != nil {
			return err
		}
		return tx.Commit()
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO sync_delivery_retry (kind, delivery_key) VALUES (?, ?) ON DUPLICATE KEY UPDATE kind = kind`,
		kind, key,
	); err != nil {
		return err
	}

	var attempts uint32
	if err := tx.QueryRowContext(
		ctx,
		`SELECT attempts FROM sync_delivery_retry WHERE kind = ? AND delivery_key = ? FOR UPDATE`,
		kind, key,
	).Scan(&attempts); err != nil {
		return err
	}

	state := "retry"
	shift := attempts
	if shift > 5 {
		shift = 5
	}
	mins := int64(1) << shift
	if mins > 30 {
		mins = 30
	}
	delay := time.Duration(mins) * time.Minute
	if category == "invalid" || category == "unknown" {
		state = "review"
		delay = time.Hour
	}

	nextAttempt := mysqlTime(time.Now().UTC().Add(delay))
	nextAttempts := attempts + 1
	if attempts == ^uint32(0) {
		nextAttempts = attempts
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE sync_delivery_retry SET state = ?, attempts = ?, last_reason = ?, next_attempt_at = ?
		 WHERE kind = ? AND delivery_key = ?`,
		state, nextAttempts, category, nextAttempt, kind, key,
	); err != nil {
		return err
	}

	return tx.Commit()
}

func deleteRetry(ctx context.Context, tx *sql.Tx, kind, key string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM sync_delivery_retry WHERE kind = ? AND delivery_key = ?`, kind, key)
	return err
}
