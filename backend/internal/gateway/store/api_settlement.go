package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

// FrozenEndPayload 读取设备结束事件已冻结的结算载荷 JSON；未冻结时 found 为 false。
func FrozenEndPayload(ctx context.Context, db *sql.DB, deviceEventID uint64) (payload string, found bool, err error) {
	err = db.QueryRowContext(
		ctx,
		`SELECT CAST(payload_json AS CHAR) FROM charge_end_delivery WHERE device_event_id = ? LIMIT 1`,
		deviceEventID,
	).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return payload, true, nil
}

// InsertEndDelivery 首次冻结设备结束事件的结算载荷；主键冲突等错误原样返回，由调用方回读已冻结值。
func InsertEndDelivery(ctx context.Context, db *sql.DB, deviceEventID, chargeOrderID uint64, payload string) error {
	_, err := db.ExecContext(
		ctx,
		`INSERT INTO charge_end_delivery (device_event_id, charge_order_id, payload_json) VALUES (?, ?, ?)`,
		deviceEventID, chargeOrderID, payload,
	)
	return err
}

// ErrEndEventConfirm 表示释放端口的事务里，结束事件确认写入失败。事务会回滚，端口释放与确认都未提交。
var ErrEndEventConfirm = errors.New("结束事件确认写入失败")

// ReleasePortRequest 是结算后释放端口的请求；DeviceEventID 非 nil 时同时确认对应结束事件已处理。
type ReleasePortRequest struct {
	DeviceEventID *uint64 `json:"device_event_id"`
	PortID        uint64  `json:"port_id"`
	OrderNo       string  `json:"order_no"`
}

// ReleasePort 在设备操作锁内以事务释放结算完成的端口。
// lock 按设备号获取进程内操作锁并返回解锁函数（先读端口所属设备再加锁，锁内开启事务）。
// 锁顺序：结束事件行（FOR UPDATE）→ 端口行（FOR UPDATE）；端口已被后续订单接管或已空闲视为 already。
// 释放成功且带结束事件时，同一事务内标记事件已处理并清理其投递退避。
// 端口不存在返回 sql.ErrNoRows；ok 为 false 表示结束事件与订单/端口不匹配或端口状态不允许释放。
func ReleasePort(ctx context.Context, db *sql.DB, lock func(deviceID string) func(), in ReleasePortRequest) (already bool, ok bool, err error) {
	var deviceID string
	err = db.QueryRowContext(ctx, `SELECT device_id FROM device_port WHERE id = ?`, in.PortID).Scan(&deviceID)
	if err != nil {
		return false, false, err
	}

	unlock := lock(deviceID)
	defer unlock()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, false, err
	}
	defer func() { _ = tx.Rollback() }()

	if in.DeviceEventID != nil {
		var processed bool
		err := tx.QueryRowContext(
			ctx,
			`SELECT e.processed_at IS NOT NULL FROM device_event e
			 JOIN charge_end_delivery d ON d.device_event_id = e.id
			 WHERE e.id = ? AND e.event_type = 'charge_end'
			   AND d.payload_json->>'$.order_no' = ? AND d.payload_json->'$.port_id' = CAST(? AS UNSIGNED)
			 FOR UPDATE`,
			*in.DeviceEventID, in.OrderNo, in.PortID,
		).Scan(&processed)
		if errors.Is(err, sql.ErrNoRows) {
			return false, false, nil
		}
		if err != nil {
			return false, false, err
		}
		if processed {
			_ = tx.Commit()
			return true, true, nil
		}
	}

	var status string
	var order sql.NullString
	err = tx.QueryRowContext(
		ctx,
		`SELECT CAST(status AS CHAR), current_order_id FROM device_port WHERE id = ? FOR UPDATE`,
		in.PortID,
	).Scan(&status, &order)
	if err != nil {
		return false, false, err
	}

	transferred := false
	if in.DeviceEventID != nil && order.Valid && order.String != in.OrderNo {
		err = tx.QueryRowContext(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM charge_command c
			 JOIN charge_end_delivery d ON d.device_event_id = ?
			 WHERE c.port_id = ? AND c.device_id = ? AND c.order_no = ? AND c.order_no <> ?
			   AND c.created_at >= d.created_at)`,
			*in.DeviceEventID, in.PortID, deviceID, order.String, in.OrderNo,
		).Scan(&transferred)
		if err != nil {
			return false, false, err
		}
	}

	var resAlready bool
	var resOK bool
	switch {
	case transferred:
		resAlready, resOK = true, true
	case status == "idle" && !order.Valid:
		resAlready, resOK = true, true
	case status == "charging" && order.Valid:
		res, uErr := tx.ExecContext(
			ctx,
			`UPDATE device_port SET status = 'idle', current_order_id = NULL WHERE id = ? AND status = 'charging' AND current_order_id = ?`,
			in.PortID, in.OrderNo,
		)
		if uErr != nil {
			return false, false, uErr
		}
		affected, _ := res.RowsAffected()
		if affected == 1 {
			resAlready, resOK = false, true
		}
	}

	if resOK && in.DeviceEventID != nil {
		if _, err := markSingleEndEvent(ctx, tx, *in.DeviceEventID); err != nil {
			return false, false, fmt.Errorf("%w: %w", ErrEndEventConfirm, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	return resAlready, resOK, nil
}

// MarkEndEventsProcessed 在单个事务内按给定顺序把结束事件标记为已处理并删除其投递退避记录，
// 返回实际新标记的事件数。调用方应先排序去重以保持稳定的加锁顺序。
func MarkEndEventsProcessed(ctx context.Context, db *sql.DB, ids []uint64) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("开启事件标记事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var marked int64
	for _, id := range ids {
		n, err := markSingleEndEvent(ctx, tx, id)
		if err != nil {
			return 0, fmt.Errorf("标记结束事件: %w", err)
		}
		marked += n
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交事件标记: %w", err)
	}
	return marked, nil
}

func markSingleEndEvent(ctx context.Context, tx *sql.Tx, id uint64) (int64, error) {
	res, err := tx.ExecContext(
		ctx,
		`UPDATE device_event SET processed_at = UTC_TIMESTAMP(3) WHERE id = ? AND processed_at IS NULL`,
		id,
	)
	if err != nil {
		return 0, err
	}
	marked, _ := res.RowsAffected()
	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM sync_delivery_retry WHERE kind = 'end' AND delivery_key = ?`,
		strconv.FormatUint(id, 10),
	); err != nil {
		return 0, err
	}
	return marked, nil
}
