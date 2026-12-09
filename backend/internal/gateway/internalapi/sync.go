package internalapi

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"go.laravel.com/web"

	"wattharbor/internal/gateway/store"
)

func uint64ToString(v uint64) string {
	return strconv.FormatUint(v, 10)
}

const startCommandFieldsSQL = `SELECT c.command_id, c.stop_command_id, c.charge_order_id, c.order_no, c.device_id,
	c.port_no, c.port_id, CAST(c.status AS CHAR) AS status, c.result_code, c.ack_at FROM charge_command c`

type startCommandDTO struct {
	CommandID     string     `json:"command_id"`
	StopCommandID string     `json:"stop_command_id"`
	ChargeOrderID uint64     `json:"charge_order_id"`
	OrderNo       string     `json:"order_no"`
	DeviceID      string     `json:"device_id"`
	PortNo        uint8      `json:"port_no"`
	PortID        *uint64    `json:"port_id"`
	Status        string     `json:"status"`
	ResultCode    *uint8     `json:"result_code"`
	AckAt         *time.Time `json:"ack_at"`
}

func scanStartCommand(scanner interface{ Scan(dest ...any) error }) (startCommandDTO, error) {
	var dto startCommandDTO
	var portID sql.NullInt64
	var resultCode sql.NullInt64
	var ackAt sql.NullTime
	if err := scanner.Scan(
		&dto.CommandID, &dto.StopCommandID, &dto.ChargeOrderID, &dto.OrderNo, &dto.DeviceID,
		&dto.PortNo, &portID, &dto.Status, &resultCode, &ackAt,
	); err != nil {
		return startCommandDTO{}, err
	}
	if portID.Valid && portID.Int64 >= 0 {
		v := uint64(portID.Int64)
		dto.PortID = &v
	}
	if resultCode.Valid && resultCode.Int64 >= 0 {
		v := uint8(resultCode.Int64)
		dto.ResultCode = &v
	}
	if ackAt.Valid {
		t := ackAt.Time.UTC()
		dto.AckAt = &t
	}
	return dto, nil
}

func (h *handler) syncList(r *web.Request) *web.Response {
	params := parseQueryParams(r.URL.RawQuery)
	filter, _ := params.first("command_id")
	if len(filter) > 64 {
		return badReqResp(r, "command_id 无效")
	}

	q := startCommandFieldsSQL + ` LEFT JOIN sync_delivery_retry x ON x.kind = 'start' AND x.delivery_key = CONVERT(c.command_id USING ascii) COLLATE ascii_bin
		WHERE c.status IN ('acked', 'rejected') AND c.result_reported = FALSE AND c.result_code IS NOT NULL AND c.ack_at IS NOT NULL
		AND (x.next_attempt_at IS NULL OR x.next_attempt_at <= UTC_TIMESTAMP(3))`
	var args []any
	if filter != "" {
		q += ` AND c.command_id = ?`
		args = append(args, filter)
	}
	q += ` ORDER BY COALESCE(x.next_attempt_at, c.updated_at), c.command_id LIMIT 50`

	rows, err := h.deps.DB.QueryContext(r.Context(), q, args...)
	if err != nil {
		slog.Warn("读取启动回执失败", "error", err)
		return unavailResp(r, 5003, "启动回执暂不可读取")
	}
	defer func() { _ = rows.Close() }()

	items := make([]startCommandDTO, 0)
	for rows.Next() {
		item, err := scanStartCommand(rows)
		if err != nil {
			return unavailResp(r, 5003, "启动回执暂不可读取")
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return unavailResp(r, 5003, "启动回执暂不可读取")
	}
	return okResp(r, map[string]any{"items": items})
}

func (h *handler) syncByOrder(r *web.Request) *web.Response {
	orderID, ok := parseUnsigned(r.PathValue("order_id"))
	if !ok || orderID == 0 {
		return badReqResp(r, "订单 ID 无效")
	}
	row := h.deps.DB.QueryRowContext(r.Context(), startCommandFieldsSQL+` WHERE c.charge_order_id = ? LIMIT 1`, orderID)
	item, err := scanStartCommand(row)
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

	tx, err := h.deps.DB.BeginTx(r.Context(), nil)
	if err != nil {
		slog.Warn("开启上报标记事务失败", "error", err)
		return unavailResp(r, 5003, "上报标记暂不可用")
	}
	defer func() { _ = tx.Rollback() }()

	var marked int64
	for _, key := range in.CommandIDs {
		res, err := tx.ExecContext(
			r.Context(),
			`UPDATE charge_command SET result_reported = TRUE
			 WHERE command_id = ? AND status IN ('acked', 'rejected') AND result_reported = FALSE`,
			key,
		)
		if err != nil {
			slog.Warn("更新启动上报标记失败", "error", err)
			return unavailResp(r, 5003, "上报标记暂不可用")
		}
		n, _ := res.RowsAffected()
		marked += n

		pending, err := store.PendingStart(r.Context(), tx, key)
		if err != nil {
			return unavailResp(r, 5003, "上报标记暂不可用")
		}
		if !pending {
			if err := deleteRetry(r.Context(), tx, "start", key); err != nil {
				return unavailResp(r, 5003, "上报标记暂不可用")
			}
		}
	}
	if err := tx.Commit(); err != nil {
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

	tx, err := h.deps.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return unavailResp(r, 5003, "投递退避暂不可用")
	}
	defer func() { _ = tx.Rollback() }()

	var pending bool
	if endID != nil {
		pending, err = store.PendingEnd(r.Context(), tx, *endID)
	} else {
		pending, err = store.PendingStart(r.Context(), tx, in.Key)
	}
	if err != nil {
		return unavailResp(r, 5003, "投递退避暂不可用")
	}
	if !pending {
		if err := deleteRetry(r.Context(), tx, in.Kind, in.Key); err != nil {
			return unavailResp(r, 5003, "投递退避暂不可用")
		}
		if err := tx.Commit(); err != nil {
			return unavailResp(r, 5003, "投递退避暂不可用")
		}
		return okResp(r, map[string]any{"deferred": true})
	}

	if _, err := tx.ExecContext(
		r.Context(),
		`INSERT INTO sync_delivery_retry (kind, delivery_key) VALUES (?, ?) ON DUPLICATE KEY UPDATE kind = kind`,
		in.Kind, in.Key,
	); err != nil {
		return unavailResp(r, 5003, "投递退避暂不可用")
	}

	var attempts uint32
	if err := tx.QueryRowContext(
		r.Context(),
		`SELECT attempts FROM sync_delivery_retry WHERE kind = ? AND delivery_key = ? FOR UPDATE`,
		in.Kind, in.Key,
	).Scan(&attempts); err != nil {
		return unavailResp(r, 5003, "投递退避暂不可用")
	}

	state := "retry"
	shift := attempts
	if shift > 5 {
		shift = 5
	}
	mins := int64(1) << shift
	if mins > 30 {
		mins = 30
	}
	delay := time.Duration(mins) * time.Minute
	if in.Category == "invalid" || in.Category == "unknown" {
		state = "review"
		delay = time.Hour
	}

	nextAttempt := sqlTime(time.Now().UTC().Add(delay))
	nextAttempts := attempts + 1
	if attempts == ^uint32(0) {
		nextAttempts = attempts
	}
	if _, err := tx.ExecContext(
		r.Context(),
		`UPDATE sync_delivery_retry SET state = ?, attempts = ?, last_reason = ?, next_attempt_at = ?
		 WHERE kind = ? AND delivery_key = ?`,
		state, nextAttempts, in.Category, nextAttempt, in.Kind, in.Key,
	); err != nil {
		return unavailResp(r, 5003, "投递退避暂不可用")
	}

	if err := tx.Commit(); err != nil {
		return unavailResp(r, 5003, "投递退避暂不可用")
	}
	return okResp(r, map[string]any{"deferred": true})
}

func deleteRetry(ctx context.Context, tx *sql.Tx, kind, key string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM sync_delivery_retry WHERE kind = ? AND delivery_key = ?`, kind, key)
	return err
}
