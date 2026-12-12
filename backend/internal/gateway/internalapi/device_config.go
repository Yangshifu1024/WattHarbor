package internalapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"

	"go.laravel.com/web"

	"wattharbor/internal/gateway/session"
	"wattharbor/internal/protocol/dc589"
)

const deviceConfigTaskTimeout = 20 * time.Second

type deviceConfigSyncRequest struct {
	ForceLocal bool `json:"force_local"`
}

type deviceRemoteControlRequest struct {
	Action          uint8  `json:"action"`
	UseNewUpgradeID bool   `json:"use_new_upgrade_id"`
	UpgradeID       string `json:"upgrade_id"`
}

func (h *handler) deviceConfigRead(r *web.Request) *web.Response {
	deviceID := strings.TrimSpace(r.PathValue("device_id"))
	if deviceID == "" || len(deviceID) > 64 {
		return badReqResp(r, "invalid device_id")
	}

	type outcome struct {
		reply session.DeviceConfigReadReply
		err   error
	}
	ch, spawned := h.deps.Registry.SpawnTask(func() any {
		taskCtx, cancel := context.WithTimeout(context.Background(), deviceConfigTaskTimeout)
		defer cancel()
		reply, err := session.ReadDeviceConfig(taskCtx, h.deps.DB, h.deps.Registry, deviceID)
		return outcome{reply: reply, err: err}
	})
	if !spawned {
		return unavailResp(r, 5001, "gateway shutting down")
	}
	res := (<-ch).(outcome)
	if res.err != nil {
		return respondDeviceConfigError(r, "读取实机参数失败", res.err)
	}
	return okResp(r, res.reply)
}

func (h *handler) deviceConfigSync(r *web.Request) *web.Response {
	deviceID := strings.TrimSpace(r.PathValue("device_id"))
	if deviceID == "" || len(deviceID) > 64 {
		return badReqResp(r, "invalid device_id")
	}

	var req deviceConfigSyncRequest
	if err := decodeJSONBody(r, defaultBodyLimit, &req, true); err != nil && !errors.Is(err, io.EOF) {
		return badReqResp(r, "invalid sync request")
	}

	type outcome struct {
		reply session.DeviceConfigSyncReply
		err   error
	}
	ch, spawned := h.deps.Registry.SpawnTask(func() any {
		taskCtx, cancel := context.WithTimeout(context.Background(), deviceConfigTaskTimeout)
		defer cancel()
		reply, err := session.SyncDeviceConfig(taskCtx, h.deps.DB, h.deps.Registry, deviceID, req.ForceLocal)
		return outcome{reply: reply, err: err}
	})
	if !spawned {
		return unavailResp(r, 5001, "gateway shutting down")
	}
	res := (<-ch).(outcome)
	if res.err != nil {
		return respondDeviceConfigError(r, "同步设备参数失败", res.err)
	}
	return okResp(r, res.reply)
}

func (h *handler) deviceRemoteControl(r *web.Request) *web.Response {
	deviceID := strings.TrimSpace(r.PathValue("device_id"))
	if deviceID == "" || len(deviceID) > 64 {
		return badReqResp(r, "invalid device_id")
	}

	var req deviceRemoteControlRequest
	if err := decodeJSONBody(r, defaultBodyLimit, &req, true); err != nil {
		return badReqResp(r, "invalid remote control request")
	}
	cmd := dc589.RemoteControlCommand{
		Action:          req.Action,
		UseNewUpgradeID: req.UseNewUpgradeID,
		UpgradeID:       strings.TrimSpace(req.UpgradeID),
	}
	if _, err := dc589.RemoteControlFrame([6]byte{}, cmd); err != nil {
		return badReqResp(r, err.Error())
	}

	type outcome struct {
		reply session.RemoteControlReply
		err   error
	}
	ch, spawned := h.deps.Registry.SpawnTask(func() any {
		taskCtx, cancel := context.WithTimeout(context.Background(), deviceConfigTaskTimeout)
		defer cancel()
		reply, err := session.SendRemoteControl(taskCtx, h.deps.DB, h.deps.Registry, deviceID, cmd)
		return outcome{reply: reply, err: err}
	})
	if !spawned {
		return unavailResp(r, 5001, "gateway shutting down")
	}
	res := (<-ch).(outcome)
	if res.err != nil {
		return respondDeviceConfigError(r, "下发 A2 远程控制失败", res.err)
	}
	return okResp(r, res.reply)
}

func respondDeviceConfigError(r *web.Request, logLabel string, err error) *web.Response {
	switch {
	case errors.Is(err, session.ErrDeviceOffline):
		return conflictResp(r, 2001, "设备当前不在线")
	case errors.Is(err, session.ErrDeviceCharging):
		return conflictResp(r, 2002, "设备存在正在充电的端口，禁止执行远程复位或升级")
	case errors.Is(err, session.ErrConfigNotFound):
		return notFoundResp(r, "设备尚未保存期望参数配置")
	case errors.Is(err, session.ErrWaitReplyTimeout):
		return unavailResp(r, 5002, "等待设备应答超时，请稍后重试")
	default:
		slog.Warn(logLabel, "error", err)
		return unavailResp(r, 5001, err.Error())
	}
}
