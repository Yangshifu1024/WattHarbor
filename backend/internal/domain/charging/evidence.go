package charging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"wattharbor/internal/platform/serviceclient"
)

const maxEvidenceBatch = 20

// EvidenceTarget 描述请求单端口心跳证据时的定位与游标参数。
type EvidenceTarget struct {
	DeviceID  string    `json:"device_id"`
	PortNo    uint8     `json:"port_no"`
	StartedAt time.Time `json:"started_at"`
	AfterID   uint64    `json:"after_id"`
}

// EvidencePage 描述 Gateway 返回的单端口心跳分页结果。
type EvidencePage struct {
	DeviceID    string  `json:"device_id"`
	PortNo      uint8   `json:"port_no"`
	Samples     []Event `json:"samples"`
	Complete    bool    `json:"complete"`
	LatestOnly  bool    `json:"latest_only"`
	NextAfterID uint64  `json:"next_after_id"`
}

type evidenceReply struct {
	Evidence []EvidencePage `json:"evidence"`
}

type evidenceRequest struct {
	Requests  []EvidenceTarget `json:"requests"`
	PageSize  *int             `json:"page_size,omitempty"`
	LiveUntil *time.Time       `json:"live_until,omitempty"`
}

type deferralReply struct {
	Deferred bool `json:"deferred"`
}

// ErrBadGatewayRequest 表示 Gateway 明确返回 HTTP 400（如批量中包含窗口外目标），便于调用方二分拆分。
var ErrBadGatewayRequest = errors.New("Gateway 返回 HTTP 400")

// ReadLiveEvidence 批量查询截至 until 时刻的心跳证据。
func ReadLiveEvidence(ctx context.Context, gw *serviceclient.Client, targets []EvidenceTarget, until time.Time) ([]EvidencePage, error) {
	u := until.UTC()
	return requestEvidence(ctx, gw, targets, nil, &u)
}

// ReadEvidencePages 分页读取历史/停机心跳证据。
func ReadEvidencePages(ctx context.Context, gw *serviceclient.Client, targets []EvidenceTarget, pageSize *int) ([]EvidencePage, error) {
	return requestEvidence(ctx, gw, targets, pageSize, nil)
}

func requestEvidence(ctx context.Context, gw *serviceclient.Client, targets []EvidenceTarget, pageSize *int, until *time.Time) ([]EvidencePage, error) {
	if gw == nil || len(targets) < 1 || len(targets) > maxEvidenceBatch {
		return nil, errors.New("计量证据目标数无效")
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	body := evidenceRequest{
		Requests:  targets,
		PageSize:  pageSize,
		LiveUntil: until,
	}
	// 先手工发送以便精确区分 400 与其他状态并按 4MiB 限制解码。
	pages, err := postEvidence(reqCtx, gw, body)
	if err != nil {
		return nil, err
	}
	if len(pages) != len(targets) {
		return nil, errors.New("计量证据批次长度不符")
	}
	for i, page := range pages {
		t := targets[i]
		if page.DeviceID != t.DeviceID ||
			page.PortNo != t.PortNo ||
			len(page.Samples) > MaxPageSamples ||
			!(page.Complete || page.NextAfterID > t.AfterID || (until != nil && page.LatestOnly && len(page.Samples) <= 1)) {
			return nil, errors.New("计量证据端口或分页无效")
		}
	}
	return pages, nil
}

func postEvidence(ctx context.Context, gw *serviceclient.Client, body evidenceRequest) ([]EvidencePage, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := gw.BuildRequest(ctx, http.MethodPost, []string{"api", "v1", "internal", "charging-evidence"}, nil, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	resp, err := gw.Send(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusBadRequest {
		return nil, ErrBadGatewayRequest
	}
	reply, err := serviceclient.BoundedJSON[evidenceReply](resp, http.StatusOK, 4<<20)
	if err != nil {
		return nil, err
	}
	return reply.Evidence, nil
}

// DeferSyncDelivery 通知 Gateway 将暂未消化成功的回执记录退避，避免阻塞队列后续条目。
// 只有 Gateway 确认退避时才返回成功。
func DeferSyncDelivery(ctx context.Context, gw *serviceclient.Client, kind, key, category string) error {
	if gw == nil {
		return errors.New("缺少 Gateway 客户端")
	}
	reply, err := serviceclient.DoJSON[deferralReply](
		ctx, gw, http.MethodPost,
		[]string{"api", "v1", "internal", "sync-deliveries", "defer"},
		nil, map[string]any{
			"kind":     kind,
			"key":      key,
			"category": category,
		},
	)
	if err != nil {
		return err
	}
	if !reply.Deferred {
		return errors.New("Gateway 未确认回执退避")
	}
	return nil
}
