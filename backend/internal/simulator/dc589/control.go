package dc589

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"

	"wattharbor/internal/protocol/dc589"
)

const (
	controlRequestTimeout = 5 * time.Second
	controlMaxBodyBytes   = 4096
)

// ControlEvent 表示经本地环回 HTTP 或 TUI 递交的控制操作，字段名严格兼容既有控制契约。
type ControlEvent struct {
	Type           string             `json:"type"`
	Port           uint8              `json:"port"`
	PowerDeciwatts uint16             `json:"power_deciwatts"`
	TemperatureC   int16              `json:"temperature_c"`
	VoltageV       uint16             `json:"voltage_v"`
	Code           uint8              `json:"code"`
	Card           uint32             `json:"card"`
	Consumer       uint8              `json:"consumer"`
	Quantity       uint16             `json:"quantity"`
	Config         *dc589.ConfigTable `json:"config"`
}

// ParseControlEvent 解析并严格校验单个本地控制事件，拒绝未知字段或越界类型。
func ParseControlEvent(raw []byte) (ControlEvent, error) {
	if len(raw) > controlMaxBodyBytes {
		return ControlEvent{}, fmt.Errorf("请求体超过 %d 字节上限", controlMaxBodyBytes)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ControlEvent{}, fmt.Errorf("解析控制事件失败: %w", err)
	}
	if fields == nil {
		return ControlEvent{}, errors.New("控制事件不能为空")
	}
	var ev ControlEvent
	if err := decodeStrictJSON(raw, &ev); err != nil {
		return ControlEvent{}, err
	}
	var allowed map[string]struct{}
	switch ev.Type {
	case "state", "heartbeat", "request-config", "request-time", "disconnect", "restart":
		allowed = map[string]struct{}{"type": {}}
	case "power":
		if _, ok := fields["port"]; !ok {
			return ControlEvent{}, errors.New("缺少 port 字段")
		}
		allowed = map[string]struct{}{"type": {}, "port": {}, "power_deciwatts": {}}
	case "plug", "unplug", "remove-card":
		if _, ok := fields["port"]; !ok {
			return ControlEvent{}, errors.New("缺少 port 字段")
		}
		allowed = map[string]struct{}{"type": {}, "port": {}}
	case "temperature":
		allowed = map[string]struct{}{"type": {}, "temperature_c": {}}
	case "voltage":
		allowed = map[string]struct{}{"type": {}, "voltage_v": {}}
	case "smoke":
		allowed = map[string]struct{}{"type": {}, "code": {}}
	case "fault":
		if _, ok := fields["port"]; !ok {
			return ControlEvent{}, errors.New("缺少 port 字段")
		}
		allowed = map[string]struct{}{"type": {}, "port": {}, "code": {}}
	case "card":
		if _, ok := fields["port"]; !ok {
			return ControlEvent{}, errors.New("缺少 port 字段")
		}
		if _, ok := fields["card"]; !ok {
			return ControlEvent{}, errors.New("缺少 card 字段")
		}
		allowed = map[string]struct{}{"type": {}, "port": {}, "card": {}}
	case "balance":
		if _, ok := fields["card"]; !ok {
			return ControlEvent{}, errors.New("缺少 card 字段")
		}
		allowed = map[string]struct{}{"type": {}, "card": {}}
	case "config":
		if ev.Config == nil {
			return ControlEvent{}, errors.New("缺少 config 字段")
		}
		allowed = map[string]struct{}{"type": {}, "config": {}}
	case "local-start":
		if _, ok := fields["port"]; !ok {
			return ControlEvent{}, errors.New("缺少 port 字段")
		}
		allowed = map[string]struct{}{"type": {}, "port": {}, "consumer": {}, "card": {}, "quantity": {}}
	default:
		return ControlEvent{}, fmt.Errorf("未知的控制事件类型: %q", ev.Type)
	}
	for k := range fields {
		if _, ok := allowed[k]; !ok {
			return ControlEvent{}, fmt.Errorf("事件 %q 不允许未知字段 %q", ev.Type, k)
		}
	}
	return ev, nil
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("JSON 存在多余内容")
	}
	return nil
}

// ControlRequest 表示投递给设备主循环串行执行的控制请求及一次性回复通道。
type ControlRequest struct {
	Event ControlEvent
	Reply chan ControlReply
}

// ControlReply 表示设备主循环处理单个控制请求的结果。
type ControlReply struct {
	Snapshot *Snapshot
	ErrMsg   string
}

// PortReply 描述单个物理端口的状态、功率、故障及贴卡卡号。
type PortReply struct {
	Connected      bool   `json:"connected"`
	PowerDeciwatts uint16 `json:"power_deciwatts"`
	Fault          uint8  `json:"fault"`
	PresentCard    uint32 `json:"present_card"`
}

// EffectivePower 返回端口当前实际输出功率（拔出或故障时为 0），单位 0.1 W。
func (p PortReply) EffectivePower() uint16 {
	if p.Connected && p.Fault == 0 {
		return p.PowerDeciwatts
	}
	return 0
}

// ChargeReply 描述控制端返回或快照保存的活动订单摘要。
type ChargeReply struct {
	Port   uint8    `json:"Port"`
	Order  [8]uint8 `json:"Order"`
	Mode   uint8    `json:"Mode"`
	Energy uint64   `json:"Energy"`
}

// TerminalStatus 保存仅供终端 UI 展示的设备状态摘要，不输出到 HTTP JSON。
type TerminalStatus struct {
	BoardID string   `json:"-"`
	Starts  int      `json:"-"`
	Ends    int      `json:"-"`
	Faults  int      `json:"-"`
	Log     []string `json:"-"`
}

// Snapshot 为模拟板通过本地控制接口对外暴露的完整状态视图。
type Snapshot struct {
	Online               bool                  `json:"online"`
	VoltageV             uint16                `json:"voltage_v"`
	TemperatureC         int16                 `json:"temperature_c"`
	Smoke                bool                  `json:"smoke"`
	TemperatureGuard     uint8                 `json:"temperature_guard"`
	Cards                map[uint32]CardStatus `json:"cards"`
	Config               dc589.ConfigTable     `json:"config"`
	RemovePowerDeciwatts uint16                `json:"remove_power_deciwatts"`
	Ports                map[uint8]PortReply   `json:"ports"`
	Charging             []ChargeReply         `json:"charging"`
	HeartbeatSeconds     uint16                `json:"heartbeat_seconds"`
	Terminal             TerminalStatus        `json:"-"`
}

type controlEnvelope struct {
	State *Snapshot `json:"state,omitempty"`
	Error string    `json:"error,omitempty"`
}

// BindControl 打开本地环回 HTTP 控制端口（拒绝非环回地址）。
func BindControl(address string) (net.Listener, error) {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return nil, fmt.Errorf("无效的控制地址，格式为 IP:端口: %w", err)
	}
	if !ap.Addr().IsLoopback() {
		return nil, errors.New("控制接口只能监听环回地址")
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", ap.String())
	if err != nil {
		return nil, fmt.Errorf("绑定控制接口失败: %w", err)
	}
	return ln, nil
}

// ControlHandler 构建处理 GET /state 与 POST /events 的 HTTP 处理器。
func ControlHandler(input chan<- ControlRequest) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /state", func(w http.ResponseWriter, r *http.Request) {
		dispatchControl(w, r.Context(), input, ControlEvent{Type: "state"})
	})
	mux.HandleFunc("POST /events", func(w http.ResponseWriter, r *http.Request) {
		limited := http.MaxBytesReader(w, r.Body, controlMaxBodyBytes)
		body, err := io.ReadAll(limited)
		if err != nil {
			writeControlJSON(w, http.StatusBadRequest, controlEnvelope{Error: err.Error()})
			return
		}
		ev, err := ParseControlEvent(body)
		if err != nil {
			writeControlJSON(w, http.StatusBadRequest, controlEnvelope{Error: err.Error()})
			return
		}
		dispatchControl(w, r.Context(), input, ev)
	})
	return mux
}

// ServeControl 启动本地控制 HTTP 服务直至上下文取消或监听错误。
func ServeControl(ctx context.Context, ln net.Listener, input chan<- ControlRequest) error {
	srv := &http.Server{
		Handler:           ControlHandler(input),
		ReadHeaderTimeout: 5 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("运行控制接口失败: %w", err)
			return
		}
		errCh <- nil
	}()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return <-errCh
	case err := <-errCh:
		return err
	}
}

// ExecuteControl 向设备主循环投递单个控制操作并等待结果（超时或通道关闭返回 nil）。
func ExecuteControl(ctx context.Context, input chan<- ControlRequest, ev ControlEvent) (*Snapshot, string, bool) {
	reqCtx, cancel := context.WithTimeout(ctx, controlRequestTimeout)
	defer cancel()

	replyCh := make(chan ControlReply, 1)
	req := ControlRequest{Event: ev, Reply: replyCh}
	select {
	case input <- req:
	case <-reqCtx.Done():
		return nil, "", false
	}
	select {
	case res := <-replyCh:
		return res.Snapshot, res.ErrMsg, true
	case <-reqCtx.Done():
		return nil, "", false
	}
}

func dispatchControl(w http.ResponseWriter, ctx context.Context, input chan<- ControlRequest, ev ControlEvent) {
	snap, errMsg, ok := ExecuteControl(ctx, input, ev)
	if !ok {
		writeControlJSON(w, http.StatusServiceUnavailable, controlEnvelope{Error: "设备暂不可用"})
		return
	}
	if errMsg != "" {
		writeControlJSON(w, http.StatusBadRequest, controlEnvelope{Error: errMsg})
		return
	}
	writeControlJSON(w, http.StatusOK, controlEnvelope{State: snap})
}

func writeControlJSON(w http.ResponseWriter, status int, env controlEnvelope) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(env)
}
