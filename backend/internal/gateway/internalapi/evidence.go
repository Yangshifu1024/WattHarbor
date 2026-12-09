package internalapi

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"go.laravel.com/web"
)

const (
	evidenceWindow     = 7 * 24 * time.Hour
	evidenceMaxRows    = 10080
	evidenceMaxBatch   = 20
	evidenceMaxLiveLen = (4 << 20) - (64 << 10)
)

type evidenceMeter struct {
	Port           uint8  `json:"Port"`
	RemainingSecs  uint32 `json:"RemainingSecs"`
	ChargedSeconds uint32 `json:"ChargedSeconds"`
	RemainingMWh   uint32 `json:"RemainingMWh"`
	ChargedMWh     uint32 `json:"ChargedMWh"`
	PowerDeciWatts uint32 `json:"PowerDeciWatts"`
}

type storedHeartbeat struct {
	DeviceID      string          `json:"DeviceID"`
	Type          string          `json:"Type"`
	ReceivedAt    time.Time       `json:"ReceivedAt"`
	ChargingPorts []evidenceMeter `json:"ChargingPorts"`
}

type evidenceSample struct {
	Type          string          `json:"Type"`
	DeviceID      string          `json:"DeviceID"`
	ReceivedAt    time.Time       `json:"ReceivedAt"`
	ChargingPorts []evidenceMeter `json:"ChargingPorts"`
}

type evidencePage struct {
	Samples     []evidenceSample `json:"samples"`
	Complete    bool             `json:"complete"`
	NextAfterID uint64           `json:"next_after_id"`
	LatestOnly  bool             `json:"latest_only,omitempty"`
}

type evidenceEntry struct {
	DeviceID    string           `json:"device_id"`
	PortNo      uint8            `json:"port_no"`
	Samples     []evidenceSample `json:"samples"`
	Complete    bool             `json:"complete"`
	NextAfterID uint64           `json:"next_after_id"`
	LatestOnly  bool             `json:"latest_only,omitempty"`
}

func (p *evidencePage) fitLiveHistory(remaining *int) error {
	raw, err := json.Marshal(p.Samples)
	if err != nil {
		return err
	}
	if len(raw) <= *remaining {
		*remaining -= len(raw)
		return nil
	}
	var latest *evidenceSample
	for i := range p.Samples {
		s := &p.Samples[i]
		if len(s.ChargingPorts) == 0 {
			continue
		}
		if latest == nil || s.ReceivedAt.After(latest.ReceivedAt) {
			cp := *s
			latest = &cp
		}
	}
	p.Samples = make([]evidenceSample, 0, 1)
	if latest != nil {
		p.Samples = append(p.Samples, *latest)
	}
	p.Complete = false
	p.LatestOnly = true
	return nil
}

func (h *handler) evidenceSingle(r *web.Request) *web.Response {
	device := r.PathValue("device_id")
	params := parseQueryParams(r.URL.RawQuery)
	portRaw, okPort := params.first("port_no")
	portVal, okNum := parseUnsigned(portRaw)
	if device == "" || len(device) > 64 || !okPort || !okNum || portVal == 0 || portVal > 255 {
		return badReqResp(r, "设备或端口无效")
	}
	startRaw, okStart := params.first("started_at")
	startAt, err := time.Parse(time.RFC3339Nano, startRaw)
	now := time.Now().UTC()
	if !okStart || err != nil || !inEvidenceWindow(startAt, now) {
		return badReqResp(r, "计量时间窗无效")
	}
	var after uint64
	if afterRaw, ok := params.first("after_id"); ok && afterRaw != "" {
		v, okA := parseUnsigned(afterRaw)
		if !okA {
			return badReqResp(r, "after_id 无效")
		}
		after = v
	}

	page, err := h.collectEvidence(r, device, uint8(portVal), startAt, after, now, evidenceMaxRows)
	if err != nil {
		slog.Warn("查询计量证据失败", "error", err)
		return unavailResp(r, 5003, "计量证据暂不可读取")
	}
	return okResp(r, page)
}

func (h *handler) evidenceBatch(r *web.Request) *web.Response {
	var req struct {
		Requests []struct {
			DeviceID  *string    `json:"device_id"`
			PortNo    *uint8     `json:"port_no"`
			StartedAt *time.Time `json:"started_at"`
			AfterID   *uint64    `json:"after_id"`
		} `json:"requests"`
		PageSize  *int       `json:"page_size"`
		LiveUntil *time.Time `json:"live_until"`
	}
	if err := decodeJSONBody(r, defaultBodyLimit, &req, false); err != nil {
		return badReqResp(r, "批量证据请求须为 1–20 条")
	}
	limit := evidenceMaxRows
	if req.PageSize != nil {
		limit = *req.PageSize
	}
	if limit < 1 || limit > evidenceMaxRows {
		return badReqResp(r, "证据页大小无效")
	}
	if len(req.Requests) < 1 || len(req.Requests) > evidenceMaxBatch {
		return badReqResp(r, "批量证据请求须为 1–20 条")
	}

	now := time.Now().UTC()
	type validatedTarget struct {
		device string
		port   uint8
		start  time.Time
		after  uint64
	}
	targets := make([]validatedTarget, 0, len(req.Requests))
	for i, item := range req.Requests {
		if item.DeviceID == nil || *item.DeviceID == "" || len(*item.DeviceID) > 64 ||
			item.PortNo == nil || *item.PortNo == 0 ||
			item.StartedAt == nil || !inEvidenceWindow(*item.StartedAt, now) {
			return badReqResp(r, fmt.Sprintf("第 %d 条证据请求无效", i+1))
		}
		var after uint64
		if item.AfterID != nil {
			after = *item.AfterID
		}
		targets = append(targets, validatedTarget{
			device: *item.DeviceID,
			port:   *item.PortNo,
			start:  *item.StartedAt,
			after:  after,
		})
	}

	remainingBytes := evidenceMaxLiveLen
	entries := make([]evidenceEntry, 0, len(targets))
	for _, tgt := range targets {
		var page evidencePage
		var err error
		if req.LiveUntil != nil {
			until := *req.LiveUntil
			if until.After(now) {
				until = now
			}
			page, err = h.liveEvidencePage(r, tgt.device, tgt.port, tgt.start, until, limit)
		} else {
			page, err = h.collectEvidence(r, tgt.device, tgt.port, tgt.start, tgt.after, now, limit)
		}
		if err != nil {
			slog.Warn("查询计量证据失败", "error", err)
			return unavailResp(r, 5003, "计量证据暂不可读取")
		}
		if req.LiveUntil != nil && page.Complete {
			if err := page.fitLiveHistory(&remainingBytes); err != nil {
				return unavailResp(r, 5003, "计量证据暂不可读取")
			}
		}
		entries = append(entries, evidenceEntry{
			DeviceID:    tgt.device,
			PortNo:      tgt.port,
			Samples:     page.Samples,
			Complete:    page.Complete,
			NextAfterID: page.NextAfterID,
			LatestOnly:  page.LatestOnly,
		})
	}
	return okResp(r, map[string]any{"evidence": entries})
}

func (h *handler) collectEvidence(r *web.Request, device string, port uint8, start time.Time, after uint64, until time.Time, limit int) (evidencePage, error) {
	rows, err := h.deps.DB.QueryContext(
		r.Context(),
		`SELECT id, CAST(event_json AS CHAR) FROM device_event
		 WHERE device_id = ? AND event_type = 'heartbeat' AND received_at >= ? AND received_at <= ? AND id > ?
		 ORDER BY id LIMIT ?`,
		device, sqlTime(start), sqlTime(until), after, limit+1,
	)
	if err != nil {
		return evidencePage{}, err
	}
	defer func() { _ = rows.Close() }()

	type rawRow struct {
		id   uint64
		json string
	}
	var fetched []rawRow
	for rows.Next() {
		var rr rawRow
		if err := rows.Scan(&rr.id, &rr.json); err != nil {
			return evidencePage{}, err
		}
		fetched = append(fetched, rr)
	}
	if err := rows.Err(); err != nil {
		return evidencePage{}, err
	}

	complete := len(fetched) <= limit
	if !complete {
		fetched = fetched[:limit]
	}
	var nextAfterID uint64
	if !complete && len(fetched) > 0 {
		nextAfterID = fetched[len(fetched)-1].id
	}
	samples := make([]evidenceSample, 0, len(fetched))
	for _, rr := range fetched {
		sample, ok, err := parseEvidenceSample(rr.json, device, port)
		if err != nil {
			return evidencePage{}, err
		}
		if ok {
			samples = append(samples, sample)
		}
	}
	return evidencePage{
		Samples:     samples,
		Complete:    complete,
		NextAfterID: nextAfterID,
	}, nil
}

func (h *handler) liveEvidencePage(r *web.Request, device string, port uint8, start, until time.Time, limit int) (evidencePage, error) {
	var overflowID uint64
	err := h.deps.DB.QueryRowContext(
		r.Context(),
		`SELECT id FROM device_event WHERE device_id = ? AND event_type = 'heartbeat'
		 AND received_at BETWEEN ? AND ? LIMIT 1 OFFSET ?`,
		device, sqlTime(start), sqlTime(until), limit,
	).Scan(&overflowID)
	if err == sql.ErrNoRows {
		page, cErr := h.collectEvidence(r, device, port, start, 0, until, limit)
		if cErr != nil {
			return evidencePage{}, cErr
		}
		if page.Complete {
			return page, nil
		}
	} else if err != nil {
		return evidencePage{}, err
	}

	var rawLatest string
	err = h.deps.DB.QueryRowContext(
		r.Context(),
		`SELECT CAST(event_json AS CHAR) FROM device_event WHERE device_id = ?
		 AND event_type = 'heartbeat' AND received_at BETWEEN ? AND ?
		 AND JSON_CONTAINS(event_json->'$.ChargingPorts', JSON_OBJECT('Port', CAST(? AS UNSIGNED)))
		 ORDER BY received_at DESC, id DESC LIMIT 1`,
		device, sqlTime(start), sqlTime(until), port,
	).Scan(&rawLatest)
	samples := make([]evidenceSample, 0, 1)
	if err == nil {
		sample, ok, pErr := parseEvidenceSample(rawLatest, device, port)
		if pErr != nil {
			return evidencePage{}, pErr
		}
		if ok {
			samples = append(samples, sample)
		}
	} else if err != sql.ErrNoRows {
		return evidencePage{}, err
	}
	return evidencePage{
		Samples:    samples,
		Complete:   false,
		LatestOnly: true,
	}, nil
}

func parseEvidenceSample(rawJSON, device string, port uint8) (evidenceSample, bool, error) {
	var hb storedHeartbeat
	if err := json.Unmarshal([]byte(rawJSON), &hb); err != nil {
		return evidenceSample{}, false, err
	}
	if hb.DeviceID != device || hb.Type != "heartbeat" {
		return evidenceSample{}, false, nil
	}
	ports := make([]evidenceMeter, 0, 1)
	for _, m := range hb.ChargingPorts {
		if m.Port == port {
			ports = append(ports, m)
			break
		}
	}
	return evidenceSample{
		Type:          "heartbeat",
		DeviceID:      device,
		ReceivedAt:    hb.ReceivedAt.UTC(),
		ChargingPorts: ports,
	}, true, nil
}

func inEvidenceWindow(start, now time.Time) bool {
	return !start.After(now) && now.Sub(start) <= evidenceWindow
}
