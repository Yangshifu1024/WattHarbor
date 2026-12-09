package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"wattharbor/internal/protocol/dc589"
)

// insertProcessSamples 在设备事件事务内按端口顺序加锁后，把本帧携带计量的已确认在充端口写入 charge_process。
// 严禁在此锁定 charge_command，避免与启动回执先锁命令再锁端口的锁序形成死锁。
func insertProcessSamples(ctx context.Context, tx *sql.Tx, key, board string, signal uint8, at time.Time, telemetry dc589.HeartbeatTelemetry) ([]Snapshot, error) {
	if len(telemetry.Meters) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(telemetry.Meters))
	portArgs := make([]any, 0, 1+len(telemetry.Meters))
	portArgs = append(portArgs, board)
	for i, m := range telemetry.Meters {
		placeholders[i] = "?"
		portArgs = append(portArgs, m.Port)
	}
	inClause := strings.Join(placeholders, ", ")

	// 1. 按端口号升序锁定涉及到的端口记录。
	lockSQL := fmt.Sprintf("SELECT id FROM device_port WHERE device_id = ? AND port_no IN (%s) AND deleted_at IS NULL ORDER BY port_no FOR UPDATE", inClause)
	if err := func() error {
		rows, err := tx.QueryContext(ctx, lockSQL, portArgs...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id uint64
			if err := rows.Scan(&id); err != nil {
				return err
			}
		}
		return rows.Err()
	}(); err != nil {
		return nil, err
	}

	// 2. 查询已确认占用且 ack_at 不晚于当前采样时刻的订单与端口匹配关系。
	ownArgs := append([]any{}, portArgs...)
	ownArgs = append(ownArgs, at)
	ownSQL := fmt.Sprintf(
		`SELECT c.charge_order_id, c.order_no, p.port_no FROM device_port AS p
		 JOIN charge_command AS c ON c.order_no = p.current_order_id AND c.device_id = p.device_id
		   AND c.port_no = p.port_no AND c.port_id = p.id
		 WHERE p.device_id = ? AND p.port_no IN (%s) AND p.deleted_at IS NULL
		   AND p.status = 'charging' AND c.status = 'acked' AND c.ack_at <= ?`,
		inClause,
	)
	type ownedSession struct {
		orderID uint64
		orderNo string
		portNo  uint8
	}
	var sessions []ownedSession
	if err := func() error {
		ownRows, err := tx.QueryContext(ctx, ownSQL, ownArgs...)
		if err != nil {
			return err
		}
		defer func() { _ = ownRows.Close() }()
		for ownRows.Next() {
			var s ownedSession
			if err := ownRows.Scan(&s.orderID, &s.orderNo, &s.portNo); err != nil {
				return err
			}
			sessions = append(sessions, s)
		}
		return ownRows.Err()
	}(); err != nil {
		return nil, err
	}

	if len(sessions) == 0 {
		return nil, nil
	}

	meterByPort := make(map[uint8]dc589.PortMeter, len(telemetry.Meters))
	for _, m := range telemetry.Meters {
		meterByPort[m.Port] = m
	}

	valuePlaceholders := make([]string, 0, len(sessions))
	insertArgs := make([]any, 0, len(sessions)*16)
	latest := make([]Snapshot, 0, len(sessions))

	for _, s := range sessions {
		meter := meterByPort[s.portNo]
		powerDeciwatts := uint32(meter.PowerDeciwatts)
		chargedMwh := uint32(meter.ChargedWh) * 1000
		remainingMwh := uint32(meter.RemainingWh) * 1000
		var portStatus any
		if int(s.portNo) <= len(telemetry.PortStates) {
			portStatus = telemetry.PortStates[s.portNo-1]
		}
		valuePlaceholders = append(valuePlaceholders, "(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)")
		insertArgs = append(insertArgs,
			key, s.orderID, s.orderNo, board, s.portNo, at,
			powerDeciwatts, meter.ChargedSeconds, meter.RemainingSeconds, chargedMwh, remainingMwh,
			signal, portStatus, telemetry.Device.VoltageV, telemetry.Device.TemperatureC, telemetry.Device.Status,
		)
		latest = append(latest, Snapshot{
			Board:          board,
			Port:           s.portNo,
			OrderID:        s.orderID,
			OrderNo:        s.orderNo,
			At:             at.UTC(),
			PowerDeciwatts: powerDeciwatts,
			ChargedMwh:     chargedMwh,
			VoltageV:       telemetry.Device.VoltageV,
			TemperatureC:   telemetry.Device.TemperatureC,
		})
	}

	insertSQL := fmt.Sprintf(
		`INSERT INTO charge_process (event_key, charge_order_id, order_no, device_id, port_no, ts,
		 power_deciwatts, charged_seconds, remaining_seconds, charged_mwh, remaining_mwh,
		 signal_strength, port_status, voltage_v, temperature_c, device_status)
		 VALUES %s ON DUPLICATE KEY UPDATE event_key = event_key`,
		strings.Join(valuePlaceholders, ", "),
	)
	if _, err := tx.ExecContext(ctx, insertSQL, insertArgs...); err != nil {
		return nil, err
	}
	return latest, nil
}
