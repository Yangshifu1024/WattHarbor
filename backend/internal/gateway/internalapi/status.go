package internalapi

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.laravel.com/web"
)

type scanPortDTO struct {
	PortID     string `json:"port_id"`
	DeviceID   string `json:"device_id"`
	PortNo     uint8  `json:"port_no"`
	PortStatus string `json:"port_status"`
	Online     bool   `json:"online"`
	Available  bool   `json:"available"`
}

type scanReplyDTO struct {
	Kind      string        `json:"kind"`
	DeviceID  string        `json:"device_id"`
	StationID uint64        `json:"station_id"`
	Port      *scanPortDTO  `json:"port,omitempty"`
	Ports     []scanPortDTO `json:"ports,omitempty"`
}

type portSummaryDTO struct {
	PortNo     uint8      `json:"port_no"`
	StatusCode *uint8     `json:"status_code"`
	StatusAt   *time.Time `json:"status_at"`
}

type deviceSummaryDTO struct {
	DeviceID           string           `json:"device_id"`
	VendorName         *string          `json:"vendor_name"`
	LastHeartbeatAt    *time.Time       `json:"last_heartbeat_at"`
	SignalStrength     *uint8           `json:"signal_strength"`
	SignalAt           *time.Time       `json:"signal_at"`
	AvailablePortCount uint32           `json:"available_port_count"`
	Ports              []portSummaryDTO `json:"ports"`
}

func (h *handler) statusScan(r *web.Request) *web.Response {
	params := parseQueryParams(r.URL.RawQuery)
	code, _ := params.first("code")
	if !isValidScanCode(code) {
		return badReqResp(r, "invalid scan code")
	}

	const selectSQL = `SELECT p.port_code, p.device_id, p.port_no, CAST(p.status AS CHAR) AS port_status,
		p.current_order_id, d.last_seen_at, d.station_id FROM device_port p
		JOIN device d ON d.device_id = p.device_id JOIN vendor v ON v.id = d.vendor_id
		WHERE p.deleted_at IS NULL AND d.status = 'enabled' AND d.deleted_at IS NULL
		AND v.status = 'enabled' AND v.deleted_at IS NULL`

	now := time.Now().UTC()
	var (
		portCode, devID, portStatus string
		portNo                      uint8
		curOrder                    sql.NullString
		seen                        sql.NullTime
		stationID                   sql.NullInt64
	)
	err := h.deps.DB.QueryRowContext(r.Context(), selectSQL+` AND p.port_code = ? LIMIT 1`, code).
		Scan(&portCode, &devID, &portNo, &portStatus, &curOrder, &seen, &stationID)
	if err == nil {
		online := isDeviceOnline(seen, now)
		sp := scanPortDTO{
			PortID:     portCode,
			DeviceID:   devID,
			PortNo:     portNo,
			PortStatus: portStatus,
			Online:     online,
			Available:  online && portStatus == "idle" && !curOrder.Valid,
		}
		var stID uint64
		if stationID.Valid && stationID.Int64 > 0 {
			stID = uint64(stationID.Int64)
		}
		return okResp(r, scanReplyDTO{
			Kind:      "port",
			DeviceID:  devID,
			StationID: stID,
			Port:      &sp,
		})
	}
	if !errors.Is(err, sql.ErrNoRows) {
		slog.Warn("查询设备状态失败", "error", err)
		return unavailResp(r, 5001, "device lookup unavailable")
	}

	rows, err := h.deps.DB.QueryContext(r.Context(), selectSQL+` AND d.device_id = ? ORDER BY p.port_no`, code)
	if err != nil {
		slog.Warn("查询设备状态失败", "error", err)
		return unavailResp(r, 5001, "device lookup unavailable")
	}
	defer func() { _ = rows.Close() }()

	ports := make([]scanPortDTO, 0)
	var stID uint64
	for rows.Next() {
		var pCode, dID, pStatus string
		var pNo uint8
		var cOrd sql.NullString
		var lSeen sql.NullTime
		var sID sql.NullInt64
		if err := rows.Scan(&pCode, &dID, &pNo, &pStatus, &cOrd, &lSeen, &sID); err != nil {
			return unavailResp(r, 5001, "device lookup unavailable")
		}
		if len(ports) == 0 && sID.Valid && sID.Int64 > 0 {
			stID = uint64(sID.Int64)
		}
		online := isDeviceOnline(lSeen, now)
		ports = append(ports, scanPortDTO{
			PortID:     pCode,
			DeviceID:   dID,
			PortNo:     pNo,
			PortStatus: pStatus,
			Online:     online,
			Available:  online && pStatus == "idle" && !cOrd.Valid,
		})
	}
	if err := rows.Err(); err != nil {
		return unavailResp(r, 5001, "device lookup unavailable")
	}
	if len(ports) == 0 {
		return notFoundResp(r, "scan code not found")
	}
	return okResp(r, scanReplyDTO{
		Kind:      "device",
		DeviceID:  code,
		StationID: stID,
		Ports:     ports,
	})
}

func (h *handler) statusSummaries(r *web.Request) *web.Response {
	params := parseQueryParams(r.URL.RawQuery)
	ids := params.values("device_id")
	if len(ids) < 1 || len(ids) > 100 {
		return badReqResp(r, "请选择1至100台设备")
	}
	for _, id := range ids {
		if id == "" || len(id) > 64 {
			return badReqResp(r, "设备编号无效")
		}
	}

	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	inClause := strings.Join(placeholders, ", ")

	metaQ := fmt.Sprintf(
		`SELECT d.device_id, v.vendor_name, d.last_heartbeat_at, d.signal_strength, d.signal_at
		 FROM device d LEFT JOIN vendor v ON v.id = d.vendor_id AND v.deleted_at IS NULL
		 WHERE d.deleted_at IS NULL AND d.device_id IN (%s)`,
		inClause,
	)
	metaRows, err := h.deps.DB.QueryContext(r.Context(), metaQ, args...)
	if err != nil {
		slog.Warn("查询设备状态失败", "error", err)
		return unavailResp(r, 5001, "设备信息暂不可读取")
	}
	defer func() { _ = metaRows.Close() }()

	items := make([]deviceSummaryDTO, 0)
	indexByID := make(map[string]int)
	for metaRows.Next() {
		var (
			devID         string
			vName         sql.NullString
			lastHB, sigAt sql.NullTime
			sigStrength   sql.NullInt64
		)
		if err := metaRows.Scan(&devID, &vName, &lastHB, &sigStrength, &sigAt); err != nil {
			return unavailResp(r, 5001, "设备信息暂不可读取")
		}
		dto := deviceSummaryDTO{
			DeviceID: devID,
			Ports:    make([]portSummaryDTO, 0),
		}
		if vName.Valid {
			s := vName.String
			dto.VendorName = &s
		}
		if lastHB.Valid {
			t := lastHB.Time.UTC()
			dto.LastHeartbeatAt = &t
		}
		if sigStrength.Valid {
			v := uint8(sigStrength.Int64)
			dto.SignalStrength = &v
		}
		if sigAt.Valid {
			t := sigAt.Time.UTC()
			dto.SignalAt = &t
		}
		indexByID[devID] = len(items)
		items = append(items, dto)
	}
	if err := metaRows.Err(); err != nil {
		return unavailResp(r, 5001, "设备信息暂不可读取")
	}

	if len(items) > 0 {
		portsQ := fmt.Sprintf(
			`SELECT p.device_id, p.port_no, p.reported_status, p.reported_status_at,
			 CAST(p.status AS CHAR) AS port_status, p.current_order_id, d.last_seen_at,
			 IF(d.status = 'enabled' AND v.status = 'enabled', 1, 0) AS enabled
			 FROM device_port p JOIN device d ON d.device_id = p.device_id AND d.deleted_at IS NULL
			 LEFT JOIN vendor v ON v.id = d.vendor_id AND v.deleted_at IS NULL
			 WHERE p.deleted_at IS NULL AND p.device_id IN (%s) ORDER BY p.device_id, p.port_no`,
			inClause,
		)
		pRows, err := h.deps.DB.QueryContext(r.Context(), portsQ, args...)
		if err != nil {
			slog.Warn("查询设备端口状态失败", "error", err)
			return unavailResp(r, 5001, "设备端口状态暂不可读取")
		}
		defer func() { _ = pRows.Close() }()

		now := time.Now().UTC()
		for pRows.Next() {
			var (
				devID, pStatus string
				pNo            uint8
				repStat        sql.NullInt64
				repAt, lSeen   sql.NullTime
				curOrd         sql.NullString
				enabled        int64
			)
			if err := pRows.Scan(&devID, &pNo, &repStat, &repAt, &pStatus, &curOrd, &lSeen, &enabled); err != nil {
				return unavailResp(r, 5001, "设备端口状态暂不可读取")
			}
			idx, ok := indexByID[devID]
			if !ok {
				continue
			}
			online := isDeviceOnline(lSeen, now)
			if enabled != 0 && online && pStatus == "idle" && !curOrd.Valid {
				items[idx].AvailablePortCount++
			}
			ps := portSummaryDTO{PortNo: pNo}
			if repStat.Valid {
				v := uint8(repStat.Int64)
				ps.StatusCode = &v
			}
			if repAt.Valid {
				t := repAt.Time.UTC()
				ps.StatusAt = &t
			}
			items[idx].Ports = append(items[idx].Ports, ps)
		}
		if err := pRows.Err(); err != nil {
			return unavailResp(r, 5001, "设备端口状态暂不可读取")
		}
	}

	return okResp(r, map[string]any{"items": items})
}

func isDeviceOnline(seen sql.NullTime, now time.Time) bool {
	if !seen.Valid {
		return false
	}
	age := now.Sub(seen.Time.UTC())
	return age >= -time.Minute && age <= 2*time.Minute
}

func isValidScanCode(code string) bool {
	if len(code) < 1 || len(code) > 64 {
		return false
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		isAlnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlnum && c != '_' && c != ':' && c != '-' {
			return false
		}
	}
	return true
}
