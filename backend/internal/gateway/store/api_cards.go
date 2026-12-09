package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// ErrCardIdentityMismatch 表示刷卡事件 JSON 无法解析或其中 EventID 与投递键不一致。
var ErrCardIdentityMismatch = errors.New("card event identity mismatch")

// CardDeliveryEntity 是一条待投递刷卡事件：事件键、原始事件 JSON 与已冻结的回复 JSON（未冻结为空串）。
type CardDeliveryEntity struct {
	EventKey string `json:"event_key"`
	Payload  string `json:"payload"`
	Response string `json:"response"`
}

// ListPendingCardDeliveries 按事件主键顺序读取最多 100 条已到重试时间的待投递刷卡事件。
func ListPendingCardDeliveries(ctx context.Context, db *sql.DB) ([]CardDeliveryEntity, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT x.event_key, CAST(e.event_json AS CHAR), CAST(x.response_json AS CHAR)
		 FROM card_event_delivery x JOIN device_event e ON e.event_key = x.event_key
		 WHERE x.status = 'pending' AND x.next_attempt_at <= UTC_TIMESTAMP(3) ORDER BY e.id LIMIT 100`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]CardDeliveryEntity, 0)
	for rows.Next() {
		var key, payload string
		var resp sql.NullString
		if err := rows.Scan(&key, &payload, &resp); err != nil {
			return nil, err
		}
		items = append(items, CardDeliveryEntity{
			EventKey: key,
			Payload:  payload,
			Response: resp.String,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// CardDecisionEntity 是刷卡决策输入：已冻结时 ResponseJSON 非空且 EventJSON 为空；否则返回原始事件 JSON。
type CardDecisionEntity struct {
	EventJSON    string
	ResponseJSON string
}

// BeginCardDecision 在事务内以 FOR UPDATE 锁定投递行，已冻结则直接返回冻结回复，
// 否则读取事件 JSON 并校验其 EventID 与 eventKey 一致；不一致时返回 ErrCardIdentityMismatch。
// 投递行或事件不存在时返回 sql.ErrNoRows。
func BeginCardDecision(ctx context.Context, db *sql.DB, eventKey string) (CardDecisionEntity, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return CardDecisionEntity{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var frozen sql.NullString
	err = tx.QueryRowContext(
		ctx,
		`SELECT CAST(response_json AS CHAR) FROM card_event_delivery WHERE event_key = ? FOR UPDATE`,
		eventKey,
	).Scan(&frozen)
	if err != nil {
		return CardDecisionEntity{}, err
	}
	if frozen.Valid && frozen.String != "" {
		if err := tx.Commit(); err != nil {
			return CardDecisionEntity{}, err
		}
		return CardDecisionEntity{ResponseJSON: frozen.String}, nil
	}

	var eventJSON string
	err = tx.QueryRowContext(
		ctx,
		`SELECT CAST(event_json AS CHAR) FROM device_event WHERE event_key = ? LIMIT 1`,
		eventKey,
	).Scan(&eventJSON)
	if err != nil {
		return CardDecisionEntity{}, err
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(eventJSON), &doc); err != nil {
		return CardDecisionEntity{}, ErrCardIdentityMismatch
	}
	evID, _ := doc["EventID"].(string)
	if evID != eventKey {
		_ = tx.Commit()
		return CardDecisionEntity{}, ErrCardIdentityMismatch
	}
	if err := tx.Commit(); err != nil {
		return CardDecisionEntity{}, err
	}
	return CardDecisionEntity{EventJSON: eventJSON}, nil
}

// StoreCardResponse 仅在尚未冻结时写入刷卡回复 JSON；恰好更新一行时返回 true。
func StoreCardResponse(ctx context.Context, db *sql.DB, eventKey, responseJSON string) (bool, error) {
	res, err := db.ExecContext(
		ctx,
		`UPDATE card_event_delivery SET response_json = ?
		 WHERE event_key = ? AND (response_json IS NULL OR CAST(response_json AS CHAR) = '')`,
		responseJSON, eventKey,
	)
	if err != nil {
		return false, err
	}
	affected, _ := res.RowsAffected()
	return affected == 1, nil
}

// CardResponse 读取已冻结的刷卡回复 JSON，NULL 视为空串；投递行不存在时返回 sql.ErrNoRows。
func CardResponse(ctx context.Context, db *sql.DB, eventKey string) (string, error) {
	var frozen sql.NullString
	err := db.QueryRowContext(
		ctx,
		`SELECT CAST(response_json AS CHAR) FROM card_event_delivery WHERE event_key = ? LIMIT 1`,
		eventKey,
	).Scan(&frozen)
	if err != nil {
		return "", err
	}
	return frozen.String, nil
}

// AdvanceCardDelivery 推进刷卡投递：retry 时累加尝试次数并延后 5 秒重试，其余（done）标记完成。
// 恰好更新一行时返回 true。
func AdvanceCardDelivery(ctx context.Context, db *sql.DB, eventKey string, retry bool, lastError string) (bool, error) {
	var res sql.Result
	var err error
	if retry {
		res, err = db.ExecContext(
			ctx,
			`UPDATE card_event_delivery SET attempts = attempts + 1,
			 next_attempt_at = TIMESTAMPADD(SECOND, 5, UTC_TIMESTAMP(3)), last_error = ?
			 WHERE event_key = ? AND status = 'pending'`,
			lastError, eventKey,
		)
	} else {
		res, err = db.ExecContext(
			ctx,
			`UPDATE card_event_delivery SET status = 'done', last_error = NULL WHERE event_key = ?`,
			eventKey,
		)
	}
	if err != nil {
		return false, err
	}
	affected, _ := res.RowsAffected()
	return affected == 1, nil
}

// ResolvePortCode 查询未删除端口的端口码；端口不存在或端口码为空时返回 ("", false, nil)。
func ResolvePortCode(ctx context.Context, db *sql.DB, deviceID string, portNo uint8) (string, bool, error) {
	var portCode string
	err := db.QueryRowContext(
		ctx,
		`SELECT port_code FROM device_port WHERE device_id = ? AND port_no = ? AND deleted_at IS NULL LIMIT 1`,
		deviceID, portNo,
	).Scan(&portCode)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && portCode == "") {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return portCode, true, nil
}
