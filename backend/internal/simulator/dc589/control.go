package dc589

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"wattharbor/internal/protocol/dc589"
)

const (
	controlRequestTimeout = 5 * time.Second
	controlMaxBodyBytes   = 4096
)

// ControlEvent 表示递交给模拟器实例执行的控制操作或运行期热更新请求。
type ControlEvent struct {
	Type                  string             `json:"type"`
	Port                  uint8              `json:"port"`
	PowerDeciwatts        uint16             `json:"power_deciwatts"`
	TemperatureC          int16              `json:"temperature_c"`
	VoltageV              uint16             `json:"voltage_v"`
	Code                  uint8              `json:"code"`
	Card                  uint32             `json:"card"`
	Consumer              uint8              `json:"consumer"`
	Quantity              uint16             `json:"quantity"`
	Config                *dc589.ConfigTable `json:"config"`
	RemovePowerDeciwatts  uint16             `json:"remove_power_deciwatts"`
	Scenario              *string            `json:"scenario,omitempty"`
	HeartbeatSeconds      *uint16            `json:"heartbeat_seconds,omitempty"`
	ReconnectAfterSeconds *uint16            `json:"reconnect_after_seconds,omitempty"`
	FaultAfterSeconds     *uint16            `json:"fault_after_seconds,omitempty"`
	DefaultPowerDeciwatts *uint16            `json:"default_power_deciwatts,omitempty"`
	ApplyPowerToPorts     bool               `json:"apply_power_to_ports,omitempty"`
}

// ParseControlEvent 解析并严格校验单个控制事件，拒绝未知字段或越界类型。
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
	case "remove-power":
		if _, ok := fields["remove_power_deciwatts"]; !ok {
			return ControlEvent{}, errors.New("缺少 remove_power_deciwatts 字段")
		}
		if ev.RemovePowerDeciwatts == dc589.PowerControlFailure {
			return ControlEvent{}, errors.New("移除检测功率不能使用失败标记")
		}
		allowed = map[string]struct{}{"type": {}, "remove_power_deciwatts": {}}
	case "runtime-tuning":
		if err := validateRuntimeTuning(ev); err != nil {
			return ControlEvent{}, err
		}
		allowed = map[string]struct{}{
			"type":                    {},
			"scenario":                {},
			"heartbeat_seconds":       {},
			"reconnect_after_seconds": {},
			"fault_after_seconds":     {},
			"default_power_deciwatts": {},
			"apply_power_to_ports":    {},
		}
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

func validateRuntimeTuning(ev ControlEvent) error {
	if ev.Scenario != nil {
		if _, err := ParseScenario(*ev.Scenario); err != nil {
			return err
		}
	}
	if ev.HeartbeatSeconds != nil && *ev.HeartbeatSeconds < 1 {
		return errors.New("心跳间隔必须大于等于 1 秒")
	}
	if ev.ReconnectAfterSeconds != nil && *ev.ReconnectAfterSeconds < 1 {
		return errors.New("重连等待时间必须大于等于 1 秒")
	}
	if ev.FaultAfterSeconds != nil && *ev.FaultAfterSeconds < 1 {
		return errors.New("故障延迟时间必须大于等于 1 秒")
	}
	if ev.DefaultPowerDeciwatts != nil && *ev.DefaultPowerDeciwatts < 1 {
		return errors.New("默认充电功率必须大于等于 1 (0.1W)")
	}
	return nil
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
	Port             uint8    `json:"port"`
	Order            [8]uint8 `json:"order"`
	OrderNo          string   `json:"order_no"`
	Mode             uint8    `json:"mode"`
	Consumer         uint8    `json:"consumer"`
	Card             uint32   `json:"card"`
	Band             uint8    `json:"band"`
	Energy           uint64   `json:"energy"`
	ChargedSeconds   uint32   `json:"charged_seconds"`
	RemainingSeconds uint32   `json:"remaining_seconds"`
	ChargedWh        uint16   `json:"charged_wh"`
	RemainingWh      uint16   `json:"remaining_wh"`
	PowerDeciwatts   uint16   `json:"power_deciwatts"`
}

// Snapshot 为模拟板对外暴露的完整实时状态快照。
type Snapshot struct {
	Online                bool                  `json:"online"`
	Registered            bool                  `json:"registered"`
	TimeSynced            bool                  `json:"time_synced"`
	HeartbeatConfirmed    bool                  `json:"heartbeat_confirmed"`
	LastError             string                `json:"last_error"`
	Scenario              string                `json:"scenario"`
	VoltageV              uint16                `json:"voltage_v"`
	TemperatureC          int16                 `json:"temperature_c"`
	Smoke                 bool                  `json:"smoke"`
	TemperatureGuard      uint8                 `json:"temperature_guard"`
	Cards                 map[uint32]CardStatus `json:"cards"`
	Config                dc589.ConfigTable     `json:"config"`
	RemovePowerDeciwatts  uint16                `json:"remove_power_deciwatts"`
	Ports                 map[uint8]PortReply   `json:"ports"`
	Charging              []ChargeReply         `json:"charging"`
	HeartbeatSeconds      uint16                `json:"heartbeat_seconds"`
	ReconnectAfterSeconds uint16                `json:"reconnect_after_seconds"`
	FaultAfterSeconds     uint16                `json:"fault_after_seconds"`
	DefaultPowerDeciwatts uint16                `json:"default_power_deciwatts"`
	PendingStarts         int                   `json:"pending_starts"`
	PendingEnds           int                   `json:"pending_ends"`
	PendingFaults         int                   `json:"pending_faults"`
}

// ExecuteControl 向设备主循环投递单个控制操作并等待结果（超时、取消或主循环退出返回 false）。
func ExecuteControl(ctx context.Context, input chan<- ControlRequest, done <-chan struct{}, ev ControlEvent) (*Snapshot, string, bool) {
	reqCtx, cancel := context.WithTimeout(ctx, controlRequestTimeout)
	defer cancel()

	replyCh := make(chan ControlReply, 1)
	req := ControlRequest{Event: ev, Reply: replyCh}
	select {
	case input <- req:
	case <-done:
		return nil, "", false
	case <-reqCtx.Done():
		return nil, "", false
	}
	select {
	case res := <-replyCh:
		return res.Snapshot, res.ErrMsg, true
	case <-done:
		return nil, "", false
	case <-reqCtx.Done():
		return nil, "", false
	}
}
