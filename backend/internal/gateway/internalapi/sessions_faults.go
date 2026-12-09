package internalapi

import (
	"log/slog"
	"strconv"
	"time"

	"go.laravel.com/web"

	"wattharbor/internal/gateway/store"
)

const (
	sessionIdleThreshold = 15 * time.Minute
	sessionMaxRows       = 500
	faultsMaxLimit       = 100
)

var goZeroTime = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)

func (h *handler) sessionsList(r *web.Request) *web.Response {
	cutoff := time.Now().UTC().Add(-sessionIdleThreshold)
	items, err := store.ListIdleSessions(r.Context(), h.deps.DB, cutoff, sessionMaxRows)
	if err != nil {
		slog.Warn("设备会话操作失败", "error", err)
		return unavailResp(r, 5003, "设备会话查询失败")
	}
	return okResp(r, map[string]any{
		"items":              items,
		"count":              len(items),
		"idle_threshold_sec": int64(sessionIdleThreshold / time.Second),
	})
}

func (h *handler) sessionsCleanup(r *web.Request) *web.Response {
	now := time.Now().UTC()
	closed, err := store.CloseIdleSessions(r.Context(), h.deps.DB, now, now.Add(-sessionIdleThreshold), sessionMaxRows)
	if err != nil {
		slog.Warn("设备会话操作失败", "error", err)
		return unavailResp(r, 5003, "设备会话清理失败")
	}
	return okResp(r, map[string]any{
		"closed":             closed,
		"idle_threshold_sec": int64(sessionIdleThreshold / time.Second),
	})
}

func (h *handler) faultsList(r *web.Request) *web.Response {
	params := parseQueryParams(r.URL.RawQuery)
	limit := faultsMaxLimit
	if raw, ok := params.first("limit"); ok && raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > faultsMaxLimit {
			return badReqResp(r, "limit 须为 1–100")
		}
		limit = v
	}

	reports, err := store.ListPendingFaults(r.Context(), h.deps.DB, limit)
	if err != nil {
		slog.Warn("设备故障接口数据库操作失败", "error", err)
		return unavailResp(r, 5003, "故障事件暂不可读取")
	}
	return okResp(r, map[string]any{"reports": reports})
}

func (h *handler) faultsMark(r *web.Request) *web.Response {
	var in struct {
		IDs []uint64 `json:"ids"`
	}
	if err := decodeJSONBody(r, defaultBodyLimit, &in, false); err != nil ||
		len(in.IDs) < 1 || len(in.IDs) > faultsMaxLimit {
		return badReqResp(r, "ids 须为 1–100 个事件主键")
	}
	marked, err := store.MarkDeviceEventsProcessed(r.Context(), h.deps.DB, in.IDs)
	if err != nil {
		slog.Warn("设备故障接口数据库操作失败", "error", err)
		return unavailResp(r, 5003, "处理标记暂不可写")
	}
	return okResp(r, map[string]any{"marked": marked})
}

type heartbeatLatestReply struct {
	Found           bool       `json:"found"`
	AfterReceivedAt *time.Time `json:"after_received_at,omitempty"`
	ReceivedAt      *time.Time `json:"received_at,omitempty"`
	Payload         *string    `json:"payload,omitempty"`
}

func (h *handler) faultsLatest(r *web.Request) *web.Response {
	device := r.PathValue("device_id")
	if device == "" || len(device) > 64 {
		return badReqResp(r, "设备无效")
	}
	params := parseQueryParams(r.URL.RawQuery)

	var watermark time.Time
	if key, ok := params.first("after_key"); ok && key != "" {
		at, found, err := store.DeviceEventReceivedAt(r.Context(), h.deps.DB, device, key)
		if err != nil {
			slog.Warn("设备故障接口数据库操作失败", "error", err)
			return unavailResp(r, 5003, "心跳证据暂不可读取")
		}
		if !found {
			return okResp(r, heartbeatLatestReply{})
		}
		watermark = at.UTC()
	} else {
		afterRaw, ok := params.first("after")
		parsed, err := time.Parse(time.RFC3339Nano, afterRaw)
		if !ok || err != nil {
			return badReqResp(r, "after 须为 RFC 3339 时间")
		}
		watermark = parsed.UTC()
	}

	if watermark.Equal(goZeroTime) {
		return unavailResp(r, 5003, "故障水印暂不可读取")
	}

	recAt, payload, found, err := store.LatestHeartbeatAfter(r.Context(), h.deps.DB, device, watermark)
	if err != nil {
		slog.Warn("设备故障接口数据库操作失败", "error", err)
		return unavailResp(r, 5003, "心跳证据暂不可读取")
	}
	if !found {
		return okResp(r, heartbeatLatestReply{
			AfterReceivedAt: &watermark,
		})
	}
	recUTC := recAt.UTC()
	return okResp(r, heartbeatLatestReply{
		Found:           true,
		AfterReceivedAt: &watermark,
		ReceivedAt:      &recUTC,
		Payload:         &payload,
	})
}
