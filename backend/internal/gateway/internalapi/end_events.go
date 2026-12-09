package internalapi

import (
	"log/slog"
	"time"

	"go.laravel.com/web"
)

type endEventPayload struct {
	ID      uint64 `json:"id"`
	Payload string `json:"payload"`
}

func (h *handler) endEventsList(r *web.Request) *web.Response {
	rows, err := h.deps.DB.QueryContext(
		r.Context(),
		`SELECT e.id, CAST(e.event_json AS CHAR) FROM device_event e
		 LEFT JOIN sync_delivery_retry x ON x.kind = 'end' AND x.delivery_key = CAST(e.id AS CHAR CHARACTER SET ascii) COLLATE ascii_bin
		 WHERE e.event_type = 'charge_end' AND e.processed_at IS NULL AND JSON_EXTRACT(e.event_json, '$.ConsumerType') IN (2, 3)
		 AND (x.next_attempt_at IS NULL OR x.next_attempt_at <= UTC_TIMESTAMP(3))
		 ORDER BY COALESCE(x.next_attempt_at, e.received_at), e.id LIMIT 50`,
	)
	if err != nil {
		slog.Warn("读取结束事件失败", "error", err)
		return unavailResp(r, 5003, "结束事件暂不可读取")
	}
	defer func() { _ = rows.Close() }()

	items := make([]endEventPayload, 0)
	for rows.Next() {
		var item endEventPayload
		if err := rows.Scan(&item.ID, &item.Payload); err != nil {
			return unavailResp(r, 5003, "结束事件暂不可读取")
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return unavailResp(r, 5003, "结束事件暂不可读取")
	}
	return okResp(r, map[string]any{"items": items})
}

func (h *handler) endEventsMeter(r *web.Request) *web.Response {
	device := r.PathValue("device_id")
	if device == "" || len(device) > 64 {
		return badReqResp(r, "设备无效")
	}
	params := parseQueryParams(r.URL.RawQuery)
	ackRaw, okAck := params.first("ack_at")
	endRaw, okEnd := params.first("end_at")
	endIDRaw, okEndID := params.first("end_id")
	if !okAck || !okEnd || !okEndID {
		return badReqResp(r, "计量窗口无效")
	}
	ackAt, err1 := time.Parse(time.RFC3339Nano, ackRaw)
	endAt, err2 := time.Parse(time.RFC3339Nano, endRaw)
	endID, okID := parseUnsigned(endIDRaw)
	if err1 != nil || err2 != nil || !okID || endID == 0 || ackAt.After(endAt) {
		return badReqResp(r, "计量窗口无效")
	}

	var afterID uint64
	hasAfter := false
	if afterRaw, ok := params.first("after_id"); ok {
		v, okNum := parseUnsigned(afterRaw)
		if !okNum {
			return badReqResp(r, "计量游标无效")
		}
		afterID = v
		hasAfter = true
	}

	size := 10080
	if hasAfter {
		size = 256
	}
	rows, err := h.deps.DB.QueryContext(
		r.Context(),
		`SELECT id, CAST(event_json AS CHAR) FROM device_event
		 WHERE device_id = ? AND event_type = 'heartbeat' AND id > ? AND id <= ? AND received_at >= ? AND received_at <= ?
		 ORDER BY id LIMIT ?`,
		device, afterID, endID, sqlTime(ackAt), sqlTime(endAt), size+1,
	)
	if err != nil {
		slog.Warn("读取计量证据失败", "error", err)
		return unavailResp(r, 5003, "计量证据暂不可读取")
	}
	defer func() { _ = rows.Close() }()

	items := make([]endEventPayload, 0)
	for rows.Next() {
		var item endEventPayload
		if err := rows.Scan(&item.ID, &item.Payload); err != nil {
			return unavailResp(r, 5003, "计量证据暂不可读取")
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return unavailResp(r, 5003, "计量证据暂不可读取")
	}

	if hasAfter {
		more := len(items) > size
		if more {
			items = items[:size]
		}
		var next uint64
		if more && len(items) > 0 {
			next = items[len(items)-1].ID
		}
		return okResp(r, map[string]any{
			"items":         items,
			"next_after_id": next,
		})
	}
	return okResp(r, map[string]any{"items": items})
}
