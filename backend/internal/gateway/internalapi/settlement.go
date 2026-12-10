package internalapi

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"

	"go.laravel.com/web"

	"wattharbor/internal/gateway/store"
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

	stored, found, err := store.FrozenEndPayload(r.Context(), h.deps.DB, in.DeviceEventID)
	if err != nil {
		slog.Warn("读取结束冻结回执失败", "error", err)
		return unavailResp(r, 5003, "结束回执暂不可读取")
	}
	if !found {
		insErr := store.InsertEndDelivery(r.Context(), h.deps.DB, in.DeviceEventID, in.ChargeOrderID, in.Payload)
		if insErr == nil {
			return okResp(r, map[string]any{"payload": in.Payload, "frozen": false})
		}
		stored, found, err = store.FrozenEndPayload(r.Context(), h.deps.DB, in.DeviceEventID)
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

func (h *handler) settlementRelease(r *web.Request) *web.Response {
	var in store.ReleasePortRequest
	if err := decodeJSONBody(r, defaultBodyLimit, &in, false); err != nil ||
		(in.DeviceEventID != nil && *in.DeviceEventID == 0) ||
		in.PortID == 0 || in.OrderNo == "" || runeCount(in.OrderNo) > 64 {
		return badReqResp(r, "端口释放请求无效")
	}

	confirmEvent := in.DeviceEventID != nil
	already, releasedOK, err := store.ReleasePort(r.Context(), h.deps.DB, h.deps.Registry.Operation, in)
	if errors.Is(err, sql.ErrNoRows) {
		return unavailResp(r, 5003, "端口状态暂不可读取")
	}
	if errors.Is(err, store.ErrEndEventConfirm) {
		slog.Warn("结束事件确认写入失败", "error", err)
		// 5008 只表示释放事务中的确认写入失败，供 Central 与普通端口释放失败区分。
		return unavailResp(r, 5008, "结束事件确认暂不可用")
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

	marked, err := store.MarkEndEventsProcessed(r.Context(), h.deps.DB, in.IDs)
	if err != nil {
		slog.Warn("结束事件处理标记失败", "error", err)
		return unavailResp(r, 5003, "处理标记暂不可用")
	}
	return okResp(r, map[string]any{"marked": marked})
}
