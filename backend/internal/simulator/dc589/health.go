package dc589

import (
	"time"

	"wattharbor/internal/protocol/dc589"
)

// Sensors 描述模拟板的整机传感器读数与高温保护配置，默认值与原模拟器一致。
type Sensors struct {
	// VoltageV 为输入电压读数，单位 V。
	VoltageV uint16 `json:"voltage_v"`
	// TemperatureC 为当前摄氏温度，合法范围 -50 至 205。
	TemperatureC int16 `json:"temperature_c"`
	// Smoke 表示当前是否触发烟感报警。
	Smoke bool `json:"smoke"`
	// TemperatureGuard 为高温保护阈值，合法范围 50 至 100 °C；0xFF 表示关闭保护。
	TemperatureGuard uint8 `json:"temperature_guard"`
}

// DefaultSensors 返回默认正常传感器读数（220 V、25 °C、无烟感、80 °C 保护）。
func DefaultSensors() Sensors {
	return Sensors{
		VoltageV:         220,
		TemperatureC:     25,
		Smoke:            false,
		TemperatureGuard: 80,
	}
}

// Valid 校验传感器温度与高温保护阈值是否符合协议约束。
func (s Sensors) Valid() bool {
	if s.TemperatureC < -50 || s.TemperatureC > 205 {
		return false
	}
	return (s.TemperatureGuard >= 50 && s.TemperatureGuard <= 100) || s.TemperatureGuard == 0xff
}

// Telemetry 合成 A4 与 B1 报文中的整机状态位掩码与读数。
// 高温位与烟感位独立置位，可同时为 1；当高温保护关闭（0xFF）时不会置位高温。
func (s Sensors) Telemetry() dc589.DeviceTelemetry {
	var status uint8
	if s.TemperatureGuard != 0xff && s.TemperatureC >= int16(s.TemperatureGuard) {
		status |= dc589.TelemetryHighTemperature
	}
	if s.Smoke {
		status |= dc589.TelemetrySmoke
	}
	return dc589.DeviceTelemetry{
		Status:       status,
		VoltageV:     s.VoltageV,
		TemperatureC: s.TemperatureC,
	}
}

// TemperatureFaultCode 返回高温触发 C0 故障上报时的故障码（0xAA 或 0）。
func (s Sensors) TemperatureFaultCode() uint8 {
	if (s.Telemetry().Status & dc589.TelemetryHighTemperature) != 0 {
		return 0xaa
	}
	return 0
}

// FaultQueue 保存同一报告端口等待 C1 确认的 C0 帧队列。
type FaultQueue struct {
	// Frames 按生成顺序保存待确认的 C0 帧，队首为当前正在等待确认的帧。
	Frames []dc589.Frame
	// SentAt 记录队首在当前 TCP 连接发送的时刻；未发送或重连后为 nil。
	SentAt *time.Time
}

// FaultReports 按端口维护待确认的 C0 本地故障队列。
type FaultReports struct {
	// Queues 按端口号（1..20 或 0xFF 整机）分队列投递。
	Queues map[uint8]*FaultQueue
}

// Push 校验 C0 帧端口号并排入对应端口队列尾部。
func (f *FaultReports) Push(frame dc589.Frame) error {
	port, err := dc589.FaultPort(frame)
	if err != nil {
		return err
	}
	if f.Queues == nil {
		f.Queues = make(map[uint8]*FaultQueue)
	}
	q, ok := f.Queues[port]
	if !ok {
		q = &FaultQueue{}
		f.Queues[port] = q
	}
	q.Frames = append(q.Frames, frame)
	return nil
}

// Acknowledge 仅在当前连接已发送该端口队首 C0 且 C1 成功时出队并返回 true。
func (f *FaultReports) Acknowledge(frame dc589.Frame) bool {
	port, ok := dc589.ParseFaultAck(frame)
	if !ok || f.Queues == nil {
		return false
	}
	q, exists := f.Queues[port]
	if !exists || q.SentAt == nil {
		return false
	}
	q.SentAt = nil
	if len(q.Frames) > 0 {
		q.Frames = q.Frames[1:]
	}
	if len(q.Frames) == 0 {
		delete(f.Queues, port)
	}
	return true
}

// TimedOut 判断是否有任意端口的队首 C0 在当前连接发送后等待 C1 超时。
func (f *FaultReports) TimedOut(now time.Time, limit time.Duration) bool {
	for _, q := range f.Queues {
		if q.SentAt != nil && now.Sub(*q.SentAt) >= limit {
			return true
		}
	}
	return false
}

// TotalFrames 返回所有端口队列中待确认的 C0 帧总数。
func (f *FaultReports) TotalFrames() int {
	total := 0
	for _, q := range f.Queues {
		total += len(q.Frames)
	}
	return total
}

// Health 持有模拟板当前传感器读数与待确认故障队列。
type Health struct {
	Sensors Sensors
	Faults  FaultReports
}

// DefaultHealth 返回默认传感器读数和空故障队列的整机健康状态。
func DefaultHealth() Health {
	return Health{
		Sensors: DefaultSensors(),
	}
}
