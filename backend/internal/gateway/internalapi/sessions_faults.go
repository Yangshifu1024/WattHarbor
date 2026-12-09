package internalapi

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/web"
)

const (
	sessionIdleThreshold = 15 * time.Minute
	sessionMaxRows       = 500
	faultsMaxLimit       = 100
)

var goZeroTime = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)

type idleSessionDTO struct {
	SessionID    string    `json:"session_id"`
	DeviceID     string    `json:"device_id"`
	Protocol     string    `json:"protocol"`
	RemoteAddr   string    `json:"remote_addr"`
	StartedAt    time.Time `json:"started_at"`
	LastActiveAt time.Time `json:"last_active_at"`
}

func (h *handler) sessionsList(r *web.Request) *web.Response {
	cutoff := sqlTime(time.Now().UTC().Add(-sessionIdleThreshold))
	rows, err := h.deps.DB.QueryContext(
		r.Context(),
		`SELECT session_id, device_id, CAST(protocol AS CHAR) AS protocol, remote_addr, started_at, last_active_at
		 FROM device_session WHERE ended_at IS NULL AND last_active_at < ? ORDER BY last_active_at LIMIT ?`,
		cutoff, sessionMaxRows,
	)
	if err != nil {
		slog.Warn("设备会话操作失败", "error", err)
		return unavailResp(r, 5003, "设备会话查询失败")
	}
	defer func() { _ = rows.Close() }()

	items := make([]idleSessionDTO, 0)
	for rows.Next() {
		var dto idleSessionDTO
		var remote sql.NullString
		var started, active time.Time
		if err := rows.Scan(&dto.SessionID, &dto.DeviceID, &dto.Protocol, &remote, &started, &active); err != nil {
			return unavailResp(r, 5003, "设备会话查询失败")
		}
		dto.RemoteAddr = remote.String
		dto.StartedAt = started.UTC()
		dto.LastActiveAt = active.UTC()
		items = append(items, dto)
	}
	if err := rows.Err(); err != nil {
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
	tx, err := h.deps.DB.BeginTx(r.Context(), nil)
	if err != nil {
		slog.Warn("设备会话操作失败", "error", err)
		return unavailResp(r, 5003, "设备会话清理失败")
	}
	defer func() { _ = tx.Rollback() }()

	cutoff := sqlTime(now.Add(-sessionIdleThreshold))
	rows, err := tx.QueryContext(
		r.Context(),
		`SELECT id, created_month FROM device_session WHERE ended_at IS NULL AND last_active_at < ? LIMIT ?`,
		cutoff, sessionMaxRows,
	)
	if err != nil {
		return unavailResp(r, 5003, "设备会话清理失败")
	}
	type cand struct {
		id    uint64
		month time.Time
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.month); err != nil {
			_ = rows.Close()
			return unavailResp(r, 5003, "设备会话清理失败")
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return unavailResp(r, 5003, "设备会话清理失败")
	}
	_ = rows.Close()

	at := sqlTime(now)
	var closed int64
	for _, c := range cands {
		res, err := tx.ExecContext(
			r.Context(),
			`UPDATE device_session SET ended_at = ?, close_reason = 'abandoned'
			 WHERE id = ? AND created_month = ? AND ended_at IS NULL`,
			at, c.id, c.month,
		)
		if err != nil {
			return unavailResp(r, 5003, "设备会话清理失败")
		}
		n, _ := res.RowsAffected()
		closed += n
	}
	if err := tx.Commit(); err != nil {
		return unavailResp(r, 5003, "设备会话清理失败")
	}
	return okResp(r, map[string]any{
		"closed":             closed,
		"idle_threshold_sec": int64(sessionIdleThreshold / time.Second),
	})
}

type faultReportDTO struct {
	ID         uint64    `json:"id"`
	EventKey   string    `json:"event_key"`
	DeviceID   string    `json:"device_id"`
	ReceivedAt time.Time `json:"received_at"`
	Payload    string    `json:"payload"`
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

	rows, err := h.deps.DB.QueryContext(
		r.Context(),
		`SELECT id, event_key, device_id, received_at, CAST(event_json AS CHAR) AS payload FROM device_event
		 WHERE event_type = 'fault' AND protocol_name = 'dc589' AND processed_at IS NULL ORDER BY id LIMIT ?`,
		limit,
	)
	if err != nil {
		slog.Warn("设备故障接口数据库操作失败", "error", err)
		return unavailResp(r, 5003, "故障事件暂不可读取")
	}
	defer func() { _ = rows.Close() }()

	reports := make([]faultReportDTO, 0)
	for rows.Next() {
		var dto faultReportDTO
		var recAt time.Time
		if err := rows.Scan(&dto.ID, &dto.EventKey, &dto.DeviceID, &recAt, &dto.Payload); err != nil {
			return unavailResp(r, 5003, "故障事件暂不可读取")
		}
		dto.ReceivedAt = recAt.UTC()
		reports = append(reports, dto)
	}
	if err := rows.Err(); err != nil {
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
	placeholders := make([]string, len(in.IDs))
	args := make([]any, len(in.IDs))
	for i, id := range in.IDs {
		placeholders[i] = "?"
		args[i] = id
	}
	q := fmt.Sprintf("UPDATE device_event SET processed_at = UTC_TIMESTAMP(3) WHERE processed_at IS NULL AND id IN (%s)", strings.Join(placeholders, ", "))
	res, err := h.deps.DB.ExecContext(r.Context(), q, args...)
	if err != nil {
		slog.Warn("设备故障接口数据库操作失败", "error", err)
		return unavailResp(r, 5003, "处理标记暂不可写")
	}
	marked, _ := res.RowsAffected()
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
		err := h.deps.DB.QueryRowContext(
			r.Context(),
			`SELECT received_at FROM device_event WHERE device_id = ? AND event_key = ? LIMIT 1`,
			device, key,
		).Scan(&watermark)
		if errors.Is(err, sql.ErrNoRows) {
			return okResp(r, heartbeatLatestReply{})
		}
		if err != nil {
			slog.Warn("设备故障接口数据库操作失败", "error", err)
			return unavailResp(r, 5003, "心跳证据暂不可读取")
		}
		watermark = watermark.UTC()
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

	var recAt time.Time
	var payload string
	err := h.deps.DB.QueryRowContext(
		r.Context(),
		`SELECT received_at, CAST(event_json AS CHAR) FROM device_event
		 WHERE device_id = ? AND protocol_name = 'dc589' AND event_type = 'heartbeat' AND received_at > ?
		 ORDER BY received_at DESC, id DESC LIMIT 1`,
		device, sqlTime(watermark),
	).Scan(&recAt, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return okResp(r, heartbeatLatestReply{
			AfterReceivedAt: &watermark,
		})
	}
	if err != nil {
		slog.Warn("设备故障接口数据库操作失败", "error", err)
		return unavailResp(r, 5003, "心跳证据暂不可读取")
	}
	recUTC := recAt.UTC()
	return okResp(r, heartbeatLatestReply{
		Found:           true,
		AfterReceivedAt: &watermark,
		ReceivedAt:      &recUTC,
		Payload:         &payload,
	})
}
