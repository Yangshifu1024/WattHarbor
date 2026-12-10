package command

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"wattharbor/internal/gateway/session"
	"wattharbor/internal/protocol/dc589"
)

type compJob struct {
	dueAt time.Time
	id    string
	board string
	wire  dc589.Frame
}

// CompensateStart 受理 Central 发起的启动补偿/撤回指令；仅操作原订单占用的端口。
func CompensateStart(ctx context.Context, db *sql.DB, registry *session.Registry, order, cmdID string) error {
	var board string
	err := db.QueryRowContext(
		ctx,
		`SELECT device_id FROM charge_command WHERE order_no = ? AND command_id = ? LIMIT 1`,
		order, cmdID,
	).Scan(&board)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}

	unlock := registry.Operation(board)
	defer unlock()

	job, needSend, err := reserveCompensation(ctx, db, order, cmdID)
	if err != nil {
		return err
	}
	if !needSend {
		return nil
	}
	if job.board != board {
		return ErrConflict
	}
	return sendCompensation(ctx, db, registry, job, true)
}

func reserveCompensation(ctx context.Context, db *sql.DB, order, cmdID string) (compJob, bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return compJob{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		rowCmdID, orderNo, board, status string
		portNo                           uint8
		portID                           sql.NullInt64
		stopSessHex                      sql.NullString
	)
	err = tx.QueryRowContext(
		ctx,
		`SELECT command_id, order_no, device_id, port_no, port_id, CAST(status AS CHAR) AS status, stop_session_id
		 FROM charge_command WHERE order_no = ? LIMIT 1 FOR UPDATE`,
		order,
	).Scan(&rowCmdID, &orderNo, &board, &portNo, &portID, &status, &stopSessHex)
	if errors.Is(err, sql.ErrNoRows) {
		return compJob{}, false, ErrConflict
	}
	if err != nil {
		return compJob{}, false, err
	}
	if !portID.Valid || portID.Int64 <= 0 || rowCmdID != cmdID {
		return compJob{}, false, ErrConflict
	}

	var portOwner sql.NullString
	if err := tx.QueryRowContext(
		ctx,
		`SELECT current_order_id FROM device_port WHERE id = ? AND device_id = ? AND port_no = ? FOR UPDATE`,
		portID.Int64, board, portNo,
	).Scan(&portOwner); err != nil {
		return compJob{}, false, err
	}

	if !portOwner.Valid || portOwner.String != orderNo || status == "rejected" {
		if err := tx.Commit(); err != nil {
			return compJob{}, false, err
		}
		return compJob{}, false, nil
	}

	if status == "pending" {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE charge_command SET status = 'rejected', result_code = 254, ack_at = UTC_TIMESTAMP(3),
			 error = 'start authorization revoked before send' WHERE command_id = ? AND status = 'pending'`,
			cmdID,
		)
		if err != nil {
			return compJob{}, false, err
		}
		if affected, _ := res.RowsAffected(); affected != 1 {
			return compJob{}, false, ErrConflict
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE device_port SET current_order_id = NULL WHERE id = ? AND current_order_id = ? AND status = 'idle'`,
			portID.Int64, order,
		); err != nil {
			return compJob{}, false, err
		}
		if err := tx.Commit(); err != nil {
			return compJob{}, false, err
		}
		return compJob{}, false, nil
	}

	if status != "stopping" {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE charge_command SET status = 'stopping', error = 'central rejected device start'
			 WHERE command_id = ? AND status IN ('sent', 'acked')`,
			cmdID,
		); err != nil {
			return compJob{}, false, err
		}
	}

	stopSess, err := decodeSessionHex(stopSessHex)
	if err != nil {
		return compJob{}, false, err
	}
	wire, err := dc589.StopFrame(stopSess, portNo)
	if err != nil {
		return compJob{}, false, ErrConflict
	}
	if err := tx.Commit(); err != nil {
		return compJob{}, false, err
	}
	return compJob{
		id:    rowCmdID,
		board: board,
		wire:  wire,
	}, true, nil
}

func retryCompensationBatch(ctx context.Context, db *sql.DB, registry *session.Registry) error {
	var jobs []compJob
	if err := scanOnlineDeviceBatches(registry.OnlineDevices(), func(placeholders string, args []any) error {
		q := fmt.Sprintf(
			`SELECT c.command_id, c.device_id, c.port_no, c.stop_session_id, COALESCE(c.stop_sent_at, c.updated_at) AS due_at FROM charge_command c
		 JOIN device_port p ON p.id = c.port_id AND p.device_id = c.device_id AND p.port_no = c.port_no
		   AND p.current_order_id = c.order_no
		 WHERE p.status IN ('idle', 'charging')
		   AND (%s OR (c.status = 'stopping' AND (c.stop_sent_at IS NULL OR c.stop_sent_at < TIMESTAMPADD(SECOND, -10, UTC_TIMESTAMP(3)))))
		   AND c.device_id IN (%s)
		 ORDER BY COALESCE(c.stop_sent_at, c.updated_at), c.command_id LIMIT %d`,
			startAckOverdueSQL, placeholders, retryJobLimit,
		)

		rows, err := db.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var cmdID, board string
			var portNo uint8
			var stopSessHex sql.NullString
			var dueAt time.Time
			if err := rows.Scan(&cmdID, &board, &portNo, &stopSessHex, &dueAt); err != nil {
				return err
			}
			sess, sErr := decodeSessionHex(stopSessHex)
			if sErr != nil {
				continue
			}
			wire, wErr := dc589.StopFrame(sess, portNo)
			if wErr != nil {
				continue
			}
			jobs = append(jobs, compJob{dueAt: dueAt, id: cmdID, board: board, wire: wire})
		}
		return rows.Err()
	}); err != nil {
		return err
	}

	// 各批只读取最早到期的任务。合并后仍按原顺序限制每轮的发送量。
	jobs = earliestRetryJobs(jobs, func(job compJob) (time.Time, string) {
		return job.dueAt, job.id
	})
	for _, job := range jobs {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		func() {
			unlock := registry.Operation(job.board)
			defer unlock()
			if err := sendCompensation(ctx, db, registry, job, false); err != nil {
				slog.Warn("启动补偿重试失败", "device", job.board, "error", err)
			}
		}()
	}
	return nil
}

func sendCompensation(ctx context.Context, db *sql.DB, registry *session.Registry, job compJob, immediate bool) error {
	if !registry.Connected(job.board) {
		return nil
	}
	sent, err := markStopSent(ctx, db, job.id, immediate)
	if err != nil {
		return err
	}
	if sent {
		return registry.Send(ctx, job.board, job.wire)
	}
	return nil
}
