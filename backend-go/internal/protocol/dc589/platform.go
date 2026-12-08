package dc589

import (
	"encoding/binary"
	"time"
)

const (
	// CmdRegister 为设备发起注册的指令 A0。
	CmdRegister uint8 = 0xa0
	// CmdHeartbeat 为设备上报心跳的指令 A4。
	CmdHeartbeat uint8 = 0xa4
	// CmdHeartbeatSettingReply 为设备确认心跳设置的指令 A7。
	CmdHeartbeatSettingReply uint8 = 0xa7
	// CmdTimeRequest 为设备请求平台时间的指令 A8。
	CmdTimeRequest uint8 = 0xa8
	// CmdStartReceipt 为设备返回远程启动结果的指令 B8。
	CmdStartReceipt uint8 = 0xb8
	// CmdStopReceipt 为设备返回远程停止结果的指令 BA。
	CmdStopReceipt uint8 = 0xba
	// CmdChargeEnded 为设备主动上报充电结束的指令 BB。
	CmdChargeEnded uint8 = 0xbb
)

// Registration 表示 A0 注册报文解析出的设备身份与固件字段。
type Registration struct {
	// BoardID 为保留前导零的 16 位十进制板号。
	BoardID string
	// HardwareVersion 为硬件版本原始 8 字节。
	HardwareVersion [8]byte
	// SoftwareID 为软件标识原始 8 字节。
	SoftwareID [8]byte
	// SoftwareVersion 为小端编码固件版本号。
	SoftwareVersion uint16
	// ModuleID 为 16 位大写十六进制通信模块标识。
	ModuleID string
	// SIM 为 20 位大写十六进制 SIM 标识。
	SIM string
	// Signal 为设备上报原始信号值。
	Signal uint8
}

// Heartbeat 表示 A4 心跳帧的解析结果，包含身份与可选扩展遥测分片。
type Heartbeat struct {
	// BoardID 为保留前导零的 16 位十进制板号。
	BoardID string
	// ModuleID 为 16 位大写十六进制通信模块标识。
	ModuleID string
	// Signal 为设备上报原始信号值。
	Signal uint8
	// Telemetry 为 nil 表示短心跳，非 nil 表示扩展心跳遥测分片。
	Telemetry *HeartbeatTelemetry
}

// HeartbeatTelemetry 表示扩展 A4 分片中的整机读数、全部端口状态和本帧计量。
type HeartbeatTelemetry struct {
	// Device 为整机状态位、电压和温度。
	Device DeviceTelemetry
	// PortStates 为按端口号升序排列的原始状态码切片（下标 0 对应端口 1）。
	PortStates []uint8
	// ChargingPortCount 为所有分片合计的在充端口总数，可大于本帧 Meters 长度。
	ChargingPortCount uint8
	// Meters 为本帧携带的独立计量读数，缺失端口不补零。
	Meters []PortMeter
}

// ParseRegistration 解析 45 字节 A0 注册帧（板号限十进制 BCD，模块及 SIM 兼容十六进制）。
func ParseRegistration(f Frame) (Registration, error) {
	if f.Command != CmdRegister || len(f.Data) != 45 {
		return Registration{}, payloadErr("A0 注册报文")
	}
	boardID, err := decimalIdentifier(f.Data[0:8])
	if err != nil {
		return Registration{}, err
	}
	var hw, sw [8]byte
	copy(hw[:], f.Data[8:16])
	copy(sw[:], f.Data[16:24])
	return Registration{
		BoardID:         boardID,
		HardwareVersion: hw,
		SoftwareID:      sw,
		SoftwareVersion: binary.LittleEndian.Uint16(f.Data[24:26]),
		ModuleID:        hexIdentifier(f.Data[26:34]),
		SIM:             hexIdentifier(f.Data[34:44]),
		Signal:          f.Data[44],
	}, nil
}

// ParseHeartbeat 解析 A4 短心跳或扩展心跳分片，不推断分片缺失端口的测量值。
func ParseHeartbeat(f Frame) (Heartbeat, error) {
	if f.Command != CmdHeartbeat || len(f.Data) < 17 {
		return Heartbeat{}, payloadErr("A4 心跳报文")
	}
	boardID, err := decimalIdentifier(f.Data[0:8])
	if err != nil {
		return Heartbeat{}, err
	}
	hb := Heartbeat{
		BoardID:  boardID,
		ModuleID: hexIdentifier(f.Data[8:16]),
		Signal:   f.Data[16],
	}
	if len(f.Data) > 17 {
		telemetry, err := parseTelemetry(f.Data[17:])
		if err != nil {
			return Heartbeat{}, err
		}
		hb.Telemetry = &telemetry
	}
	return hb, nil
}

func parseTelemetry(data []byte) (HeartbeatTelemetry, error) {
	if len(data) < 5 {
		return HeartbeatTelemetry{}, payloadErr("A4 整机遥测")
	}
	status := data[0]
	volts := binary.LittleEndian.Uint16(data[1:3])
	temp := int16(data[3]) - 50
	portCount := int(data[4])
	tail := data[5:]
	if portCount < 1 || portCount > 64 || len(tail) <= portCount {
		return HeartbeatTelemetry{}, payloadErr("A4 端口数")
	}
	states := append([]uint8(nil), tail[:portCount]...)
	total := tail[portCount]
	meterBytes := tail[portCount+1:]
	if len(meterBytes)%13 != 0 {
		return HeartbeatTelemetry{}, payloadErr("A4 充电端口计量长度")
	}
	recordCount := len(meterBytes) / 13
	if recordCount > int(total) || int(total) > portCount {
		return HeartbeatTelemetry{}, payloadErr("A4 充电端口计量长度")
	}
	var seen [64]bool
	meters := make([]PortMeter, 0, recordCount)
	for i := 0; i < recordCount; i++ {
		rec := meterBytes[i*13 : (i+1)*13]
		port := rec[0]
		remSec := rec[3]
		chgSec := rec[6]
		if port < 1 || int(port) > portCount || seen[port-1] || remSec > 59 || chgSec > 59 {
			return HeartbeatTelemetry{}, payloadErr("A4 充电端口计量")
		}
		seen[port-1] = true
		meters = append(meters, PortMeter{
			Port:             port,
			RemainingSeconds: uint32(binary.LittleEndian.Uint16(rec[1:3]))*60 + uint32(remSec),
			ChargedSeconds:   uint32(binary.LittleEndian.Uint16(rec[4:6]))*60 + uint32(chgSec),
			RemainingWh:      binary.LittleEndian.Uint16(rec[7:9]),
			ChargedWh:        binary.LittleEndian.Uint16(rec[9:11]),
			PowerDeciwatts:   binary.LittleEndian.Uint16(rec[11:13]),
		})
	}
	return HeartbeatTelemetry{
		Device: DeviceTelemetry{
			Status:       status,
			VoltageV:     volts,
			TemperatureC: temp,
		},
		PortStates:        states,
		ChargingPortCount: total,
		Meters:            meters,
	}, nil
}

func hexIdentifier(data []byte) string {
	const digits = "0123456789ABCDEF"
	buf := make([]byte, len(data)*2)
	for i, b := range data {
		buf[i*2] = digits[b>>4]
		buf[i*2+1] = digits[b&0x0f]
	}
	return string(buf)
}

func decimalIdentifier(data []byte) (string, error) {
	for _, b := range data {
		if b>>4 > 9 || b&0x0f > 9 {
			return "", payloadErr("板号 BCD")
		}
	}
	return hexIdentifier(data), nil
}

// RegistrationReply 构造 A1 注册成功响应帧，包含平台新分配会话号与北京时间。
func RegistrationReply(session [6]byte, now time.Time) (Frame, error) {
	clk, err := encodeTime(now)
	if err != nil {
		return Frame{}, err
	}
	data := make([]byte, 0, 7)
	data = append(data, 0)
	data = append(data, clk[:]...)
	return Frame{Command: 0xa1, Session: session, Data: data}, nil
}

// HeartbeatReply 构造 A5 心跳确认帧，回显收到 A4 帧的会话号。
func HeartbeatReply(session [6]byte) Frame {
	return Frame{Command: CmdHeartbeatAck, Session: session, Data: []byte{1}}
}

// SetHeartbeat 构造 A6 心跳周期设置帧；seconds 必须大于 0。
func SetHeartbeat(session [6]byte, seconds uint16, telemetry bool) (Frame, error) {
	if seconds == 0 {
		return Frame{}, payloadErr("A6 心跳周期")
	}
	var flag uint8
	if telemetry {
		flag = 1
	}
	data := make([]byte, 3)
	binary.LittleEndian.PutUint16(data[0:2], seconds)
	data[2] = flag
	return Frame{Command: CmdHeartbeatSetting, Session: session, Data: data}, nil
}

// HeartbeatSettingAccepted 解析 A7 心跳设置应答；单字节 0 返回 true，其它单字节返回 false，非单字节报错。
func HeartbeatSettingAccepted(f Frame) (bool, error) {
	if f.Command != CmdHeartbeatSettingReply || len(f.Data) != 1 {
		return false, payloadErr("A7 心跳设置确认")
	}
	return f.Data[0] == 0, nil
}

// ClockReply 构造 A9 校时响应帧，回显 A8 会话号并下发当前北京时间。
func ClockReply(session [6]byte, now time.Time) (Frame, error) {
	clk, err := encodeTime(now)
	if err != nil {
		return Frame{}, err
	}
	return Frame{Command: CmdTimeReply, Session: session, Data: clk[:]}, nil
}

// FaultEvent 为平台解析 C0 故障帧后保留的原始端口及扩展故障码。
type FaultEvent struct {
	Port uint8
	Code uint8
}

// ParseFault 解析任意 5 字节 C0 故障上报（兼容厂商扩展码及非零会话）。
func ParseFault(f Frame) (FaultEvent, error) {
	if f.Command != CmdFault || len(f.Data) != 5 {
		return FaultEvent{}, payloadErr("C0 故障上报")
	}
	return FaultEvent{Port: f.Data[0], Code: f.Data[1]}, nil
}

// FaultReply 构造 C1 故障确认帧，回显请求会话号与端口号。
func FaultReply(session [6]byte, port uint8) Frame {
	return Frame{Command: CmdFaultAck, Session: session, Data: []byte{0, port}}
}

// CommandReceipt 为 B8/BA 设备回执的端口与原始结果码（命令会话在帧头）。
type CommandReceipt struct {
	Port uint8
	Code uint8
}

// ParseCommandReceipt 解码 B8 或 BA 的固定两字节回执。
func ParseCommandReceipt(f Frame) (CommandReceipt, error) {
	if (f.Command != CmdStartReceipt && f.Command != CmdStopReceipt) || len(f.Data) != 2 {
		return CommandReceipt{}, payloadErr("B8/BA 指令回执")
	}
	return CommandReceipt{Port: f.Data[1], Code: f.Data[0]}, nil
}

// EndReport 为平台解码 44 字节 BB 结束报文提取的身份、时间与最终计量。
type EndReport struct {
	Port           uint8
	Order          string
	StartedAt      time.Time
	EndedAt        time.Time
	ChargedSeconds uint32
	ChargedWh      uint16
	PowerDeciwatts uint16
	StopReason     uint8
	Consumer       uint8
}

// ParseEndReport 解码 44 字节 BB 结束报告；支持档位 0..=8，校验时间顺序与秒数边界。
func ParseEndReport(f Frame) (EndReport, error) {
	if f.Command != CmdChargeEnded || len(f.Data) != 44 {
		return EndReport{}, payloadErr("BB 结束上报")
	}
	d := f.Data
	if d[1] == 0 || d[24] > 59 || d[28] > 59 || d[41] > 8 {
		return EndReport{}, payloadErr("BB 结束上报")
	}
	order, err := decimalIdentifier(d[2:10])
	if err != nil {
		return EndReport{}, err
	}
	startedAt, err := parseTime(d[10:16])
	if err != nil {
		return EndReport{}, err
	}
	endedAt, err := parseTime(d[16:22])
	if err != nil {
		return EndReport{}, err
	}
	if endedAt.Before(startedAt) {
		return EndReport{}, payloadErr("BB 结束时间早于开始时间")
	}
	return EndReport{
		Port:           d[1],
		Order:          order,
		StartedAt:      startedAt,
		EndedAt:        endedAt,
		ChargedSeconds: uint32(binary.LittleEndian.Uint16(d[26:28]))*60 + uint32(d[28]),
		ChargedWh:      binary.LittleEndian.Uint16(d[32:34]),
		PowerDeciwatts: binary.LittleEndian.Uint16(d[42:44]),
		StopReason:     d[40],
		Consumer:       d[29],
	}, nil
}

// EndReportReply 构造 BC 结束确认帧。
func EndReportReply(session [6]byte, port uint8) Frame {
	return Frame{Command: CmdChargeEndAck, Session: session, Data: []byte{0, port}}
}

// StartFrame 校验启动参数并构造平台下发的 B7 远程启动帧。
func StartFrame(session [6]byte, cmd StartCommand) (Frame, error) {
	if cmd.Port == 0 || cmd.Quantity == 0 ||
		(cmd.Mode != 0 && cmd.Mode != 1 && cmd.Mode != 4) ||
		!IsBCDOrder(cmd.Order) {
		return Frame{}, payloadErr("B7 启动参数")
	}
	var consumer uint8
	switch {
	case cmd.Consumer == 3 && cmd.Card != 0:
		consumer = 3
	case (cmd.Consumer == 0 || cmd.Consumer == 2) && cmd.Card == 0 && cmd.CardBalance == 0:
		consumer = 2
	default:
		return Frame{}, payloadErr("B7 消费类型或卡参数")
	}
	data := make([]byte, 0, 19)
	data = append(data, cmd.Port)
	data = append(data, cmd.Order[:]...)
	data = append(data, cmd.Mode, consumer)
	data = binary.LittleEndian.AppendUint16(data, cmd.Quantity)
	data = binary.LittleEndian.AppendUint32(data, cmd.Card)
	data = binary.LittleEndian.AppendUint16(data, cmd.CardBalance)
	return Frame{Command: CmdStartCharge, Session: session, Data: data}, nil
}

// StopFrame 构造平台下发的 B9 远程停止帧（应在命令持久化后发送）。
func StopFrame(session [6]byte, port uint8) (Frame, error) {
	if port == 0 {
		return Frame{}, payloadErr("B9 端口号")
	}
	return Frame{Command: CmdStopCharge, Session: session, Data: []byte{port}}, nil
}
