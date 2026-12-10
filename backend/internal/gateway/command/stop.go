package command

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"wattharbor/internal/gateway/centralclient"
	"wattharbor/internal/gateway/session"
	"wattharbor/internal/protocol/dc589"
)

const (
	stopColumnsSQL    = `s.command_id, s.device_id, s.port_no, s.user_id, CAST(s.status AS CHAR) AS status, s.session_id`
	stopFieldsSQL     = `SELECT ` + stopColumnsSQL + ` FROM charge_stop_command s`
	activeStopJoinSQL = ` JOIN charge_command c ON c.command_id = s.start_command_id
		AND c.charge_order_id = s.charge_order_id AND c.order_no = s.order_no AND c.device_id = s.device_id AND c.port_no = s.port_no
		JOIN device_port p ON p.id = s.port_id AND p.id = c.port_id AND p.device_id = s.device_id AND p.port_no = s.port_no
		AND p.current_order_id = s.order_no`
	stopDueSQL = `(s.status = 'pending' OR (s.status = 'sent' AND s.sent_at < TIMESTAMPADD(SECOND, -10, UTC_TIMESTAMP(3))))`
)

type authorizedStop struct {
	ChargeOrderID  uint64 `json:"charge_order_id"`
	OrderNo        string `json:"order_no"`
	UserID         uint64 `json:"user_id"`
	DeviceID       string `json:"device_id"`
	PortNo         uint8  `json:"port_no"`
	PortID         uint64 `json:"port_id"`
	StartCommandID string `json:"start_command_id"`
}

// StopReply 为 Gateway 受理用户停机请求后的响应载荷。
type StopReply struct {
	Accepted  bool   `json:"accepted"`
	Stopped   bool   `json:"stopped"`
	CommandID string `json:"command_id"`
	Status    string `json:"status"`
}

type stopJob struct {
	dueAt     time.Time
	commandID string
	board     string
	status    string
	frame     dc589.Frame
}

// RequestStop 核验停机授权并在每板串行锁内持久化/发送 B9 停机命令；若已受理则幂等复用。
func RequestStop(ctx context.Context, db *sql.DB, registry *session.Registry, cc *centralclient.Client, order string, user uint64) (StopReply, error) {
	var targetDevice string
	var active *authorizedStop

	existing, found, err := lookupStop(ctx, db, order, user)
	if err != nil {
		return StopReply{}, err
	}
	if found {
		targetDevice = existing.board
	} else {
		var auth authorizedStop
		ok, err := centralclient.Authorization(ctx, cc, order, "stop-authorization", &user, &auth)
		if err != nil {
			return StopReply{}, err
		}
		if !ok ||
			auth.OrderNo != order ||
			auth.UserID != user ||
			auth.ChargeOrderID == 0 ||
			auth.DeviceID == "" ||
			auth.PortNo == 0 ||
			auth.PortID == 0 ||
			auth.StartCommandID == "" {
			return StopReply{}, ErrConflict
		}
		targetDevice = auth.DeviceID
		active = &auth
	}

	unlock := registry.Operation(targetDevice)
	defer unlock()

	job, found, err := lookupStop(ctx, db, order, user)
	if err != nil {
		return StopReply{}, err
	}
	if !found {
		if active == nil {
			return StopReply{}, ErrConflict
		}
		job, err = reserveStop(ctx, db, *active)
		if err != nil {
			return StopReply{}, err
		}
	}
	if job.board != targetDevice {
		return StopReply{}, ErrConflict
	}

	if job.status == "pending" && registry.Connected(job.board) {
		sent, err := markStopCommandSent(ctx, db, job.commandID)
		if err != nil {
			return StopReply{}, err
		}
		if sent {
			job.status = "sent"
			_ = registry.Send(ctx, job.board, job.frame)
		}
	}

	return StopReply{
		Accepted:  true,
		Stopped:   false,
		CommandID: job.commandID,
		Status:    job.status,
	}, nil
}

func lookupStop(ctx context.Context, db *sql.DB, order string, user uint64) (stopJob, bool, error) {
	var cmdID, board, status string
	var portNo uint8
	var rowUser uint64
	var sessHex sql.NullString

	err := db.QueryRowContext(ctx, stopFieldsSQL+` WHERE s.order_no = ? LIMIT 1`, order).
		Scan(&cmdID, &board, &portNo, &rowUser, &status, &sessHex)
	if errors.Is(err, sql.ErrNoRows) {
		return stopJob{}, false, nil
	}
	if err != nil {
		return stopJob{}, false, err
	}
	job, err := decodeStopJob(cmdID, board, portNo, rowUser, status, sessHex, &user)
	if err != nil {
		return stopJob{}, false, err
	}
	return job, true, nil
}

func decodeStopJob(cmdID, board string, portNo uint8, rowUser uint64, status string, sessHex sql.NullString, wantUser *uint64) (stopJob, error) {
	if wantUser != nil && rowUser != *wantUser {
		return stopJob{}, ErrConflict
	}
	sess, err := decodeSessionHex(sessHex)
	if err != nil {
		return stopJob{}, err
	}
	frame, err := dc589.StopFrame(sess, portNo)
	if err != nil {
		return stopJob{}, ErrConflict
	}
	return stopJob{
		commandID: cmdID,
		board:     board,
		status:    status,
		frame:     frame,
	}, nil
}

func reserveStop(ctx context.Context, db *sql.DB, active authorizedStop) (stopJob, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return stopJob{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var startCmdID, board, startStatus string
	var portNo uint8
	var portID sql.NullInt64
	err = tx.QueryRowContext(
		ctx,
		`SELECT command_id, device_id, port_no, port_id, CAST(status AS CHAR) FROM charge_command
		 WHERE charge_order_id = ? AND order_no = ? AND user_id = ? LIMIT 1 FOR UPDATE`,
		active.ChargeOrderID, active.OrderNo, active.UserID,
	).Scan(&startCmdID, &board, &portNo, &portID, &startStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return stopJob{}, ErrConflict
	}
	if err != nil {
		return stopJob{}, err
	}

	var exCmdID, exBoard, exStatus string
	var exPortNo uint8
	var exUserID uint64
	var exSessHex sql.NullString
	err = tx.QueryRowContext(ctx, stopFieldsSQL+` WHERE s.order_no = ? LIMIT 1 FOR UPDATE`, active.OrderNo).
		Scan(&exCmdID, &exBoard, &exPortNo, &exUserID, &exStatus, &exSessHex)
	if err == nil {
		job, dErr := decodeStopJob(exCmdID, exBoard, exPortNo, exUserID, exStatus, exSessHex, &active.UserID)
		if dErr != nil {
			return stopJob{}, dErr
		}
		if err := tx.Commit(); err != nil {
			return stopJob{}, err
		}
		return job, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return stopJob{}, err
	}

	if startStatus != "acked" ||
		startCmdID != active.StartCommandID ||
		board != active.DeviceID ||
		portNo != active.PortNo ||
		!portID.Valid || uint64(portID.Int64) != active.PortID {
		return stopJob{}, ErrConflict
	}

	var verifiedPortID uint64
	err = tx.QueryRowContext(
		ctx,
		`SELECT id FROM device_port WHERE id = ? AND device_id = ? AND port_no = ?
		 AND current_order_id = ? AND status = 'charging' FOR UPDATE`,
		active.PortID, active.DeviceID, active.PortNo, active.OrderNo,
	).Scan(&verifiedPortID)
	if errors.Is(err, sql.ErrNoRows) {
		return stopJob{}, ErrConflict
	}
	if err != nil {
		return stopJob{}, err
	}

	cmdID := uuid.NewString()
	var sess [6]byte
	if _, err := rand.Read(sess[:]); err != nil {
		return stopJob{}, err
	}
	frame, err := dc589.StopFrame(sess, active.PortNo)
	if err != nil {
		return stopJob{}, ErrConflict
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_stop_command (command_id, start_command_id, charge_order_id, order_no, user_id, device_id,
		 port_no, port_id, status, session_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?)`,
		cmdID, active.StartCommandID, active.ChargeOrderID, active.OrderNo,
		active.UserID, active.DeviceID, active.PortNo, active.PortID, hex.EncodeToString(sess[:]),
	); err != nil {
		return stopJob{}, err
	}
	if err := tx.Commit(); err != nil {
		return stopJob{}, err
	}
	return stopJob{
		commandID: cmdID,
		board:     active.DeviceID,
		status:    "pending",
		frame:     frame,
	}, nil
}

func markStopCommandSent(ctx context.Context, db *sql.DB, id string) (bool, error) {
	q := `UPDATE charge_stop_command s` + activeStopJoinSQL +
		` SET s.status = 'sent', s.sent_at = UTC_TIMESTAMP(3) WHERE s.command_id = ? AND c.status = 'acked' AND p.status = 'charging' AND ` + stopDueSQL
	res, err := db.ExecContext(ctx, q, id)
	if err != nil {
		return false, err
	}
	affected, _ := res.RowsAffected()
	return affected == 1, nil
}

func retryStopBatch(ctx context.Context, db *sql.DB, registry *session.Registry) error {
	var jobs []stopJob
	if err := scanOnlineDeviceBatches(registry.OnlineDevices(), func(placeholders string, args []any) error {
		q := fmt.Sprintf(
			`SELECT %s, COALESCE(s.sent_at, s.created_at) AS due_at FROM charge_stop_command s%s WHERE c.status = 'acked' AND p.status = 'charging' AND %s AND s.device_id IN (%s) ORDER BY COALESCE(s.sent_at, s.created_at), s.command_id LIMIT %d`,
			stopColumnsSQL, activeStopJoinSQL, stopDueSQL, placeholders, retryJobLimit,
		)

		rows, err := db.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var cmdID, board, status string
			var portNo uint8
			var rowUser uint64
			var sessHex sql.NullString
			var dueAt time.Time
			if err := rows.Scan(&cmdID, &board, &portNo, &rowUser, &status, &sessHex, &dueAt); err != nil {
				return err
			}
			if job, dErr := decodeStopJob(cmdID, board, portNo, rowUser, status, sessHex, nil); dErr == nil {
				job.dueAt = dueAt
				jobs = append(jobs, job)
			}
		}
		return rows.Err()
	}); err != nil {
		return err
	}

	// 各批只读取最早到期的任务。合并后仍按原顺序限制每轮的发送量。
	jobs = earliestRetryJobs(jobs, func(job stopJob) (time.Time, string) {
		return job.dueAt, job.commandID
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
			if registry.Connected(job.board) {
				sent, sErr := markStopCommandSent(ctx, db, job.commandID)
				if sErr != nil {
					slog.Warn("用户停机重试更新失败", "error", sErr)
					return
				}
				if sent {
					if sendErr := registry.Send(ctx, job.board, job.frame); sendErr != nil {
						slog.Warn("用户停机重试下发失败", "device", job.board, "error", sendErr)
					}
				}
			}
		}()
	}
	return nil
}
