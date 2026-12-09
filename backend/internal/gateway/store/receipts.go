package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// applyStartReceipt 在事件事务内按设备、端口及持久会话 ID 匹配并更新 B8 启动回执。
func applyStartReceipt(ctx context.Context, tx *sql.Tx, board string, port uint8, session [6]byte, code uint8, at time.Time) error {
	var commandID, orderNo, status string
	var portID sql.NullInt64
	err := tx.QueryRowContext(
		ctx,
		`SELECT command_id, order_no, port_id, CAST(status AS CHAR) FROM charge_command
		 WHERE device_id = ? AND port_no = ? AND session_id = ? LIMIT 1 FOR UPDATE`,
		board, port, hex.EncodeToString(session[:]),
	).Scan(&commandID, &orderNo, &portID, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !portID.Valid || portID.Int64 <= 0 {
		return errors.New("启动回执缺少已登记端口主键")
	}

	if code == 0 && status == "sent" {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE charge_command SET status = 'acked', error = NULL, result_code = 0, ack_at = ?
			 WHERE command_id = ? AND status = 'sent'`,
			at, commandID,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil || affected != 1 {
			return errors.New("启动命令状态已变化")
		}
		res, err = tx.ExecContext(
			ctx,
			`UPDATE device_port SET status = 'charging'
			 WHERE id = ? AND current_order_id = ? AND status = 'idle'`,
			portID.Int64, orderNo,
		)
		if err != nil {
			return err
		}
		affected, err = res.RowsAffected()
		if err != nil || affected != 1 {
			return errors.New("启动回执与当前端口占用不一致")
		}
	}

	if code != 0 && (status == "sent" || status == "stopping") {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE charge_command SET status = 'rejected', error = ?, result_code = ?, ack_at = ?
			 WHERE command_id = ? AND status IN ('sent', 'stopping')`,
			fmt.Sprintf("device rejected START code %d", code), code, at, commandID,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE device_port SET current_order_id = NULL
			 WHERE id = ? AND current_order_id = ? AND status = 'idle'`,
			portID.Int64, orderNo,
		); err != nil {
			return err
		}
	}
	return nil
}

// applyStopReceipt 在事件事务内优先应用启动补偿的 STOP 回执，再核对用户独立停机命令。
func applyStopReceipt(ctx context.Context, tx *sql.Tx, board string, port uint8, session [6]byte, code uint8, at time.Time) error {
	sessHex := hex.EncodeToString(session[:])
	accepted := code == 0x01 || code == 0x10

	var commandID, orderNo string
	var portID sql.NullInt64
	err := tx.QueryRowContext(
		ctx,
		`SELECT command_id, order_no, port_id FROM charge_command
		 WHERE device_id = ? AND port_no = ? AND stop_session_id = ? AND status = 'stopping' LIMIT 1 FOR UPDATE`,
		board, port, sessHex,
	).Scan(&commandID, &orderNo, &portID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && accepted {
		if !portID.Valid || portID.Int64 <= 0 {
			return errors.New("补偿命令缺少已登记端口主键")
		}
		res, err := tx.ExecContext(
			ctx,
			`UPDATE charge_command SET status = 'rejected', result_code = 254, ack_at = ?, error = 'STOP compensation confirmed'
			 WHERE command_id = ? AND status = 'stopping'`,
			at, commandID,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil || affected != 1 {
			return errors.New("启动补偿命令状态已变化")
		}
		res, err = tx.ExecContext(
			ctx,
			`UPDATE device_port SET status = 'idle', current_order_id = NULL
			 WHERE id = ? AND current_order_id = ? AND status IN ('idle', 'charging')`,
			portID.Int64, orderNo,
		)
		if err != nil {
			return err
		}
		affected, err = res.RowsAffected()
		if err != nil || affected != 1 {
			return errors.New("补偿回执与当前端口占用不一致")
		}
	}

	var stopCommandID string
	err = tx.QueryRowContext(
		ctx,
		`SELECT command_id FROM charge_stop_command
		 WHERE device_id = ? AND port_no = ? AND session_id = ? AND status = 'sent' LIMIT 1 FOR UPDATE`,
		board, port, sessHex,
	).Scan(&stopCommandID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if accepted {
		_, err = tx.ExecContext(
			ctx,
			`UPDATE charge_stop_command SET status = 'acked', result_code = ?
			 WHERE command_id = ? AND status = 'sent'`,
			code, stopCommandID,
		)
		return err
	}
	_, err = tx.ExecContext(
		ctx,
		`UPDATE charge_stop_command SET status = 'rejected', result_code = ?, rejected_at = ?
		 WHERE command_id = ? AND status = 'sent'`,
		code, at, stopCommandID,
	)
	return err
}
