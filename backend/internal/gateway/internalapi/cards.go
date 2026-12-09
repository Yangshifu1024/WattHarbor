package internalapi

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"go.laravel.com/web"

	"wattharbor/internal/protocol/dc589"
)

type cardDeliveryItem struct {
	EventKey string `json:"event_key"`
	Payload  string `json:"payload"`
	Response string `json:"response"`
}

func (h *handler) cardsList(r *web.Request) *web.Response {
	rows, err := h.deps.DB.QueryContext(
		r.Context(),
		`SELECT x.event_key, CAST(e.event_json AS CHAR), CAST(x.response_json AS CHAR)
		 FROM card_event_delivery x JOIN device_event e ON e.event_key = x.event_key
		 WHERE x.status = 'pending' AND x.next_attempt_at <= UTC_TIMESTAMP(3) ORDER BY e.id LIMIT 100`,
	)
	if err != nil {
		return h.cardFail(r, err, "刷卡事件暂不可读取")
	}
	defer func() { _ = rows.Close() }()

	items := make([]cardDeliveryItem, 0)
	for rows.Next() {
		var key, payload string
		var resp sql.NullString
		if err := rows.Scan(&key, &payload, &resp); err != nil {
			return h.cardFail(r, err, "刷卡事件暂不可读取")
		}
		items = append(items, cardDeliveryItem{
			EventKey: key,
			Payload:  payload,
			Response: resp.String,
		})
	}
	if err := rows.Err(); err != nil {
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

	tx, err := h.deps.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return h.cardFail(r, err, "刷卡决策输入暂不可读取")
	}
	defer func() { _ = tx.Rollback() }()

	var frozen sql.NullString
	err = tx.QueryRowContext(
		r.Context(),
		`SELECT CAST(response_json AS CHAR) FROM card_event_delivery WHERE event_key = ? FOR UPDATE`,
		in.EventKey,
	).Scan(&frozen)
	if err != nil {
		return h.cardFail(r, err, "刷卡决策输入暂不可读取")
	}
	if frozen.Valid && frozen.String != "" {
		if err := tx.Commit(); err != nil {
			return h.cardFail(r, err, "刷卡决策输入暂不可读取")
		}
		return okResp(r, map[string]any{
			"event_json":    "",
			"response_json": frozen.String,
		})
	}

	var eventJSON string
	err = tx.QueryRowContext(
		r.Context(),
		`SELECT CAST(event_json AS CHAR) FROM device_event WHERE event_key = ? LIMIT 1`,
		in.EventKey,
	).Scan(&eventJSON)
	if err != nil {
		return h.cardFail(r, err, "刷卡决策输入暂不可读取")
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(eventJSON), &doc); err != nil {
		return conflictResp(r, 2009, "card event identity mismatch")
	}
	evID, _ := doc["EventID"].(string)
	if evID != in.EventKey {
		_ = tx.Commit()
		return conflictResp(r, 2009, "card event identity mismatch")
	}
	if err := tx.Commit(); err != nil {
		return h.cardFail(r, err, "刷卡决策输入暂不可读取")
	}
	return okResp(r, map[string]any{
		"event_json":    eventJSON,
		"response_json": "",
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

	res, err := h.deps.DB.ExecContext(
		r.Context(),
		`UPDATE card_event_delivery SET response_json = ?
		 WHERE event_key = ? AND (response_json IS NULL OR CAST(response_json AS CHAR) = '')`,
		in.ResponseJSON, in.EventKey,
	)
	if err != nil {
		return h.cardFail(r, err, "刷卡回复冻结暂不可用")
	}
	if affected, _ := res.RowsAffected(); affected == 1 {
		return okResp(r, map[string]any{
			"stored":        true,
			"response_json": in.ResponseJSON,
		})
	}

	var frozen sql.NullString
	err = h.deps.DB.QueryRowContext(
		r.Context(),
		`SELECT CAST(response_json AS CHAR) FROM card_event_delivery WHERE event_key = ? LIMIT 1`,
		in.EventKey,
	).Scan(&frozen)
	if err != nil {
		return h.cardFail(r, err, "刷卡回复暂不可读取")
	}
	return okResp(r, map[string]any{
		"stored":        false,
		"response_json": frozen.String,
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

	var res sql.Result
	var err error
	if in.Outcome == "retry" {
		res, err = h.deps.DB.ExecContext(
			r.Context(),
			`UPDATE card_event_delivery SET attempts = attempts + 1,
			 next_attempt_at = TIMESTAMPADD(SECOND, 5, UTC_TIMESTAMP(3)), last_error = ?
			 WHERE event_key = ? AND status = 'pending'`,
			in.Error, in.EventKey,
		)
	} else {
		res, err = h.deps.DB.ExecContext(
			r.Context(),
			`UPDATE card_event_delivery SET status = 'done', last_error = NULL WHERE event_key = ?`,
			in.EventKey,
		)
	}
	if err != nil {
		return h.cardFail(r, err, "刷卡投递状态暂不可用")
	}
	affected, _ := res.RowsAffected()
	return okResp(r, map[string]any{"advanced": affected == 1})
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

	var portCode string
	err := h.deps.DB.QueryRowContext(
		r.Context(),
		`SELECT port_code FROM device_port WHERE device_id = ? AND port_no = ? AND deleted_at IS NULL LIMIT 1`,
		dev, uint8(portVal),
	).Scan(&portCode)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && portCode == "") {
		return okResp(r, map[string]any{"found": false})
	}
	if err != nil {
		return h.cardFail(r, err, "端口暂不可解析")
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
