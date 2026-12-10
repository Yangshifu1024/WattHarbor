package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"wattharbor/internal/gateway/eventout"
	"wattharbor/internal/protocol/dc589"
)

// Register 验证板号归属、设备及 dc589 厂商启用状态并提交首次注册及最近在线时间。
// 当设备不存在、已删除、被禁用或非 dc589 适配器时返回 (false, false, nil)；否则返回 (charging, true, nil)。
func Register(ctx context.Context, db *sql.DB, reg dc589.Registration) (charging bool, ok bool, err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var id uint64
	err = tx.QueryRowContext(
		ctx,
		`SELECT d.id FROM device AS d JOIN vendor AS v ON v.id = d.vendor_id
		 WHERE d.live_device_id = ? AND d.status = 'enabled' AND v.adapter_class = 'dc589'
		 AND v.status = 'enabled' AND v.deleted_at IS NULL FOR UPDATE`,
		reg.BoardID,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("核验设备开通状态: %w", err)
	}

	at := mysqlTime(time.Now().UTC())
	ver := fmt.Sprintf("%s:%d", strings.ToValidUTF8(string(reg.SoftwareID[:]), string(utf8.RuneError)), reg.SoftwareVersion)
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE device SET firmware_version = ?, registered_at = COALESCE(registered_at, ?),
		 last_seen_at = GREATEST(COALESCE(last_seen_at, ?), ?) WHERE id = ?`,
		ver, at, at, at, id,
	); err != nil {
		return false, false, fmt.Errorf("保存设备注册: %w", err)
	}

	var ch int64
	if err := tx.QueryRowContext(
		ctx,
		`SELECT CAST(EXISTS(SELECT 1 FROM device_port WHERE device_id = ?
		 AND status = 'charging' AND deleted_at IS NULL) AS SIGNED)`,
		reg.BoardID,
	).Scan(&ch); err != nil {
		return false, false, fmt.Errorf("查询在充端口: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	return ch != 0, true, nil
}

// EventKind 定义网关接入阶段持久化的设备事件类别。
type EventKind uint8

const (
	EventHeartbeat EventKind = iota
	EventClock
	EventConfiguration
	EventRemote
	EventBand
	EventFault
	EventStart
	EventStop
	EventEnd
	EventCard
)

// Event 描述一条待原子写入 device_event 与设备 Outbox 的协议事件。
type Event struct {
	Kind      EventKind
	Heartbeat *dc589.Heartbeat
	Code      uint8
	Port      uint8
	EventUUID string
	Meter     *dc589.PortMeter
	End       *dc589.EndReport
	CardNo    uint32
	CardPort  *uint8
}

// deviceEventKey 保持已发布的资金帧哈希，配置与校时帧按各自序号口径区分。
func deviceEventKey(device, eventType string, frame dc589.Frame, ev Event, received string) string {
	switch ev.Kind {
	// EventCard（刷卡与余额查询）有意使用每帧独立 EventUUID 而不走载荷摘要去重：
	// DC589 刷卡帧不含事件序号，载荷或时间窗去重会误伤合法的“移开后同卡重刷加时”；
	// 防重复扣款以设备固件保证“一次放卡只上报一次”为验收前提。
	// EventBand 遥测同样按每帧独立事件落库。
	case EventBand, EventCard:
		return ev.EventUUID
	default:
		h := sha256.New()
		h.Write([]byte("dc589\x00"))
		h.Write([]byte(device))
		h.Write([]byte{0})
		h.Write([]byte(eventType))
		// 配置事件的类别包含多个指令，帧会话号相同也必须保留各指令的回执。
		if ev.Kind == EventClock || ev.Kind == EventConfiguration {
			h.Write([]byte{frame.Command})
		}
		h.Write(frame.Session[:])
		h.Write(frame.Data)
		// 校时与零会话号配置帧没有事件序号，重复载荷可能来自不同上报。
		if ev.Kind == EventHeartbeat || ev.Kind == EventClock ||
			(ev.Kind == EventConfiguration && frame.Session == ([6]byte{})) {
			h.Write([]byte{0})
			h.Write([]byte(received))
		}
		if ev.Kind == EventFault {
			h.Write([]byte(received))
		}
		return hex.EncodeToString(h.Sum(nil))
	}

}

// RecordEvent 按既定幂等键与事件 JSON 格式持久化设备事件和 Outbox（及关联状态/过程采样），提交后方可应答设备。
func RecordEvent(ctx context.Context, db *sql.DB, ob eventout.Table, device string, frame dc589.Frame, ev Event, now time.Time) ([]Snapshot, error) {
	nowUTC := now.UTC()
	received := nowUTC.Format(time.RFC3339Nano)
	var eventType string
	var portNo uint8

	switch ev.Kind {
	case EventHeartbeat:
		eventType = "heartbeat"
	case EventClock:
		eventType = "time_sync"
	case EventConfiguration:
		eventType = "config_result"
	case EventRemote:
		eventType = "remote_result"
	case EventBand:
		eventType = "telemetry"
		if ev.Meter != nil {
			portNo = ev.Meter.Port
		}
	case EventFault:
		eventType = "fault"
		portNo = ev.Port
	case EventStart:
		eventType = "start_result"
		portNo = ev.Port
	case EventStop:
		eventType = "stop_result"
		portNo = ev.Port
	case EventEnd:
		eventType = "charge_end"
		if ev.End != nil {
			portNo = ev.End.Port
		}
	case EventCard:
		if ev.CardPort != nil {
			eventType = "card_swipe"
			portNo = *ev.CardPort
		} else {
			eventType = "card_balance_query"
		}
	default:
		return nil, fmt.Errorf("未知设备事件类型: %d", ev.Kind)
	}

	key := deviceEventKey(device, eventType, frame, ev, received)

	dataObj := buildEventJSON(device, frame, eventType, received, ev)
	dataBytes, err := json.Marshal(dataObj)
	if err != nil {
		return nil, err
	}
	envelopeBytes, err := json.Marshal(map[string]any{
		"event_id":    key,
		"event_type":  eventType,
		"source":      "gateway",
		"occurred_at": received,
		"data":        dataObj,
	})
	if err != nil {
		return nil, err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	at := mysqlTime(nowUTC)
	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO device_event (event_key, protocol_name, device_id, event_type, port_no, event_json, received_at)
		 VALUES (?, 'dc589', ?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE event_key = event_key`,
		key, device, eventType, portNo, string(dataBytes), at,
	)
	if err != nil {
		return nil, fmt.Errorf("持久化设备事件: %w", err)
	}
	inserted, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}

	if ev.Kind == EventCard {
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO card_event_delivery (event_key) VALUES (?) ON DUPLICATE KEY UPDATE event_key = event_key`,
			key,
		); err != nil {
			return nil, fmt.Errorf("登记刷卡投递: %w", err)
		}
	}

	table := ob.Name()
	if _, err := tx.ExecContext(
		ctx,
		fmt.Sprintf(
			`INSERT INTO %s (event_id, stream, envelope_json)
			 VALUES (?, 'device_event_stream', ?) ON DUPLICATE KEY UPDATE event_id = event_id`,
			table,
		),
		key, string(envelopeBytes),
	); err != nil {
		return nil, fmt.Errorf("写入设备 Outbox: %w", err)
	}

	newReceipt := inserted == 1
	if newReceipt {
		switch ev.Kind {
		case EventStart:
			if err := applyStartReceipt(ctx, tx, device, ev.Port, frame.Session, ev.Code, at); err != nil {
				return nil, fmt.Errorf("应用启动回执: %w", err)
			}
		case EventStop:
			if err := applyStopReceipt(ctx, tx, device, ev.Port, frame.Session, ev.Code, at); err != nil {
				return nil, fmt.Errorf("应用停止回执: %w", err)
			}
		case EventEnd, EventBand:
			var devID uint64
			if err := tx.QueryRowContext(
				ctx,
				`SELECT id FROM device WHERE live_device_id = ? FOR UPDATE`,
				device,
			).Scan(&devID); err != nil {
				return nil, fmt.Errorf("核验充电报告的设备: %w", err)
			}
		}
	}

	var snapshots []Snapshot
	if ev.Kind == EventHeartbeat && ev.Heartbeat != nil {
		if err := persistHeartbeat(ctx, tx, device, ev.Heartbeat, at, newReceipt); err != nil {
			return nil, err
		}
		if newReceipt && ev.Heartbeat.Telemetry != nil && len(ev.Heartbeat.Telemetry.Meters) > 0 {
			snapshots, err = insertProcessSamples(ctx, tx, key, device, ev.Heartbeat.Signal, at, *ev.Heartbeat.Telemetry)
			if err != nil {
				return nil, fmt.Errorf("保存订单充电过程: %w", err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return snapshots, nil
}

func buildEventJSON(device string, frame dc589.Frame, eventType, received string, ev Event) map[string]any {
	sessionArr := [6]uint16{}
	for i, b := range frame.Session {
		sessionArr[i] = uint16(b)
	}
	data := map[string]any{
		"Protocol":   "dc589",
		"DeviceID":   device,
		"Type":       eventType,
		"Port":       0,
		"ReceivedAt": received,
		"SessionID":  sessionArr,
		"RawPayload": base64.StdEncoding.EncodeToString(frame.Data),
	}
	switch ev.Kind {
	case EventHeartbeat:
		hb := ev.Heartbeat
		data["Signal"] = hb.Signal
		if hb.Telemetry != nil {
			sample := hb.Telemetry
			data["DeviceStatus"] = sample.Device.Status
			data["VoltageV"] = sample.Device.VoltageV
			data["TemperatureC"] = sample.Device.TemperatureC
			data["PortStates"] = base64.StdEncoding.EncodeToString(sample.PortStates)
			if len(sample.Meters) > 0 {
				meters := make([]map[string]any, 0, len(sample.Meters))
				for _, m := range sample.Meters {
					meters = append(meters, meterJSON(m))
				}
				data["ChargingPorts"] = meters
			}
		}
	case EventConfiguration:
		data["Signal"] = frame.Command
		data["ResultCode"] = ev.Code
	case EventRemote:
		data["ResultCode"] = ev.Code
	case EventBand:
		if ev.Meter != nil {
			data["Port"] = ev.Meter.Port
			data["PowerDeciWatts"] = ev.Meter.PowerDeciwatts
			data["ChargingPorts"] = []map[string]any{meterJSON(*ev.Meter)}
		}
	case EventFault:
		data["Port"] = ev.Port
		data["FaultCode"] = ev.Code
	case EventStart, EventStop:
		data["Port"] = ev.Port
		data["ResultCode"] = ev.Code
	case EventEnd:
		r := ev.End
		data["Port"] = r.Port
		data["OrderNumber"] = r.Order
		data["EnergyMilliKWh"] = r.ChargedWh
		data["ChargedSeconds"] = r.ChargedSeconds
		data["StartedAt"] = r.StartedAt.In(dc589.BeijingLocation).Format(time.RFC3339)
		data["EndedAt"] = r.EndedAt.In(dc589.BeijingLocation).Format(time.RFC3339)
		data["PowerDeciWatts"] = r.PowerDeciwatts
		data["StopReason"] = r.StopReason
		data["ConsumerType"] = r.Consumer
	case EventCard:
		data["EventID"] = ev.EventUUID
		data["CardNumber"] = ev.CardNo
		if ev.CardPort != nil {
			data["Port"] = *ev.CardPort
		} else {
			data["Port"] = 0
		}
	}
	return data
}

func meterJSON(m dc589.PortMeter) map[string]any {
	return map[string]any{
		"Port":           m.Port,
		"RemainingSecs":  m.RemainingSeconds,
		"ChargedSeconds": m.ChargedSeconds,
		"RemainingMWh":   uint32(m.RemainingWh) * 1000,
		"ChargedMWh":     uint32(m.ChargedWh) * 1000,
		"PowerDeciWatts": m.PowerDeciwatts,
	}
}

func persistHeartbeat(ctx context.Context, tx *sql.Tx, device string, hb *dc589.Heartbeat, at time.Time, newReceipt bool) error {
	var id uint64
	err := tx.QueryRowContext(
		ctx,
		`SELECT id FROM device WHERE live_device_id = ? FOR UPDATE`,
		device,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		if newReceipt {
			return errors.New("心跳设备已软删除")
		}
		return nil
	}
	if err != nil {
		return err
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE device SET last_seen_at = GREATEST(COALESCE(last_seen_at, ?), ?),
		 last_heartbeat_at = GREATEST(COALESCE(last_heartbeat_at, ?), ?) WHERE id = ?`,
		at, at, at, at, id,
	); err != nil {
		return err
	}
	if !newReceipt {
		return nil
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE device SET signal_strength = ?, signal_at = ?
		 WHERE id = ? AND (signal_at IS NULL OR signal_at < ?)`,
		hb.Signal, at, id, at,
	); err != nil {
		return err
	}

	if hb.Telemetry != nil && len(hb.Telemetry.PortStates) > 0 {
		var sb strings.Builder
		args := make([]any, 0, len(hb.Telemetry.PortStates)*2+4)
		sb.WriteString("UPDATE device_port SET reported_status = CASE port_no")
		for idx, st := range hb.Telemetry.PortStates {
			sb.WriteString(" WHEN ? THEN ?")
			args = append(args, uint8(idx+1), st)
		}
		sb.WriteString(" END, reported_status_at = ? WHERE device_id = ? AND port_no BETWEEN 1 AND ? AND deleted_at IS NULL AND (reported_status_at IS NULL OR reported_status_at < ?)")
		args = append(args, at, device, uint8(len(hb.Telemetry.PortStates)), at)
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

// SessionAudit 记录单条设备 TCP 会话的起止时间、对端地址及载荷/帧数统计。
type SessionAudit struct {
	ID         [6]byte
	Remote     string
	Started    time.Time
	LastActive time.Time
	BytesIn    uint64
	BytesOut   uint64
	FramesIn   uint64
	FramesOut  uint64
}

// RecordSession 幂等写入 device_session 审计记录。
func RecordSession(ctx context.Context, db *sql.DB, device string, audit SessionAudit, reason string) error {
	started := mysqlTime(audit.Started)
	ended := mysqlTime(time.Now().UTC())
	_, err := db.ExecContext(
		ctx,
		`INSERT INTO device_session
		 (session_id, device_id, protocol, remote_addr, started_at, last_active_at, ended_at,
		  close_reason, bytes_in, bytes_out, frames_in, frames_out)
		 VALUES (?, ?, 'tcp', ?, ?, ?, ?, ?, ?, ?, ?, ?) AS closing
		 ON DUPLICATE KEY UPDATE last_active_at = closing.last_active_at, ended_at = closing.ended_at,
		 close_reason = closing.close_reason, bytes_in = closing.bytes_in, bytes_out = closing.bytes_out,
		 frames_in = closing.frames_in, frames_out = closing.frames_out`,
		hex.EncodeToString(audit.ID[:]), device, audit.Remote, started, mysqlTime(audit.LastActive),
		ended, reason, audit.BytesIn, audit.BytesOut, audit.FramesIn, audit.FramesOut,
	)
	if err != nil {
		return fmt.Errorf("写入设备会话审计: %w", err)
	}
	return nil
}

func mysqlTime(t time.Time) time.Time {
	return t.UTC().Truncate(time.Millisecond)
}
