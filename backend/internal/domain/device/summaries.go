// Package device 提供向 Gateway 拉取运行时设备摘要与扫码状态核对的核心共享逻辑。
package device

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"wattharbor/internal/platform/serviceclient"
)

// Port 表示 Gateway 上报的单个物理端口实时状态。
type Port struct {
	PortNo     uint8      `json:"port_no"`
	StatusCode *uint8     `json:"status_code"`
	StatusAt   *time.Time `json:"status_at,omitempty"`
}

// Summary 表示 Gateway 返回的设备在线/心跳/信号及端口摘要。
type Summary struct {
	DeviceID           string     `json:"device_id"`
	VendorName         *string    `json:"vendor_name"`
	Online             bool       `json:"online"`
	LastHeartbeatAt    *time.Time `json:"last_heartbeat_at,omitempty"`
	SignalStrength     *uint8     `json:"signal_strength"`
	SignalAt           *time.Time `json:"signal_at,omitempty"`
	AvailablePortCount *uint32    `json:"available_port_count"`
	Ports              []Port     `json:"ports"`
}

type summariesReply struct {
	Items []Summary `json:"items"`
}

type onlineDevicesReply struct {
	DeviceIDs []string `json:"device_ids"`
}

// ReadOnlineDeviceIDs 从 Gateway 读取当前存在活动 TCP 会话的设备编号快照（5 秒超时）。
func ReadOnlineDeviceIDs(ctx context.Context, gw *serviceclient.Client) ([]string, error) {
	if gw == nil {
		return nil, errors.New("gateway 未配置")
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	reply, err := serviceclient.DoJSON[onlineDevicesReply](
		reqCtx, gw, http.MethodGet,
		[]string{"api", "v1", "internal", "online-devices"},
		nil, nil,
	)
	if err != nil {
		return nil, err
	}
	if reply.DeviceIDs == nil {
		return []string{}, nil
	}
	return reply.DeviceIDs, nil
}

// ReadSummaries 分批（每批最多 100 台，整体 5s 超时）从 Gateway 读取已授权设备摘要。
// 缺失摘要继续作为未知状态返回，不中断主流程。
func ReadSummaries(ctx context.Context, gw *serviceclient.Client, ids []string) map[string]Summary {
	out := make(map[string]Summary, len(ids))
	if gw == nil || len(ids) == 0 {
		return out
	}
	budgetCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	for i := 0; i < len(ids); i += 100 {
		if budgetCtx.Err() != nil {
			break
		}
		end := min(i+100, len(ids))
		batch, err := fetchSummaryBatch(budgetCtx, gw, ids[i:end])
		if err != nil {
			continue
		}
		for _, item := range batch {
			out[item.DeviceID] = item
		}
	}
	return out
}

func fetchSummaryBatch(ctx context.Context, gw *serviceclient.Client, ids []string) ([]Summary, error) {
	expected := make(map[string]struct{}, len(ids))
	q := url.Values{}
	for _, id := range ids {
		expected[id] = struct{}{}
		q.Add("device_id", id)
	}
	reply, err := serviceclient.DoJSON[summariesReply](
		ctx, gw, http.MethodGet,
		[]string{"api", "v1", "internal", "device-summaries"},
		q, nil,
	)
	if err != nil {
		return nil, err
	}
	for _, item := range reply.Items {
		if _, ok := expected[item.DeviceID]; !ok {
			return nil, serviceclient.ErrResponseTooLarge
		}
		delete(expected, item.DeviceID)
	}
	return reply.Items, nil
}
