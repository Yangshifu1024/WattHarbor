package internalapi

import (
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strconv"

	"go.laravel.com/web"

	"wattharbor/internal/gateway/store"
)

func (h *handler) syncList(r *web.Request) *web.Response {
	params := parseQueryParams(r.URL.RawQuery)
	filter, _ := params.first("command_id")
	if len(filter) > 64 {
		return badReqResp(r, "command_id 无效")
	}

	items, err := store.ListUnreportedStartResults(r.Context(), h.deps.DB, filter)
	if err != nil {
		slog.Warn("读取启动回执失败", "error", err)
		return unavailResp(r, 5003, "启动回执暂不可读取")
	}
	return okResp(r, map[string]any{"items": items})
}

func (h *handler) syncByOrder(r *web.Request) *web.Response {
	orderID, ok := parseUnsigned(r.PathValue("order_id"))
	if !ok || orderID == 0 {
		return badReqResp(r, "订单 ID 无效")
	}
	item, err := store.StartCommandByOrder(r.Context(), h.deps.DB, orderID)
	if errors.Is(err, sql.ErrNoRows) {
		return okResp(r, map[string]any{"found": false})
	}
	if err != nil {
		slog.Warn("读取启动命令失败", "error", err)
		return unavailResp(r, 5003, "启动命令暂不可读取")
	}
	return okResp(r, map[string]any{"found": true, "command": item})
}

func (h *handler) syncMark(r *web.Request) *web.Response {
	var in struct {
		CommandIDs []string `json:"command_ids"`
	}
	if err := decodeJSONBody(r, defaultBodyLimit, &in, false); err != nil ||
		len(in.CommandIDs) < 1 || len(in.CommandIDs) > 50 {
		return badReqResp(r, "上报标记请求无效")
	}
	slices.Sort(in.CommandIDs)
	in.CommandIDs = slices.Compact(in.CommandIDs)

	marked, err := store.MarkStartResultsReported(r.Context(), h.deps.DB, in.CommandIDs)
	if err != nil {
		slog.Warn("启动上报标记失败", "error", err)
		return unavailResp(r, 5003, "上报标记暂不可用")
	}
	return okResp(r, map[string]any{"marked": marked})
}

func (h *handler) syncDefer(r *web.Request) *web.Response {
	var in struct {
		Kind     string `json:"kind"`
		Key      string `json:"key"`
		Category string `json:"category"`
	}
	if err := decodeJSONBody(r, defaultBodyLimit, &in, false); err != nil ||
		(in.Kind != "start" && in.Kind != "end") ||
		(in.Category != "invalid" && in.Category != "unknown" && in.Category != "dependency" && in.Category != "retry") ||
		in.Key == "" || runeCount(in.Key) > 64 {
		return badReqResp(r, "投递退避请求无效")
	}

	var endID *uint64
	if in.Kind == "end" {
		id, ok := parseUnsigned(in.Key)
		if !ok || id == 0 || strconv.FormatUint(id, 10) != in.Key {
			return unavailResp(r, 5003, "投递退避暂不可用")
		}
		endID = &id
	}
	if len(in.Key) > 64 {
		return unavailResp(r, 5003, "投递退避暂不可用")
	}

	if err := store.DeferSyncDelivery(r.Context(), h.deps.DB, in.Kind, in.Key, in.Category, endID); err != nil {
		return unavailResp(r, 5003, "投递退避暂不可用")
	}
	return okResp(r, map[string]any{"deferred": true})
}
