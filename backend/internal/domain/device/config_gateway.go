package device

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"wattharbor/internal/platform/serviceclient"
	"wattharbor/internal/protocol/dc589"
)

// GatewayServiceError 表示 Gateway 内网接口返回的结构化业务冲突或超时错误。
type GatewayServiceError struct {
	HTTPStatus int
	Code       int64
	Message    string
}

func (e *GatewayServiceError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("Gateway 服务错误（HTTP %d, code %d）", e.HTTPStatus, e.Code)
}

type gatewayEnvelope[T any] struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
	Data    *T     `json:"data"`
}

func callGatewayConfigJSON[T any](
	ctx context.Context,
	gw *serviceclient.Client,
	method string,
	segments []string,
	body any,
) (T, error) {
	var zero T
	if gw == nil {
		return zero, &GatewayServiceError{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       5003,
			Message:    "设备网关未配置",
		}
	}
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return zero, fmt.Errorf("编码 Gateway 请求体失败: %w", err)
		}
		reader = bytes.NewReader(raw)
	}
	var req *http.Request
	var err error
	if reader != nil {
		req, err = gw.BuildRequest(ctx, method, segments, nil, reader)
	} else {
		req, err = gw.BuildRequest(ctx, method, segments, nil, nil)
	}
	if err != nil {
		return zero, err
	}
	resp, err := gw.Send(req)
	if err != nil {
		return zero, &GatewayServiceError{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       5003,
			Message:    "设备网关暂不可达或响应超时，请稍后重试",
		}
	}
	defer func() { _ = resp.Body.Close() }()

	env, decErr := serviceclient.BoundedDecode[gatewayEnvelope[T]](resp, 4<<20)
	if decErr != nil {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return zero, &GatewayServiceError{HTTPStatus: resp.StatusCode}
		}
		return zero, decErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || env.Code != 0 {
		return zero, &GatewayServiceError{
			HTTPStatus: resp.StatusCode,
			Code:       env.Code,
			Message:    env.Message,
		}
	}
	if env.Data == nil {
		return zero, errors.New("Gateway 响应缺少 data")
	}
	return *env.Data, nil
}

// ReadLiveConfig 调用 Gateway 实时读取在线设备当前参数（0xC5 + 0xE0）并刷新数据库快照。
func ReadLiveConfig(ctx context.Context, gw *serviceclient.Client, deviceID string) (LiveConfigReadReply, error) {
	return callGatewayConfigJSON[LiveConfigReadReply](
		ctx, gw, http.MethodPost,
		[]string{"api", "v1", "internal", "devices", deviceID, "config", "read"},
		nil,
	)
}

// TriggerConfigSync 调用 Gateway 立即将期望参数同步到在线设备。
func TriggerConfigSync(ctx context.Context, gw *serviceclient.Client, deviceID string, forceLocal bool) (ConfigSyncReply, error) {
	return callGatewayConfigJSON[ConfigSyncReply](
		ctx, gw, http.MethodPost,
		[]string{"api", "v1", "internal", "devices", deviceID, "config", "sync"},
		map[string]bool{"force_local": forceLocal},
	)
}

// TriggerRemoteControl 调用 Gateway 向在线且无在充端口的设备发送 0xA2 远程控制指令。
func TriggerRemoteControl(ctx context.Context, gw *serviceclient.Client, deviceID string, cmd dc589.RemoteControlCommand) (DeviceRemoteControlReply, error) {
	type gwRemoteReply struct {
		DeviceID  string `json:"device_id"`
		Action    uint8  `json:"action"`
		UpgradeID string `json:"upgrade_id"`
		Accepted  bool   `json:"accepted"`
		Message   string `json:"message"`
	}
	res, err := callGatewayConfigJSON[gwRemoteReply](
		ctx, gw, http.MethodPost,
		[]string{"api", "v1", "internal", "devices", deviceID, "remote-control"},
		map[string]any{
			"action":             cmd.Action,
			"use_new_upgrade_id": cmd.UseNewUpgradeID,
			"upgrade_id":         cmd.UpgradeID,
		},
	)
	if err != nil {
		return DeviceRemoteControlReply{}, err
	}
	actionName := "reset"
	switch res.Action {
	case dc589.RemoteControlUpgradeMode1:
		actionName = "upgrade_mode_1"
	case dc589.RemoteControlUpgradeMode2:
		actionName = "upgrade_mode_2"
	}
	return DeviceRemoteControlReply{
		DeviceID:  res.DeviceID,
		Action:    actionName,
		UpgradeID: res.UpgradeID,
		Accepted:  res.Accepted,
		Message:   res.Message,
	}, nil
}
