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

	"wattharbor/internal/gateway/session"
	"wattharbor/internal/protocol/dc589"
)

const startAckOverdueSQL = "(c.status = 'sent' AND COALESCE(c.sent_at, c.updated_at) <= UTC_TIMESTAMP(3) - INTERVAL 1 MINUTE)"

// AuthorizedStart 描述来自 Central 授权的完整启动参数。
type AuthorizedStart struct {
	OrderNo          string `json:"order_no"`
	DeviceID         string `json:"device_id"`
	ChargeOrderID    uint64 `json:"charge_order_id"`
	PaymentOrderID   uint64 `json:"payment_order_id"`
	UserID           uint64 `json:"user_id"`
	PortNo           uint8  `json:"port_no"`
	ChargeMode       uint8  `json:"charge_mode"`
	ChargeQuantity   uint16 `json:"charge_quantity"`
	ConsumerType     uint8  `json:"consumer_type"`
	CardNumber       uint32 `json:"card_number"`
	CardBalanceUnits uint16 `json:"card_balance_units"`
}

// StartReply 为 Gateway 受理启动请求后的响应载荷。
type StartReply struct {
	OrderNo            string `json:"order_no"`
	CommandID          string `json:"command_id"`
	Status             string `json:"status"`
	DeviceAcknowledged bool   `json:"device_acknowledged"`
}

type startReservation struct {
	commandID string
	status    string
	start     dc589.Frame
	stop      dc589.Frame
}

func (a *AuthorizedStart) normalizeAndWire() (dc589.StartCommand, error) {
	if a.ConsumerType == 0 {
		a.ConsumerType = 2
	}
	if a.ChargeOrderID == 0 ||
		a.PaymentOrderID == 0 ||
		a.OrderNo == "" ||
		a.UserID == 0 ||
		a.DeviceID == "" ||
		a.PortNo == 0 ||
		a.ChargeQuantity == 0 ||
		(a.ChargeMode != 0 && a.ChargeMode != 1 && a.ChargeMode != 4) ||
		(a.ChargeMode != 1 && a.ChargeQuantity > 4320) ||
		(a.ConsumerType != 2 && a.ConsumerType != 3) ||
		(a.ConsumerType == 3 && a.CardNumber == 0) ||
		(a.ConsumerType == 2 && (a.CardNumber != 0 || a.CardBalanceUnits != 0)) {
		return dc589.StartCommand{}, ErrConflict
	}
	digits := fmt.Sprintf("%016d", a.ChargeOrderID)
	if len(digits) != 16 {
		return dc589.StartCommand{}, ErrConflict
	}
	orderSlice, err := hex.DecodeString(digits)
	if err != nil || len(orderSlice) != 8 {
		return dc589.StartCommand{}, ErrConflict
	}
	var order [8]byte
	copy(order[:], orderSlice)
	return dc589.StartCommand{
		Port:        a.PortNo,
		Order:       order,
		Mode:        a.ChargeMode,
		Consumer:    a.ConsumerType,
		Quantity:    a.ChargeQuantity,
		Card:        a.CardNumber,
		CardBalance: a.CardBalanceUnits,
	}, nil
}

// Start 持久化启动命令并占有空闲端口，设备在线时下发 B7；发送失败或结果未知时立即安排 STOP 补偿。
func Start(ctx context.Context, db *sql.DB, registry *session.Registry, paid AuthorizedStart) (StartReply, error) {
	wire, err := paid.normalizeAndWire()
	if err != nil {
		return StartReply{}, err
	}
	unlock := registry.Operation(paid.DeviceID)
	defer unlock()

	cmd, err := reserveStart(ctx, db, paid, wire)
	if err != nil {
		return StartReply{}, err
	}
	if cmd.status == "pending" && registry.Connected(paid.DeviceID) {
		res, err := db.ExecContext(
			ctx,
			`UPDATE charge_command SET status = 'sent', sent_at = UTC_TIMESTAMP(3) WHERE command_id = ? AND status = 'pending'`,
			cmd.commandID,
		)
		if err != nil {
			return StartReply{}, err
		}
		affected, _ := res.RowsAffected()
		if affected == 1 {
			cmd.status = "sent"
			if sendErr := registry.Send(ctx, paid.DeviceID, cmd.start); sendErr != nil {
				slog.Debug("启动发送结果待核实，登记补偿", "order_no", paid.OrderNo, "error", sendErr)
				prepCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				prepared, prepErr := prepareCompensation(prepCtx, db, cmd.commandID)
				cancel()
				if prepErr != nil {
					return StartReply{}, prepErr
				}
				if prepared {
					marked, markErr := markStopSent(context.Background(), db, cmd.commandID, true)
					if markErr != nil {
						return StartReply{}, markErr
					}
					if marked {
						_ = registry.Send(context.Background(), paid.DeviceID, cmd.stop)
					}
				}
				status, err := currentCommandStatus(context.Background(), db, cmd.commandID)
				if err != nil {
					return StartReply{}, err
				}
				cmd.status = status
			}
		} else {
			status, err := currentCommandStatus(ctx, db, cmd.commandID)
			if err != nil {
				return StartReply{}, err
			}
			cmd.status = status
		}
	}

	return StartReply{
		OrderNo:            paid.OrderNo,
		CommandID:          cmd.commandID,
		Status:             cmd.status,
		DeviceAcknowledged: cmd.status == "acked",
	}, nil
}

func reserveStart(ctx context.Context, db *sql.DB, paid AuthorizedStart, wire dc589.StartCommand) (startReservation, error) {
	if existing, found, err := knownStart(ctx, db, paid, wire); err != nil {
		return startReservation{}, err
	} else if found {
		return existing, nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return startReservation{}, err
	}
	var committed bool
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var portID uint64
	var portCode string
	err = tx.QueryRowContext(
		ctx,
		`SELECT p.id, p.port_code FROM device_port p JOIN device d ON d.device_id = p.device_id
		 JOIN vendor v ON v.id = d.vendor_id WHERE p.device_id = ? AND p.port_no = ? AND p.deleted_at IS NULL
		 AND p.status = 'idle' AND p.current_order_id IS NULL AND d.status = 'enabled' AND d.deleted_at IS NULL
		 AND v.status = 'enabled' AND v.deleted_at IS NULL LIMIT 1 FOR UPDATE`,
		paid.DeviceID, paid.PortNo,
	).Scan(&portID, &portCode)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		if existing, found, kErr := knownStart(ctx, db, paid, wire); kErr != nil {
			return startReservation{}, kErr
		} else if found {
			return existing, nil
		}
		return startReservation{}, ErrConflict
	}
	if err != nil {
		return startReservation{}, err
	}

	cmdID := uuid.NewString()
	stopID := uuid.NewString()
	var startSess, stopSess [6]byte
	if _, err := rand.Read(startSess[:]); err != nil {
		return startReservation{}, err
	}
	if _, err := rand.Read(stopSess[:]); err != nil {
		return startReservation{}, err
	}
	rsv, err := buildStartReservation(cmdID, "pending", startSess, stopSess, wire)
	if err != nil {
		return startReservation{}, err
	}

	res, err := tx.ExecContext(
		ctx,
		`UPDATE device_port SET current_order_id = ? WHERE id = ? AND status = 'idle' AND current_order_id IS NULL`,
		paid.OrderNo, portID,
	)
	if err != nil {
		return startReservation{}, err
	}
	if affected, _ := res.RowsAffected(); affected != 1 {
		return startReservation{}, ErrConflict
	}

	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO charge_command (command_id, stop_command_id, charge_order_id, payment_order_id, order_no, user_id,
		 device_id, port_no, port_code, port_id, owns_port, status, session_id, stop_session_id, charge_mode, quantity,
		 consumer_type, card_number, card_balance_units)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, TRUE, 'pending', ?, ?, ?, ?, ?, ?, ?)`,
		cmdID, stopID, paid.ChargeOrderID, paid.PaymentOrderID, paid.OrderNo,
		paid.UserID, paid.DeviceID, paid.PortNo, portCode, portID,
		hex.EncodeToString(startSess[:]), hex.EncodeToString(stopSess[:]),
		paid.ChargeMode, paid.ChargeQuantity, paid.ConsumerType, paid.CardNumber, paid.CardBalanceUnits,
	)
	if err != nil {
		if isDuplicateKey(err) {
			_ = tx.Rollback()
			if existing, found, kErr := knownStart(ctx, db, paid, wire); kErr != nil {
				return startReservation{}, kErr
			} else if found {
				return existing, nil
			}
			return startReservation{}, ErrConflict
		}
		return startReservation{}, err
	}
	if err := tx.Commit(); err != nil {
		return startReservation{}, err
	}
	committed = true
	return rsv, nil
}

func knownStart(ctx context.Context, db *sql.DB, paid AuthorizedStart, wire dc589.StartCommand) (startReservation, bool, error) {
	var (
		cmdID, status, deviceID               string
		chargeOrderID, paymentOrderID, userID uint64
		portNo, chargeMode, consumerType      uint8
		quantity, balanceUnits                uint16
		cardNumber                            uint32
		sessHex, stopSessHex                  sql.NullString
	)
	err := db.QueryRowContext(
		ctx,
		`SELECT command_id, CAST(status AS CHAR) AS status, charge_order_id, payment_order_id, user_id, device_id,
		 port_no, charge_mode, quantity, consumer_type, card_number, card_balance_units, session_id, stop_session_id
		 FROM charge_command WHERE order_no = ? LIMIT 1`,
		paid.OrderNo,
	).Scan(
		&cmdID, &status, &chargeOrderID, &paymentOrderID, &userID, &deviceID,
		&portNo, &chargeMode, &quantity, &consumerType, &cardNumber, &balanceUnits, &sessHex, &stopSessHex,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return startReservation{}, false, nil
	}
	if err != nil {
		return startReservation{}, false, err
	}
	if chargeOrderID != paid.ChargeOrderID ||
		paymentOrderID != paid.PaymentOrderID ||
		userID != paid.UserID ||
		deviceID != paid.DeviceID ||
		portNo != paid.PortNo ||
		chargeMode != paid.ChargeMode ||
		quantity != paid.ChargeQuantity ||
		consumerType != paid.ConsumerType ||
		cardNumber != paid.CardNumber ||
		balanceUnits != paid.CardBalanceUnits {
		return startReservation{}, false, ErrConflict
	}
	startSess, err := decodeSessionHex(sessHex)
	if err != nil {
		return startReservation{}, false, err
	}
	stopSess, err := decodeSessionHex(stopSessHex)
	if err != nil {
		return startReservation{}, false, err
	}
	rsv, err := buildStartReservation(cmdID, status, startSess, stopSess, wire)
	if err != nil {
		return startReservation{}, false, err
	}
	return rsv, true, nil
}

func decodeSessionHex(encoded sql.NullString) ([6]byte, error) {
	var out [6]byte
	if !encoded.Valid {
		return out, ErrConflict
	}
	b, err := hex.DecodeString(encoded.String)
	if err != nil || len(b) != 6 {
		return out, ErrConflict
	}
	copy(out[:], b)
	return out, nil
}

func buildStartReservation(commandID, status string, startSess, stopSess [6]byte, wire dc589.StartCommand) (startReservation, error) {
	startFrame, err := dc589.StartFrame(startSess, wire)
	if err != nil {
		return startReservation{}, ErrConflict
	}
	stopFrame, err := dc589.StopFrame(stopSess, wire.Port)
	if err != nil {
		return startReservation{}, ErrConflict
	}
	return startReservation{
		commandID: commandID,
		status:    status,
		start:     startFrame,
		stop:      stopFrame,
	}, nil
}

func currentCommandStatus(ctx context.Context, db *sql.DB, id string) (string, error) {
	var status string
	err := db.QueryRowContext(ctx, `SELECT CAST(status AS CHAR) FROM charge_command WHERE command_id = ?`, id).Scan(&status)
	return status, err
}

func prepareCompensation(ctx context.Context, db *sql.DB, id string) (bool, error) {
	res, err := db.ExecContext(
		ctx,
		`UPDATE charge_command SET status = 'stopping', error = 'uncertain TCP write' WHERE command_id = ? AND status = 'sent'`,
		id,
	)
	if err != nil {
		return false, err
	}
	affected, _ := res.RowsAffected()
	return affected == 1, nil
}

func markStopSent(ctx context.Context, db *sql.DB, id string, immediate bool) (bool, error) {
	q := `UPDATE charge_command c JOIN device_port p ON p.id = c.port_id AND p.device_id = c.device_id AND p.port_no = c.port_no
		SET c.status = 'stopping', c.stop_sent_at = UTC_TIMESTAMP(3),
		    c.error = COALESCE(c.error, 'START acknowledgement timed out')
		WHERE c.command_id = ? AND p.current_order_id = c.order_no AND p.status IN ('idle', 'charging')
		  AND (` + startAckOverdueSQL + ` OR (c.status = 'stopping' AND (? OR c.stop_sent_at IS NULL OR c.stop_sent_at < TIMESTAMPADD(SECOND, -10, UTC_TIMESTAMP(3)))))`
	res, err := db.ExecContext(ctx, q, id, immediate)
	if err != nil {
		return false, err
	}
	affected, _ := res.RowsAffected()
	return affected == 1, nil
}
