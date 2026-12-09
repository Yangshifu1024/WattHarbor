package charging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/eventoutbox"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

// ValidateEndResult 校验并截断归一化结束计量时间戳。
func ValidateEndResult(r *EndResult) error {
	zero := pricing.GoZeroTime()
	if r == nil ||
		r.OrderNo == "" ||
		r.DeviceID == "" ||
		r.StartCommandID == "" ||
		r.StopCommandID == "" ||
		r.ChargeOrderID == 0 ||
		r.PortNo == 0 ||
		r.PortID == 0 ||
		r.PortID > math.MaxInt64 ||
		r.Meter.ChargedSeconds > math.MaxInt32 ||
		r.Meter.EndedAt.IsZero() ||
		r.Meter.EndedAt.UTC().Equal(zero) {
		return ErrConflict
	}
	r.Meter.EndedAt = dbtime.UTCMillis(r.Meter.EndedAt)
	for i := range r.Meter.Segments {
		r.Meter.Segments[i].StartedAt = r.Meter.Segments[i].StartedAt.UTC()
		r.Meter.Segments[i].EndedAt = r.Meter.Segments[i].EndedAt.UTC()
	}
	return nil
}

// ApplyEndResult 在 READ COMMITTED 事务中按卡会话->订单加锁并落库结束计量、释放端口占用与写入计费任务/Outbox；精确重放返回 true。
func ApplyEndResult(ctx context.Context, db *sql.DB, res *EndResult) (bool, error) {
	if err := ValidateEndResult(res); err != nil {
		return false, err
	}
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := lockCard(ctx, tx, res.ChargeOrderID); err != nil {
		return false, err
	}
	order, err := lockOrder(ctx, tx, res.ChargeOrderID, res.OrderNo)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrConflict
	}
	if err != nil {
		return false, err
	}
	if order.deviceID != res.DeviceID || order.portNo != res.PortNo {
		return false, ErrConflict
	}

	var prevStop string
	var prevMeterRaw []byte
	recErr := tx.QueryRowContext(
		ctx,
		"SELECT stop_command_id, meter_json FROM charge_end_receipt WHERE charge_order_id = ?",
		res.ChargeOrderID,
	).Scan(&prevStop, &prevMeterRaw)
	if recErr != nil && !errors.Is(recErr, sql.ErrNoRows) {
		return false, recErr
	}
	if recErr == nil {
		curRaw, mErr := json.Marshal(res.Meter)
		if mErr != nil || prevStop != res.StopCommandID || !equalJSONValues(prevMeterRaw, curRaw) {
			return false, ErrConflict
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return true, nil
	}

	if order.businessStatus != "charging" || order.startedAt == nil || res.Meter.EndedAt.Before(*order.startedAt) {
		return false, ErrConflict
	}

	var (
		startCmd     string
		startSuccess bool
		startPortID  sql.NullInt64
	)
	if err := tx.QueryRowContext(
		ctx,
		"SELECT command_id, success, port_id FROM charge_start_receipt WHERE charge_order_id = ?",
		res.ChargeOrderID,
	).Scan(&startCmd, &startSuccess, &startPortID); err != nil {
		return false, ErrConflict
	}
	if startCmd != res.StartCommandID || !startSuccess || !startPortID.Valid || uint64(startPortID.Int64) != res.PortID {
		return false, ErrConflict
	}

	meterRaw, err := json.Marshal(res.Meter)
	if err != nil {
		return false, err
	}
	endedParam := dbtime.FormatMySQLParam(res.Meter.EndedAt)
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO charge_end_receipt (charge_order_id, stop_command_id, meter_json) VALUES (?, ?, ?)",
		res.ChargeOrderID, res.StopCommandID, string(meterRaw),
	); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE card_charge SET active_port = NULL WHERE charge_order_id = ?",
		res.ChargeOrderID,
	); err != nil {
		return false, err
	}

	wh := res.Meter.ChargedWh
	kwh := fmt.Sprintf("%d.%03d0", wh/1000, wh%1000)
	upd, err := tx.ExecContext(
		ctx,
		`UPDATE charge_order SET business_status = 'completed', ended_at = ?, charged_kwh = ?, charged_seconds = ?
		 WHERE id = ? AND order_no = ? AND business_status = 'charging' AND deleted_at IS NULL`,
		endedParam, kwh, res.Meter.ChargedSeconds, res.ChargeOrderID, res.OrderNo,
	)
	if err != nil {
		return false, err
	}
	if aff, _ := upd.RowsAffected(); aff != 1 {
		return false, ErrConflict
	}

	rel, err := tx.ExecContext(
		ctx,
		"DELETE FROM active_port_charge WHERE port_id = ? AND device_id = ? AND port_no = ? AND charge_order_id = ?",
		res.PortID, res.DeviceID, res.PortNo, res.ChargeOrderID,
	)
	if err != nil {
		return false, err
	}
	if aff, _ := rel.RowsAffected(); aff != 1 {
		return false, ErrConflict
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_event_log (charge_order_id, event_id, event, actor, detail, occurred_at)
		 VALUES (?, ?, 'charge_ended', 'gateway', 'device settlement frame accepted', ?)`,
		res.ChargeOrderID, res.StopCommandID, endedParam,
	); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO charge_billing_job (charge_order_id) VALUES (?)",
		res.ChargeOrderID,
	); err != nil {
		return false, err
	}
	if err := eventoutbox.Enqueue(ctx, tx, res.StopCommandID, "charge_ended_stream", res); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return false, nil
}

type endEventPage struct {
	Items       []queuedEndEvent `json:"items"`
	NextAfterID *uint64          `json:"next_after_id"`
}

type queuedEndEvent struct {
	ID      uint64 `json:"id"`
	Payload string `json:"payload"`
}

type commandLookupReply struct {
	Found   bool `json:"found"`
	Command *struct {
		CommandID     string     `json:"command_id"`
		StopCommandID string     `json:"stop_command_id"`
		ChargeOrderID uint64     `json:"charge_order_id"`
		OrderNo       string     `json:"order_no"`
		DeviceID      string     `json:"device_id"`
		PortNo        uint8      `json:"port_no"`
		PortID        *int64     `json:"port_id"`
		Status        string     `json:"status"`
		AckAt         *time.Time `json:"ack_at"`
	} `json:"command"`
}

type frozenDeliveryReply struct {
	Payload string `json:"payload"`
}

type releasePortReply struct {
	Released       bool `json:"released"`
	EventProcessed bool `json:"event_processed"`
}

// SynchronizeEndEvents 从 Gateway 拉取待同步结束事件、收集完整心跳分段、冻结投递并写入 Central 后释放端口占用。
func SynchronizeEndEvents(ctx context.Context, db *sql.DB, gw *serviceclient.Client) error {
	page, err := serviceclient.DoJSON[endEventPage](
		ctx, gw, http.MethodGet,
		[]string{"api", "v1", "internal", "end-events"},
		nil, nil,
	)
	if err != nil {
		return fmt.Errorf("读取待同步结束事件失败: %w", err)
	}
	if len(page.Items) > 50 {
		return errors.New("待同步结束事件超过原有批量")
	}

	var processed []uint64
	failed := 0
	for _, row := range page.Items {
		rel, category, appErr := applyEndEventDelivery(ctx, db, gw, row)
		if appErr == nil {
			if !rel.EventProcessed {
				processed = append(processed, row.ID)
			}
			continue
		}
		failed++
		slog.Debug("结束事件等待重试或核实", "event_id", row.ID, "category", category, "error", appErr)
		DeferSyncDelivery(ctx, gw, "end", strconv.FormatUint(row.ID, 10), category)
	}
	if len(processed) > 0 {
		if _, err := serviceclient.DoJSON[any](
			ctx, gw, http.MethodPost,
			[]string{"api", "v1", "internal", "device-events", "mark-processed"},
			nil, map[string]any{"ids": processed},
		); err != nil {
			return fmt.Errorf("Gateway 标记结束事件失败: %w", err)
		}
	}
	if failed > 0 {
		return fmt.Errorf("结束事件批次有 %d 条等待重试或核实", failed)
	}
	return nil
}

func applyEndEventDelivery(ctx context.Context, db *sql.DB, gw *serviceclient.Client, row queuedEndEvent) (*releasePortReply, string, error) {
	var endEv Event
	if err := json.Unmarshal([]byte(row.Payload), &endEv); err != nil {
		return nil, "invalid", err
	}
	orderID, err := strconv.ParseUint(endEv.OrderNumber, 10, 64)
	if err != nil || orderID == 0 {
		return nil, "invalid", errors.New("invalid order number")
	}
	zero := pricing.GoZeroTime()
	if (endEv.ConsumerType != 2 && endEv.ConsumerType != 3) || endEv.EndedAt.IsZero() || endEv.EndedAt.UTC().Equal(zero) {
		return nil, "invalid", errors.New("invalid consumer type or ended_at")
	}

	lookup, err := serviceclient.DoJSON[commandLookupReply](
		ctx, gw, http.MethodGet,
		[]string{"api", "v1", "internal", "charge-commands", "by-order", strconv.FormatUint(orderID, 10)},
		nil, nil,
	)
	if err != nil {
		return nil, "retry", fmt.Errorf("读取结束事件的启动命令失败: %w", err)
	}
	if !lookup.Found {
		return nil, "dependency", errors.New("missing start command")
	}
	cmd := lookup.Command
	if cmd == nil {
		return nil, "retry", errors.New("Gateway 未返回已找到的启动命令")
	}
	if cmd.PortID == nil || *cmd.PortID <= 0 {
		return nil, "unknown", errors.New("missing port id")
	}
	if cmd.ChargeOrderID != orderID || cmd.DeviceID != endEv.DeviceID || cmd.PortNo != endEv.Port || cmd.Status != "acked" {
		return nil, "unknown", errors.New("start command mismatch")
	}

	segs, paged, err := readEndSegments(ctx, gw, cmd.AckAt, row.ID, &endEv)
	if err != nil {
		return nil, "retry", err
	}
	candidate := EndResult{
		OrderNo:        cmd.OrderNo,
		ChargeOrderID:  orderID,
		StartCommandID: cmd.CommandID,
		StopCommandID:  cmd.StopCommandID,
		DeviceID:       endEv.DeviceID,
		PortNo:         endEv.Port,
		PortID:         uint64(*cmd.PortID),
		Meter: EndMeter{
			Segments:       segs,
			ChargedWh:      endEv.EnergyWh,
			ChargedSeconds: endEv.ChargedSeconds,
			EndedAt:        endEv.EndedAt,
			StopReason:     endEv.StopReason,
		},
	}
	frozenRes, err := freezeEndDelivery(ctx, gw, row.ID, candidate, paged)
	if err != nil {
		return nil, "retry", err
	}
	if err := ValidateEndResult(frozenRes); err != nil {
		return nil, "retry", err
	}
	if _, err := ApplyEndResult(ctx, db, frozenRes); err != nil {
		return nil, "retry", fmt.Errorf("Central 保存结束回执失败: %w", err)
	}
	rel, err := serviceclient.DoJSON[releasePortReply](
		ctx, gw, http.MethodPost,
		[]string{"api", "v1", "internal", "ports", "release"},
		nil, map[string]any{
			"device_event_id": row.ID,
			"port_id":         frozenRes.PortID,
			"order_no":        frozenRes.OrderNo,
		},
	)
	if err != nil {
		return nil, "retry", fmt.Errorf("Gateway 释放结束端口失败: %w", err)
	}
	if !rel.Released {
		return nil, "retry", errors.New("Gateway 未确认端口释放")
	}
	return &rel, "", nil
}

func readEndSegments(ctx context.Context, gw *serviceclient.Client, ack *time.Time, eventID uint64, endEv *Event) ([]pricing.MeterSegment, bool, error) {
	zero := pricing.GoZeroTime()
	if ack == nil || endEv.StartedAt.IsZero() || endEv.StartedAt.UTC().Equal(zero) {
		return nil, false, nil
	}
	ackUTC := ack.UTC()
	endRecvUTC := endEv.ReceivedAt.UTC()
	meter, meterOK := NewMeasurementsForEnd(ackUTC, endEv)
	var after uint64
	count := 0
	for {
		q := url.Values{}
		q.Set("ack_at", ackUTC.Format(time.RFC3339Nano))
		q.Set("end_at", endRecvUTC.Format(time.RFC3339Nano))
		q.Set("end_id", strconv.FormatUint(eventID, 10))
		q.Set("after_id", strconv.FormatUint(after, 10))
		page, err := serviceclient.DoJSON[endEventPage](
			ctx, gw, http.MethodGet,
			[]string{"api", "v1", "internal", "devices", endEv.DeviceID, "meter-samples"},
			q, nil,
		)
		if err != nil {
			return nil, false, fmt.Errorf("读取设备会话的计量样本失败: %w", err)
		}
		count += len(page.Items)
		paged := page.NextAfterID != nil
		if !paged && after != 0 {
			return nil, false, errors.New("计量分页能力在读取期间改变")
		}
		if count > MaxSessionSamples || (!paged && count > MaxPageSamples) {
			return nil, paged, nil
		}
		last := after
		for _, item := range page.Items {
			if item.ID <= last || item.ID > eventID {
				return nil, paged, errors.New("计量页包含越界或乱序的事件")
			}
			last = item.ID
			var sample Event
			if err := json.Unmarshal([]byte(item.Payload), &sample); err != nil {
				return nil, paged, fmt.Errorf("解码设备会话的计量样本失败: %w", err)
			}
			if meterOK && !meter.Push(&sample) {
				meterOK = false
			}
		}
		if page.NextAfterID != nil && *page.NextAfterID != 0 {
			next := *page.NextAfterID
			if next != last || next <= after {
				return nil, paged, errors.New("计量游标未前进")
			}
			after = next
			continue
		}
		if !meterOK {
			return nil, paged, nil
		}
		segs, _ := meter.Finish()
		return segs, paged, nil
	}
}

func freezeEndDelivery(ctx context.Context, gw *serviceclient.Client, eventID uint64, candidate EndResult, paged bool) (*EndResult, error) {
	raw, err := json.Marshal(candidate)
	if err != nil {
		return nil, err
	}
	if !paged && len([]rune(string(raw))) > 65_535 {
		candidate.Meter.Segments = nil
		raw, err = json.Marshal(candidate)
		if err != nil {
			return nil, err
		}
	}
	frozen, err := serviceclient.DoJSON[frozenDeliveryReply](
		ctx, gw, http.MethodPost,
		[]string{"api", "v1", "internal", "charge-end-deliveries", "freeze"},
		nil, map[string]any{
			"device_event_id": eventID,
			"charge_order_id": candidate.ChargeOrderID,
			"payload":         string(raw),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("Gateway 冻结结束证据失败: %w", err)
	}
	var res EndResult
	if err := json.Unmarshal([]byte(frozen.Payload), &res); err != nil {
		return nil, fmt.Errorf("读取冻结的结束证据失败: %w", err)
	}
	return &res, nil
}
