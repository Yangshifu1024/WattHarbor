package internalapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"

	"go.laravel.com/web"
)

const freezeMaxBodyBytes = 24 << 20

func (h *handler) settlementFreeze(r *web.Request) *web.Response {
	var in struct {
		DeviceEventID uint64 `json:"device_event_id"`
		ChargeOrderID uint64 `json:"charge_order_id"`
		Payload       string `json:"payload"`
	}
	if err := decodeJSONBody(r, freezeMaxBodyBytes, &in, false); err != nil ||
		in.DeviceEventID == 0 || in.ChargeOrderID == 0 ||
		in.Payload == "" || len(in.Payload) > (16<<20) {
		return badReqResp(r, "冻结请求无效")
	}

	stored, found, err := existingFrozenPayload(r.Context(), h.deps.DB, in.DeviceEventID)
	if err != nil {
		slog.Warn("读取结束冻结回执失败", "error", err)
		return unavailResp(r, 5003, "结束回执暂不可读取")
	}
	if !found {
		_, insErr := h.deps.DB.ExecContext(
			r.Context(),
			`INSERT INTO charge_end_delivery (device_event_id, charge_order_id, payload_json) VALUES (?, ?, ?)`,
			in.DeviceEventID, in.ChargeOrderID, in.Payload,
		)
		if insErr == nil {
			return okResp(r, map[string]any{"payload": in.Payload, "frozen": false})
		}
		stored, found, err = existingFrozenPayload(r.Context(), h.deps.DB, in.DeviceEventID)
		if err != nil || !found {
			slog.Warn("写入结束冻结回执失败", "insert_err", insErr, "read_err", err)
			return unavailResp(r, 5003, "结束回执冻结失败")
		}
	}

	if !sameFrozenIdentity(stored, in.Payload) {
		return conflictResp(r, 2009, "frozen end result identity conflict")
	}
	return okResp(r, map[string]any{"payload": stored, "frozen": true})
}

func existingFrozenPayload(ctx context.Context, db *sql.DB, id uint64) (string, bool, error) {
	var payload string
	err := db.QueryRowContext(
		ctx,
		`SELECT CAST(payload_json AS CHAR) FROM charge_end_delivery WHERE device_event_id = ? LIMIT 1`,
		id,
	).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return payload, true, nil
}

// sameFrozenIdentity 忽略 meter.segments 差异后，以精确数值（json.Number）比较两端 JSON 文档是否一致。
func sameFrozenIdentity(stored, candidate string) bool {
	decodeWithoutSegments := func(raw string) (any, bool) {
		dec := json.NewDecoder(bytes.NewBufferString(raw))
		dec.UseNumber()
		var doc any
		if err := dec.Decode(&doc); err != nil {
			return nil, false
		}
		if obj, ok := doc.(map[string]any); ok {
			if meter, ok := obj["meter"].(map[string]any); ok {
				delete(meter, "segments")
			}
		} else if doc != nil {
			return nil, false
		}
		return doc, true
	}

	d1, ok1 := decodeWithoutSegments(stored)
	d2, ok2 := decodeWithoutSegments(candidate)
	if ok1 && ok2 {
		return reflect.DeepEqual(d1, d2)
	}
	return stored == candidate
}

type releaseReq struct {
	DeviceEventID *uint64 `json:"device_event_id"`
	PortID        uint64  `json:"port_id"`
	OrderNo       string  `json:"order_no"`
}

func (h *handler) settlementRelease(r *web.Request) *web.Response {
	var in releaseReq
	if err := decodeJSONBody(r, defaultBodyLimit, &in, false); err != nil ||
		(in.DeviceEventID != nil && *in.DeviceEventID == 0) ||
		in.PortID == 0 || in.OrderNo == "" || runeCount(in.OrderNo) > 64 {
		return badReqResp(r, "端口释放请求无效")
	}

	confirmEvent := in.DeviceEventID != nil
	already, releasedOK, err := h.releasePort(r.Context(), in)
	if errors.Is(err, sql.ErrNoRows) {
		return unavailResp(r, 5003, "端口状态暂不可读取")
	}
	if err != nil {
		slog.Warn("端口释放失败", "error", err)
		return unavailResp(r, 5003, "端口释放暂不可用")
	}
	if !releasedOK {
		return conflictResp(r, 2009, "端口在结算后无法释放")
	}
	resp := map[string]any{
		"released": true,
		"already":  already,
	}
	if confirmEvent {
		resp["event_processed"] = true
	}
	return okResp(r, resp)
}

func (h *handler) releasePort(ctx context.Context, in releaseReq) (already bool, ok bool, err error) {
	var deviceID string
	err = h.deps.DB.QueryRowContext(ctx, `SELECT device_id FROM device_port WHERE id = ?`, in.PortID).Scan(&deviceID)
	if err != nil {
		return false, false, err
	}

	unlock := h.deps.Registry.Operation(deviceID)
	defer unlock()

	tx, err := h.deps.DB.BeginTx(ctx, nil)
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
			return false, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	return resAlready, resOK, nil
}

func (h *handler) settlementMark(r *web.Request) *web.Response {
	var in struct {
		IDs []uint64 `json:"ids"`
	}
	if err := decodeJSONBody(r, defaultBodyLimit, &in, false); err != nil ||
		len(in.IDs) < 1 || len(in.IDs) > 100 {
		return badReqResp(r, "处理标记请求无效")
	}
	for _, id := range in.IDs {
		if id == 0 {
			return unavailResp(r, 5003, "处理标记暂不可用")
		}
	}

	slices.Sort(in.IDs)
	in.IDs = slices.Compact(in.IDs)

	tx, err := h.deps.DB.BeginTx(r.Context(), nil)
	if err != nil {
		slog.Warn("开启事件标记事务失败", "error", err)
		return unavailResp(r, 5003, "处理标记暂不可用")
	}
	defer func() { _ = tx.Rollback() }()

	var marked int64
	for _, id := range in.IDs {
		n, err := markSingleEndEvent(r.Context(), tx, id)
		if err != nil {
			slog.Warn("标记结束事件失败", "error", err)
			return unavailResp(r, 5003, "处理标记暂不可用")
		}
		marked += n
	}
	if err := tx.Commit(); err != nil {
		slog.Warn("提交事件标记失败", "error", err)
		return unavailResp(r, 5003, "处理标记暂不可用")
	}
	return okResp(r, map[string]any{"marked": marked})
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
		uint64ToString(id),
	); err != nil {
		return 0, err
	}
	return marked, nil
}
