package internalapi

import (
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"go.laravel.com/web"

	"wattharbor/internal/gateway/store"
)

const defaultOfflineAlertGrace = 3 * time.Minute

type scanPortReply struct {
	PortID     string `json:"port_id"`
	DeviceID   string `json:"device_id"`
	PortNo     uint8  `json:"port_no"`
	PortStatus string `json:"port_status"`
	Online     bool   `json:"online"`
	Available  bool   `json:"available"`
}

type scanReply struct {
	Kind      string          `json:"kind"`
	DeviceID  string          `json:"device_id"`
	StationID uint64          `json:"station_id"`
	Port      *scanPortReply  `json:"port,omitempty"`
	Ports     []scanPortReply `json:"ports,omitempty"`
}

type portSummaryReply struct {
	PortNo     uint8      `json:"port_no"`
	StatusCode *uint8     `json:"status_code"`
	StatusAt   *time.Time `json:"status_at"`
}

type deviceSummaryReply struct {
	DeviceID           string             `json:"device_id"`
	VendorName         *string            `json:"vendor_name"`
	Online             bool               `json:"online"`
	LastHeartbeatAt    *time.Time         `json:"last_heartbeat_at"`
	SignalStrength     *uint8             `json:"signal_strength"`
	SignalAt           *time.Time         `json:"signal_at"`
	AvailablePortCount uint32             `json:"available_port_count"`
	Ports              []portSummaryReply `json:"ports"`
}

type onlineDevicesReply struct {
	DeviceIDs []string `json:"device_ids"`
}

type offlineCandidateReply struct {
	DeviceID     string    `json:"device_id"`
	OfflineSince time.Time `json:"offline_since"`
	OfflineSecs  int64     `json:"offline_secs"`
}

type offlineStatusReply struct {
	CheckedAt       time.Time               `json:"checked_at"`
	GraceSecs       int64                   `json:"grace_secs"`
	Ready           bool                    `json:"ready"`
	OfflineDevices  []offlineCandidateReply `json:"offline_devices"`
	OnlineDeviceIDs []string                `json:"online_device_ids"`
	ThroughID       *uint64                 `json:"through_id,omitempty"`
	NextAfterID     *uint64                 `json:"next_after_id,omitempty"`
}

func (h *handler) statusScan(r *web.Request) *web.Response {
	params := parseQueryParams(r.URL.RawQuery)
	code, _ := params.first("code")
	if !isValidScanCode(code) {
		return badReqResp(r, "invalid scan code")
	}

	port, err := store.ScanPortByCode(r.Context(), h.deps.DB, code)
	if err == nil {
		online := h.isDeviceOnline(port.DeviceID)
		sp := scanPortReply{
			PortID:     port.PortCode,
			DeviceID:   port.DeviceID,
			PortNo:     port.PortNo,
			PortStatus: port.PortStatus,
			Online:     online,
			Available:  online && port.PortStatus == "idle" && !port.CurrentOrder.Valid,
		}
		var stID uint64
		if port.StationID.Valid && port.StationID.Int64 > 0 {
			stID = uint64(port.StationID.Int64)
		}
		return okResp(r, scanReply{
			Kind:      "port",
			DeviceID:  port.DeviceID,
			StationID: stID,
			Port:      &sp,
		})
	}
	if !errors.Is(err, sql.ErrNoRows) {
		slog.Warn("查询设备状态失败", "error", err)
		return unavailResp(r, 5001, "device lookup unavailable")
	}

	rows, err := store.ScanPortsByDevice(r.Context(), h.deps.DB, code)
	if err != nil {
		slog.Warn("查询设备状态失败", "error", err)
		return unavailResp(r, 5001, "device lookup unavailable")
	}

	ports := make([]scanPortReply, 0, len(rows))
	var stID uint64
	for _, row := range rows {
		if len(ports) == 0 && row.StationID.Valid && row.StationID.Int64 > 0 {
			stID = uint64(row.StationID.Int64)
		}
		online := h.isDeviceOnline(row.DeviceID)
		ports = append(ports, scanPortReply{
			PortID:     row.PortCode,
			DeviceID:   row.DeviceID,
			PortNo:     row.PortNo,
			PortStatus: row.PortStatus,
			Online:     online,
			Available:  online && row.PortStatus == "idle" && !row.CurrentOrder.Valid,
		})
	}
	if len(ports) == 0 {
		return notFoundResp(r, "scan code not found")
	}
	return okResp(r, scanReply{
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

	metas, err := store.ListDeviceMetas(r.Context(), h.deps.DB, ids)
	if err != nil {
		slog.Warn("查询设备状态失败", "error", err)
		return unavailResp(r, 5001, "设备信息暂不可读取")
	}

	items := make([]deviceSummaryReply, 0, len(metas))
	indexByID := make(map[string]int)
	for _, meta := range metas {
		dto := deviceSummaryReply{
			DeviceID: meta.DeviceID,
			Online:   h.isDeviceOnline(meta.DeviceID),
			Ports:    make([]portSummaryReply, 0),
		}
		if meta.VendorName.Valid {
			s := meta.VendorName.String
			dto.VendorName = &s
		}
		if meta.LastHeartbeatAt.Valid {
			t := meta.LastHeartbeatAt.Time.UTC()
			dto.LastHeartbeatAt = &t
		}
		if meta.SignalStrength.Valid {
			v := uint8(meta.SignalStrength.Int64)
			dto.SignalStrength = &v
		}
		if meta.SignalAt.Valid {
			t := meta.SignalAt.Time.UTC()
			dto.SignalAt = &t
		}
		indexByID[meta.DeviceID] = len(items)
		items = append(items, dto)
	}

	if len(items) > 0 {
		portRows, err := store.ListDevicePortStatuses(r.Context(), h.deps.DB, ids)
		if err != nil {
			slog.Warn("查询设备端口状态失败", "error", err)
			return unavailResp(r, 5001, "设备端口状态暂不可读取")
		}

		for _, row := range portRows {
			idx, ok := indexByID[row.DeviceID]
			if !ok {
				continue
			}
			online := h.isDeviceOnline(row.DeviceID)
			if row.Enabled && online && row.PortStatus == "idle" && !row.CurrentOrder.Valid {
				items[idx].AvailablePortCount++
			}
			ps := portSummaryReply{PortNo: row.PortNo}
			if row.ReportedStatus.Valid {
				v := uint8(row.ReportedStatus.Int64)
				ps.StatusCode = &v
			}
			if row.ReportedStatusAt.Valid {
				t := row.ReportedStatusAt.Time.UTC()
				ps.StatusAt = &t
			}
			items[idx].Ports = append(items[idx].Ports, ps)
		}
	}

	return okResp(r, map[string]any{"items": items})
}

func (h *handler) onlineDevices(r *web.Request) *web.Response {
	ids := []string{}
	if h.deps.Registry != nil {
		ids = h.deps.Registry.OnlineDevices()
	}
	return okResp(r, onlineDevicesReply{DeviceIDs: ids})
}

func (h *handler) offlineStatus(r *web.Request) *web.Response {
	if r.URL.Query().Has("page_size") {
		return h.offlineStatusPage(r)
	}
	// 先采样 checkedAt 再读取在线快照，确保快照中在线的设备任何后续断连时间都不早于 checkedAt。
	now := h.nowUTC()
	grace := h.offlineGrace()

	onlineIDs := []string{}
	if h.deps.Registry != nil {
		onlineIDs = h.deps.Registry.OnlineDevices()
	}
	onlineSet := make(map[string]struct{}, len(onlineIDs))
	for _, id := range onlineIDs {
		onlineSet[id] = struct{}{}
	}

	ready := h.deps.Registry != nil && !now.Before(h.deps.Registry.StartedAt().Add(grace))
	candidates := []offlineCandidateReply{}
	if ready {
		devices, err := store.ListActiveSeenDevices(r.Context(), h.deps.DB)
		if err != nil {
			slog.Warn("查询设备离线状态失败", "error", err)
			return unavailResp(r, 5001, "设备离线状态暂不可读取")
		}
		for _, d := range devices {
			if _, ok := onlineSet[d.DeviceID]; ok {
				continue
			}
			offlineSince := d.LastSeenAt.UTC()
			if ts, ok := h.deps.Registry.DisconnectedAt(d.DeviceID); ok {
				offlineSince = ts.UTC()
			}
			elapsed := now.Sub(offlineSince)
			if elapsed >= grace {
				candidates = append(candidates, offlineCandidateReply{
					DeviceID:     d.DeviceID,
					OfflineSince: offlineSince,
					OfflineSecs:  int64(elapsed / time.Second),
				})
			}
		}
	}

	return okResp(r, offlineStatusReply{
		CheckedAt:       now,
		GraceSecs:       int64(grace / time.Second),
		Ready:           ready,
		OfflineDevices:  candidates,
		OnlineDeviceIDs: onlineIDs,
	})
}

func (h *handler) nowUTC() time.Time {
	if h.deps.Now != nil {
		return h.deps.Now().UTC()
	}
	return time.Now().UTC()
}

func (h *handler) offlineGrace() time.Duration {
	if h.deps.OfflineGrace > 0 {
		return h.deps.OfflineGrace
	}
	return defaultOfflineAlertGrace
}

func (h *handler) isDeviceOnline(deviceID string) bool {
	return h.deps.Registry != nil && h.deps.Registry.Connected(deviceID)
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
