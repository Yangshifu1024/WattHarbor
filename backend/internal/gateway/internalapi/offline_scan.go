package internalapi

import (
	"log/slog"
	"strconv"

	"go.laravel.com/web"

	"wattharbor/internal/gateway/store"
)

const maxOfflinePageSize = 256

func (h *handler) offlineStatusPage(r *web.Request) *web.Response {
	query := r.URL.Query()
	limit, err := strconv.Atoi(query.Get("page_size"))
	if err != nil || limit < 1 || limit > maxOfflinePageSize {
		return badReqResp(r, "离线扫描每页须为 1 至 256 条")
	}
	var after, through uint64
	if query.Has("after_id") || query.Has("through_id") {
		var afterErr, throughErr error
		after, afterErr = strconv.ParseUint(query.Get("after_id"), 10, 64)
		through, throughErr = strconv.ParseUint(query.Get("through_id"), 10, 64)
		if afterErr != nil || throughErr != nil || after == 0 || through == 0 || after >= through {
			return badReqResp(r, "离线扫描游标无效")
		}
	}
	if h.deps.DB == nil {
		return unavailResp(r, 5001, "设备离线状态暂不可读取")
	}
	devices, through, err := store.ListOfflineScanDevices(r.Context(), h.deps.DB, after, through, limit+1)
	if err != nil {
		slog.Warn("查询离线扫描页失败", "error", err)
		return unavailResp(r, 5001, "设备离线状态暂不可读取")
	}
	// 每页的 checked_at 早于本页连接状态读取，后续断连不会被记录为已恢复。
	checkedAt := h.nowUTC()
	grace := h.offlineGrace()
	registry := h.deps.Registry
	reply := offlineStatusReply{
		CheckedAt: checkedAt, GraceSecs: int64(grace.Seconds()), ThroughID: &through,
		Ready:          registry != nil && !checkedAt.Before(registry.StartedAt().Add(grace)),
		OfflineDevices: make([]offlineCandidateReply, 0), OnlineDeviceIDs: make([]string, 0),
	}
	if len(devices) > limit {
		devices = devices[:limit]
		reply.NextAfterID = &devices[len(devices)-1].ID
	}
	for _, device := range devices {
		if registry == nil {
			break
		}
		online, disconnected := registry.Presence(device.DeviceID)
		if online {
			reply.OnlineDeviceIDs = append(reply.OnlineDeviceIDs, device.DeviceID)
			continue
		}
		if !reply.Ready || !device.OfflineEligible || !device.LastSeenAt.Valid {
			continue
		}
		offlineSince := device.LastSeenAt.Time.UTC()
		if disconnected.After(offlineSince) {
			offlineSince = disconnected
		}
		if elapsed := checkedAt.Sub(offlineSince); elapsed >= grace {
			reply.OfflineDevices = append(reply.OfflineDevices, offlineCandidateReply{
				DeviceID: device.DeviceID, OfflineSince: offlineSince, OfflineSecs: int64(elapsed.Seconds()),
			})
		}
	}
	return okResp(r, reply)
}
