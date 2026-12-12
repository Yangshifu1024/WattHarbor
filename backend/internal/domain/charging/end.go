package charging

import (
	"bytes"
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

	"go.laravel.com/db"

	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/outbox"
	"wattharbor/internal/platform/serviceclient"
)

type endReceiptEntity struct {
	StopCommandID string `db:"stop_command_id"`
	MeterJSON     []byte `db:"meter_json"`
}

type startReceiptCheckEntity struct {
	CommandID string        `db:"command_id"`
	Success   bool          `db:"success"`
	PortID    sql.NullInt64 `db:"port_id"`
}

// ValidateEndResult 校验并截断归一化结束计量时间戳。
func ValidateEndResult(r *EndReply) error {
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
func ApplyEndResult(ctx context.Context, sqlDB *sql.DB, res *EndReply) (bool, error) {
	if err := ValidateEndResult(res); err != nil {
		return false, err
	}
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return false, err
	}
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (bool, error) {
		if err := lockCardCtx(ctx, res.ChargeOrderID); err != nil {
			return false, err
		}
		order, err := lockOrderCtx(ctx, res.ChargeOrderID, res.OrderNo)
		if db.IsNotFound(err) {
			return false, ErrConflict
		}
		if err != nil {
			return false, err
		}
		if order.deviceID != res.DeviceID || order.portNo != res.PortNo {
			return false, ErrConflict
		}
		if order.startedAt != nil && res.Meter.EndedAt.Before(*order.startedAt) &&
			res.Meter.EndedAt.Equal(order.startedAt.Truncate(time.Second)) {
			// DC589 结束时间仅到秒，同秒的毫秒级启动回执不代表设备结束时间倒退。
			// 统一回执与订单结束时间，保证重放比较及计费源读取使用同一口径。
			normalized := *res
			normalized.Meter.EndedAt = *order.startedAt
			res = &normalized
		}

		prev, recErr := db.Table("charge_end_receipt").
			Select("stop_command_id", "meter_json").
			WhereEq("charge_order_id", res.ChargeOrderID).
			First[endReceiptEntity](ctx)
		if recErr != nil && !db.IsNotFound(recErr) {
			return false, recErr
		}
		if recErr == nil {
			curRaw, mErr := json.Marshal(res.Meter)
			if mErr != nil || prev.StopCommandID != res.StopCommandID || !equalJSONValues(prev.MeterJSON, curRaw) {
				return false, ErrConflict
			}
			return true, nil
		}

		if order.businessStatus != "charging" || order.startedAt == nil || res.Meter.EndedAt.Before(*order.startedAt) {
			return false, ErrConflict
		}

		sr, err := db.Table("charge_start_receipt").
			Select("command_id", "success", "port_id").
			WhereEq("charge_order_id", res.ChargeOrderID).
			First[startReceiptCheckEntity](ctx)
		if err != nil {
			return false, ErrConflict
		}
		if sr.CommandID != res.StartCommandID || !sr.Success || !sr.PortID.Valid || uint64(sr.PortID.Int64) != res.PortID {
			return false, ErrConflict
		}

		meterRaw, err := json.Marshal(res.Meter)
		if err != nil {
			return false, err
		}
		endedParam := dbtime.FormatMySQLParam(res.Meter.EndedAt)
		if err := db.Table("charge_end_receipt").Insert(ctx, db.Values{
			"charge_order_id": res.ChargeOrderID,
			"stop_command_id": res.StopCommandID,
			"meter_json":      string(meterRaw),
		}); err != nil {
			return false, err
		}
		if _, err := db.Table("card_charge").WhereEq("charge_order_id", res.ChargeOrderID).Update(ctx, db.Values{
			"active_port": nil,
		}); err != nil {
			return false, err
		}

		wh := res.Meter.ChargedWh
		kwh := fmt.Sprintf("%d.%03d0", wh/1000, wh%1000)
		aff, err := db.Table("charge_order").
			WhereEq("id", res.ChargeOrderID).
			WhereEq("order_no", res.OrderNo).
			WhereEq("business_status", "charging").
			WhereNull("deleted_at").
			Update(ctx, db.Values{
				"business_status": "completed",
				"ended_at":        endedParam,
				"charged_kwh":     kwh,
				"charged_seconds": res.Meter.ChargedSeconds,
			})
		if err != nil {
			return false, err
		}
		if aff != 1 {
			return false, ErrConflict
		}

		relAff, err := db.Table("active_port_charge").
			WhereEq("port_id", res.PortID).
			WhereEq("device_id", res.DeviceID).
			WhereEq("port_no", res.PortNo).
			WhereEq("charge_order_id", res.ChargeOrderID).
			Delete(ctx)
		if err != nil {
			return false, err
		}
		if relAff != 1 {
			return false, ErrConflict
		}

		if err := db.Table("charge_event_log").Insert(ctx, db.Values{
			"charge_order_id": res.ChargeOrderID,
			"event_id":        res.StopCommandID,
			"event":           "charge_ended",
			"actor":           "gateway",
			"detail":          "device settlement frame accepted",
			"occurred_at":     endedParam,
		}); err != nil {
			return false, err
		}
		if err := db.Table("charge_billing_job").Insert(ctx, db.Values{
			"charge_order_id": res.ChargeOrderID,
		}); err != nil {
			return false, err
		}
		if err := outbox.EnqueueCtx(ctx, res.StopCommandID, "charge_ended_stream", res); err != nil {
			return false, err
		}
		return false, nil
	})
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

// endEventConfirmCode 与 Gateway 端口释放在确认写入失败时返回的业务码 5008 一致。
const endEventConfirmCode int64 = 5008

// endEventReleaseRetryCode 表示 Gateway 已响应一次可重试的端口释放失败。
const endEventReleaseRetryCode int64 = 5003

// errEndEventConfirm 表示释放事务里的结束事件确认没有写入。该错误使本轮失败，不按业务推迟吞掉。
var errEndEventConfirm = errors.New("结束事件确认写入失败")

var errEndEventGateway = errors.New("结束事件 Gateway 请求失败")

func endGatewayCallError(operation string, err error) error {
	var status *serviceclient.HTTPStatusError
	if errors.As(err, &status) && (status.StatusCode == http.StatusBadRequest || status.StatusCode == http.StatusConflict) {
		return fmt.Errorf("%s: %w", operation, err)
	}
	return fmt.Errorf("%w: %s: %w", errEndEventGateway, operation, err)
}

// SynchronizeEndEvents 从 Gateway 拉取待同步结束事件、收集完整心跳分段、冻结投递并写入 Central 后释放端口占用。
// 业务退避经 Gateway 确认后允许本轮成功。Gateway 通信、退避或确认失败时，处理剩余事件后返回错误。
func SynchronizeEndEvents(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client) error {
	return synchronizeEndEvents(ctx, sqlDB, gw, applyEndEventDelivery)
}

func synchronizeEndEvents(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, apply func(context.Context, *sql.DB, *serviceclient.Client, queuedEndEvent) (*releasePortReply, string, error)) error {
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

	var pendingMark []uint64
	var roundErrors []error
	deferred := 0
	for _, row := range page.Items {
		rel, category, appErr := apply(ctx, sqlDB, gw, row)
		if appErr == nil {
			if rel != nil && !rel.EventProcessed {
				pendingMark = append(pendingMark, row.ID)
			}
			continue
		}
		if errors.Is(appErr, errEndEventConfirm) {
			roundErrors = append(roundErrors, fmt.Errorf("结束事件 %d: %w", row.ID, appErr))
			continue
		}
		if errors.Is(appErr, errEndEventGateway) {
			roundErrors = append(roundErrors, fmt.Errorf("结束事件 %d: %w", row.ID, appErr))
		}
		slog.Debug("结束事件等待重试或核实", "event_id", row.ID, "category", category, "error", appErr)
		if err := DeferSyncDelivery(ctx, gw, "end", strconv.FormatUint(row.ID, 10), category); err != nil {
			roundErrors = append(roundErrors, fmt.Errorf("退避结束事件 %d 失败: %w", row.ID, err))
			continue
		}
		deferred++
	}
	if len(pendingMark) > 0 {
		if _, err := serviceclient.DoJSON[any](
			ctx, gw, http.MethodPost,
			[]string{"api", "v1", "internal", "device-events", "mark-processed"},
			nil, map[string]any{"ids": pendingMark},
		); err != nil {
			roundErrors = append(roundErrors, fmt.Errorf("Gateway 标记结束事件失败: %w", err))
		}
	}
	if deferred > 0 {
		slog.Info("结束事件有条目推迟到后续轮次", "deferred", deferred, "pending_mark", len(pendingMark))
	}
	return errors.Join(roundErrors...)
}

func applyEndEventDelivery(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, row queuedEndEvent) (*releasePortReply, string, error) {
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
		return nil, "retry", endGatewayCallError("读取结束事件的启动命令失败", err)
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

	evidence, err := readEndSegments(ctx, gw, cmd.AckAt, row.ID, &endEv)
	if err != nil {
		return nil, "retry", err
	}
	candidate := EndReply{
		OrderNo:        cmd.OrderNo,
		ChargeOrderID:  orderID,
		StartCommandID: cmd.CommandID,
		StopCommandID:  cmd.StopCommandID,
		DeviceID:       endEv.DeviceID,
		PortNo:         endEv.Port,
		PortID:         uint64(*cmd.PortID),
		Meter: EndMeter{
			Segments:       evidence.segments,
			ChargedWh:      endEv.EnergyWh,
			ChargedSeconds: endEv.ChargedSeconds,
			EndedAt:        endEv.EndedAt,
			StopReason:     endEv.StopReason,
			EnergySuspect:  evidence.energySuspect,
		},
	}
	frozenRes, err := freezeEndDelivery(ctx, gw, row.ID, candidate, evidence.paged)
	if err != nil {
		return nil, "retry", err
	}
	if err := ValidateEndResult(frozenRes); err != nil {
		return nil, "retry", err
	}
	if _, err := ApplyEndResult(ctx, sqlDB, frozenRes); err != nil {
		return nil, "retry", fmt.Errorf("Central 保存结束回执失败: %w", err)
	}
	rel, err := releaseSettledPort(ctx, gw, row.ID, frozenRes.PortID, frozenRes.OrderNo)
	if err != nil {
		if errors.Is(err, errEndEventConfirm) {
			return nil, "confirm", err
		}
		return nil, "retry", err
	}
	if rel == nil || !rel.Released {
		return nil, "retry", errors.New("Gateway 未确认端口释放")
	}
	return rel, "", nil
}

func releaseSettledPort(ctx context.Context, gw *serviceclient.Client, eventID, portID uint64, orderNo string) (*releasePortReply, error) {
	const operation = "Gateway 释放结束端口失败"
	raw, err := json.Marshal(map[string]any{
		"device_event_id": eventID,
		"port_id":         portID,
		"order_no":        orderNo,
	})
	if err != nil {
		return nil, err
	}
	req, err := gw.BuildRequest(ctx, http.MethodPost, []string{"api", "v1", "internal", "ports", "release"}, nil, bytes.NewReader(raw))
	if err != nil {
		return nil, endGatewayCallError(operation, err)
	}
	resp, err := gw.Send(req)
	if err != nil {
		return nil, endGatewayCallError(operation, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		reply, err := serviceclient.BoundedJSON[releasePortReply](resp, resp.StatusCode, 1<<20)
		if err != nil {
			return nil, endGatewayCallError(operation, err)
		}
		return &reply, nil
	}
	env, decErr := serviceclient.BoundedDecode[struct {
		Code int64 `json:"code"`
	}](resp, 1<<20)
	statusErr := &serviceclient.HTTPStatusError{StatusCode: resp.StatusCode}
	if decErr == nil {
		switch env.Code {
		case endEventConfirmCode:
			return nil, errEndEventConfirm
		case endEventReleaseRetryCode:
			return nil, fmt.Errorf("%s: %w", operation, statusErr)
		}
	}
	return nil, endGatewayCallError(operation, statusErr)
}

type endEvidenceReply struct {
	segments      []pricing.MeterSegment
	paged         bool
	energySuspect bool
}

func readEndSegments(ctx context.Context, gw *serviceclient.Client, ack *time.Time, eventID uint64, endEv *Event) (endEvidenceReply, error) {
	zero := pricing.GoZeroTime()
	if ack == nil || endEv.StartedAt.IsZero() || endEv.StartedAt.UTC().Equal(zero) {
		return endEvidenceReply{}, nil
	}
	ackUTC := ack.UTC()
	endRecvUTC := endEv.ReceivedAt.UTC()
	meter, meterOK := NewMeasurementsForEnd(ackUTC, endEv)
	var after uint64
	count := 0
	var evidence endEvidenceReply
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
			return endEvidenceReply{}, endGatewayCallError("读取设备会话的计量样本失败", err)
		}
		count += len(page.Items)
		evidence.paged = page.NextAfterID != nil
		if !evidence.paged && after != 0 {
			return endEvidenceReply{}, errors.New("计量分页能力在读取期间改变")
		}
		if count > MaxSessionSamples || (!evidence.paged && count > MaxPageSamples) {
			return evidence, nil
		}
		last := after
		for _, item := range page.Items {
			if item.ID <= last || item.ID > eventID {
				return endEvidenceReply{}, errors.New("计量页包含越界或乱序的事件")
			}
			last = item.ID
			var sample Event
			if err := json.Unmarshal([]byte(item.Payload), &sample); err != nil {
				return endEvidenceReply{}, fmt.Errorf("解码设备会话的计量样本失败: %w", err)
			}
			if meter != nil && !meter.Push(&sample) {
				meterOK = false
			}
			if meter != nil && meter.endEnergySuspect {
				evidence.energySuspect = true
			}
		}
		if page.NextAfterID != nil && *page.NextAfterID != 0 {
			next := *page.NextAfterID
			if next != last || next <= after {
				return endEvidenceReply{}, errors.New("计量游标未前进")
			}
			after = next
			continue
		}
		if meterOK {
			evidence.segments, _ = meter.Finish()
		}
		return evidence, nil
	}
}

func freezeEndDelivery(ctx context.Context, gw *serviceclient.Client, eventID uint64, candidate EndReply, paged bool) (*EndReply, error) {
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
		return nil, endGatewayCallError("Gateway 冻结结束证据失败", err)
	}
	var res EndReply
	if err := json.Unmarshal([]byte(frozen.Payload), &res); err != nil {
		return nil, fmt.Errorf("读取冻结的结束证据失败: %w", err)
	}
	return &res, nil
}
