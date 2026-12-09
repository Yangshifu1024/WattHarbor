package internalapi

import (
	"log/slog"
	"time"

	"go.laravel.com/web"

	"wattharbor/internal/gateway/store"
)

func (h *handler) endEventsList(r *web.Request) *web.Response {
	items, err := store.ListPendingEndEvents(r.Context(), h.deps.DB)
	if err != nil {
		slog.Warn("读取结束事件失败", "error", err)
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
	items, err := store.ListMeterHeartbeats(r.Context(), h.deps.DB, device, afterID, endID, ackAt, endAt, size+1)
	if err != nil {
		slog.Warn("读取计量证据失败", "error", err)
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
