package internalapi

import (
	"encoding/hex"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"go.laravel.com/web"

	"wattharbor/internal/gateway/store"
	"wattharbor/internal/protocol/dc589"
)

func (h *handler) cardsList(r *web.Request) *web.Response {
	items, err := store.ListPendingCardDeliveries(r.Context(), h.deps.DB)
	if err != nil {
		return h.cardFail(r, err, "刷卡事件暂不可读取")
	}
	return okResp(r, map[string]any{"items": items})
}

func (h *handler) cardsBegin(r *web.Request) *web.Response {
	var in struct {
		EventKey string `json:"event_key"`
	}
	if err := decodeJSONBody(r, defaultBodyLimit, &in, false); err != nil || !validCardKey(in.EventKey) {
		return badReqResp(r, "event_key 无效")
	}

	decision, err := store.BeginCardDecision(r.Context(), h.deps.DB, in.EventKey)
	if errors.Is(err, store.ErrCardIdentityMismatch) {
		return conflictResp(r, 2009, "card event identity mismatch")
	}
	if err != nil {
		return h.cardFail(r, err, "刷卡决策输入暂不可读取")
	}
	return okResp(r, map[string]any{
		"event_json":    decision.EventJSON,
		"response_json": decision.ResponseJSON,
	})
}

func (h *handler) cardsFinish(r *web.Request) *web.Response {
	var in struct {
		EventKey     string `json:"event_key"`
		ResponseJSON string `json:"response_json"`
	}
	if err := decodeJSONBody(r, defaultBodyLimit, &in, false); err != nil ||
		!validCardKey(in.EventKey) ||
		in.ResponseJSON == "" ||
		runeCount(in.ResponseJSON) > 65535 {
		return badReqResp(r, "冻结请求无效")
	}

	stored, err := store.StoreCardResponse(r.Context(), h.deps.DB, in.EventKey, in.ResponseJSON)
	if err != nil {
		return h.cardFail(r, err, "刷卡回复冻结暂不可用")
	}
	if stored {
		return okResp(r, map[string]any{
			"stored":        true,
			"response_json": in.ResponseJSON,
		})
	}

	frozen, err := store.CardResponse(r.Context(), h.deps.DB, in.EventKey)
	if err != nil {
		return h.cardFail(r, err, "刷卡回复暂不可读取")
	}
	return okResp(r, map[string]any{
		"stored":        false,
		"response_json": frozen,
	})
}

func (h *handler) cardsAdvance(r *web.Request) *web.Response {
	var in struct {
		EventKey string `json:"event_key"`
		Outcome  string `json:"outcome"`
		Error    string `json:"error"`
	}
	if err := decodeJSONBody(r, defaultBodyLimit, &in, false); err != nil ||
		!validCardKey(in.EventKey) ||
		runeCount(in.Error) > 255 ||
		(in.Outcome != "retry" && in.Outcome != "done") {
		return badReqResp(r, "推进请求无效")
	}

	advanced, err := store.AdvanceCardDelivery(r.Context(), h.deps.DB, in.EventKey, in.Outcome == "retry", in.Error)
	if err != nil {
		return h.cardFail(r, err, "刷卡投递状态暂不可用")
	}
	return okResp(r, map[string]any{"advanced": advanced})
}

func (h *handler) cardsPort(r *web.Request) *web.Response {
	params := parseQueryParams(r.URL.RawQuery)
	dev, okDev := params.first("device_id")
	if !okDev || dev == "" || len(dev) > 64 {
		return badReqResp(r, "设备或端口无效")
	}
	portRaw, okPort := params.first("port_no")
	portVal, okNum := parseUnsigned(portRaw)
	if !okPort || !okNum || portVal == 0 || portVal > 255 {
		return badReqResp(r, "设备或端口无效")
	}

	portCode, found, err := store.ResolvePortCode(r.Context(), h.deps.DB, dev, uint8(portVal))
	if err != nil {
		return h.cardFail(r, err, "端口暂不可解析")
	}
	if !found {
		return okResp(r, map[string]any{"found": false})
	}
	return okResp(r, map[string]any{"found": true, "port_code": portCode})
}

func (h *handler) cardsReply(r *web.Request) *web.Response {
	var in struct {
		DeviceID     string `json:"device_id"`
		Session      string `json:"session"`
		Kind         string `json:"kind"`
		CardNumber   uint32 `json:"card_number"`
		BalanceUnits uint16 `json:"balance_units"`
		Invalid      bool   `json:"invalid"`
	}
	if err := decodeJSONBody(r, defaultBodyLimit, &in, false); err != nil ||
		in.DeviceID == "" ||
		(in.Kind != "card_balance" && in.Kind != "card_denied") ||
		(in.CardNumber == 0 && !(in.Kind == "card_balance" && in.Invalid)) {
		return badReqResp(r, "invalid card reply")
	}
	sessBytes, err := hex.DecodeString(in.Session)
	if err != nil || len(sessBytes) != 6 {
		return badReqResp(r, "invalid reply session")
	}
	var sess [6]byte
	copy(sess[:], sessBytes)

	var frame dc589.Frame
	if in.Kind == "card_balance" {
		frame, err = dc589.PlatformCardBalanceReply(sess, in.CardNumber, in.Invalid, in.BalanceUnits)
	} else {
		frame, err = dc589.PlatformCardDeniedReply(sess, in.CardNumber, in.Invalid, in.BalanceUnits)
	}
	if err == nil {
		if err := h.deps.Registry.Send(r.Context(), in.DeviceID, frame); err == nil {
			return okResp(r, map[string]any{"accepted": true})
		}
	}
	return unavailResp(r, 5001, "card reply not delivered")
}

func validCardKey(key string) bool {
	if len(key) > 64 {
		return false
	}
	_, err := uuid.Parse(key)
	return err == nil
}

func (h *handler) cardFail(r *web.Request, err error, msg string) *web.Response {
	slog.Warn("刷卡投递数据库操作失败", "error", err)
	return unavailResp(r, 5003, msg)
}
