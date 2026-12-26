package dc589

import (
	"encoding/binary"
	"time"
)

// BeijingLocation 为 DC589 协议与民用时区约定的北京时间（UTC+08:00）。
var BeijingLocation = time.FixedZone("CST", 8*3600)

const (
	// CmdHeartbeatAck 为平台收到心跳后下发的确认指令 A5。
	CmdHeartbeatAck uint8 = 0xa5
	// CmdHeartbeatSetting 为平台下发心跳周期与遥测开关的指令 A6。
	CmdHeartbeatSetting uint8 = 0xa6
	// CmdTimeReply 为平台响应校时请求的指令 A9。
	CmdTimeReply uint8 = 0xa9
	// CmdRemoteControl 为平台下发复位或升级的指令 A2。
	CmdRemoteControl uint8 = 0xa2
	// CmdAllPortsQuery 为平台查询整机各端口状态的指令 B0。
	CmdAllPortsQuery uint8 = 0xb0

	// RemoteControlReset 表示 A2 远程复位指令。
	RemoteControlReset uint8 = 0x01
	// RemoteControlUpgradeMode1 表示 A2 版本更新模式一（TCP/IP 直连升级）。
	RemoteControlUpgradeMode1 uint8 = 0x02
	// RemoteControlUpgradeMode2 表示 A2 版本更新模式二（4G 模块串口透传升级）。
	RemoteControlUpgradeMode2 uint8 = 0x03
)

// RemoteControlCommand 表示平台下发给设备的 A2 远程控制指令参数。
type RemoteControlCommand struct {
	Action          uint8
	UseNewUpgradeID bool
	UpgradeID       string
}

// DeviceIdentity 描述模拟板在 A0 注册与 A4 心跳中上报的设备身份字段。
type DeviceIdentity struct {
	// BoardID 为 16 位十进制板号，必须保留前导零。
	BoardID string
	// HardwareVersion 为硬件版本，在线路上固定占 8 个原始字节。
	HardwareVersion string
	// SoftwareID 为软件标识，在线路上固定占 8 个原始字节。
	SoftwareID string
	// SoftwareVersion 为固件版本号，线路编码为 2 字节小端整数。
	SoftwareVersion uint16
	// ModuleID 为通信模块编号，占 16 个十六进制字符。
	ModuleID string
	// SIM 为 SIM 卡编号，占 20 个十六进制字符。
	SIM string
	// Signal 为设备上报的原始信号强度值。
	Signal uint8
}

// RegisterReply 表示平台 A1 注册响应中的联网状态与可选北京时间校时。
type RegisterReply struct {
	// Status 为联网结果码：0 表示已联网，1 表示离线，其他非零为拒绝码。
	Status uint8
	// ServerTime 为已联网时平台下发的北京时间（秒精度）；离线全零时钟时为 nil。
	ServerTime *time.Time
}

// HeartbeatSetting 表示平台 A6 下发的心跳周期与全端口遥测开关。
type HeartbeatSetting struct {
	// Seconds 为心跳周期（秒）；0 表示无效周期，A7 应拒绝。
	Seconds uint16
	// PortStatus 为 true 时要求在 A4 中携带扩展端口状态与计量。
	PortStatus bool
}

// DeviceTelemetry 表示扩展 A4 与 B1 中的整机传感器读数。
type DeviceTelemetry struct {
	// Status 为整机状态位掩码：位 0 高温、位 1 烟雾、位 2 输入电压异常。
	Status uint8
	// VoltageV 为输入电压，单位 V。
	VoltageV uint16
	// TemperatureC 为温度读数，范围 -50 至 205 °C，线路编码为摄氏度加 50。
	TemperatureC int16
}

const (
	// TelemetryHighTemperature 位 0：高温告警。
	TelemetryHighTemperature uint8 = 0b0000_0001
	// TelemetrySmoke 位 1：烟雾告警。
	TelemetrySmoke uint8 = 0b0000_0010
	// TelemetryInputVoltage 位 2：输入电压异常。
	TelemetryInputVoltage uint8 = 0b0000_0100
)

// DefaultDeviceTelemetry 返回默认正常整机遥测值（状态 0、220 V、25 °C）。
func DefaultDeviceTelemetry() DeviceTelemetry {
	return DeviceTelemetry{
		Status:       0,
		VoltageV:     220,
		TemperatureC: 25,
	}
}

// RebootRequested 判断 A2 帧是否为 Go 模拟板受理的设备复位请求。
func RebootRequested(f Frame) bool {
	return f.Command == CmdRemoteControl && len(f.Data) == 10 && f.Data[0] == 1 && f.Data[1] == 0
}

// RemoteControlFrame 校验并构造 10 字节 A2 远程控制帧（复位或升级模式一/二）。
func RemoteControlFrame(session [6]byte, cmd RemoteControlCommand) (Frame, error) {
	switch cmd.Action {
	case RemoteControlReset, RemoteControlUpgradeMode1, RemoteControlUpgradeMode2:
	default:
		return Frame{}, payloadErr("A2 控制类型")
	}
	if cmd.Action == RemoteControlReset {
		if cmd.UseNewUpgradeID || cmd.UpgradeID != "" {
			return Frame{}, payloadErr("A2 复位不支持携带升级 ID")
		}
		data := make([]byte, 10)
		data[0] = RemoteControlReset
		return Frame{Command: CmdRemoteControl, Session: session, Data: data}, nil
	}
	data := make([]byte, 10)
	data[0] = cmd.Action
	if !cmd.UseNewUpgradeID {
		if cmd.UpgradeID != "" {
			return Frame{}, payloadErr("A2 未启用新升级 ID 时升级标识必须为空")
		}
		return Frame{Command: CmdRemoteControl, Session: session, Data: data}, nil
	}
	if len(cmd.UpgradeID) == 0 || len(cmd.UpgradeID) > 8 {
		return Frame{}, payloadErr("A2 升级 ID 必须为 1–8 位可见 ASCII")
	}
	for i := 0; i < len(cmd.UpgradeID); i++ {
		c := cmd.UpgradeID[i]
		if c < 0x21 || c > 0x7e {
			return Frame{}, payloadErr("A2 升级 ID 必须为可见 ASCII")
		}
	}
	data[1] = 1
	copy(data[2:10], cmd.UpgradeID)
	return Frame{Command: CmdRemoteControl, Session: session, Data: data}, nil
}

// ParseRemoteControl 解码 10 字节 A2 远程控制帧。
func ParseRemoteControl(f Frame) (RemoteControlCommand, error) {
	if f.Command != CmdRemoteControl || len(f.Data) != 10 {
		return RemoteControlCommand{}, payloadErr("A2 远程控制")
	}
	action := f.Data[0]
	useFlag := f.Data[1]
	switch action {
	case RemoteControlReset, RemoteControlUpgradeMode1, RemoteControlUpgradeMode2:
	default:
		return RemoteControlCommand{}, payloadErr("A2 控制类型")
	}
	if useFlag > 1 {
		return RemoteControlCommand{}, payloadErr("A2 升级 ID 选择标志")
	}
	if action == RemoteControlReset && useFlag != 0 {
		return RemoteControlCommand{}, payloadErr("A2 复位升级 ID 选择标志")
	}
	if useFlag == 0 {
		return RemoteControlCommand{Action: action}, nil
	}
	rawID := f.Data[2:10]
	end := len(rawID)
	for end > 0 && rawID[end-1] == 0 {
		end--
	}
	if end == 0 {
		return RemoteControlCommand{}, payloadErr("A2 升级 ID 不能为空")
	}
	for _, b := range rawID[:end] {
		if b < 0x21 || b > 0x7e {
			return RemoteControlCommand{}, payloadErr("A2 升级 ID 包含非法字符")
		}
	}
	return RemoteControlCommand{
		Action:          action,
		UseNewUpgradeID: true,
		UpgradeID:       string(rawID[:end]),
	}, nil
}

// Register 编码 45 字节 A0 注册帧。
func Register(id DeviceIdentity) (Frame, error) {
	if len(id.HardwareVersion) != 8 || len(id.SoftwareID) != 8 {
		return Frame{}, payloadErr("硬件版本和软件标识必须各占八字节")
	}
	board, err := packBoardID(id.BoardID)
	if err != nil {
		return Frame{}, err
	}
	module, err := packHexIdentifier(id.ModuleID, 8, "模块号")
	if err != nil {
		return Frame{}, err
	}
	sim, err := packHexIdentifier(id.SIM, 10, "SIM 号")
	if err != nil {
		return Frame{}, err
	}
	data := make([]byte, 0, 45)
	data = append(data, board[:]...)
	data = append(data, id.HardwareVersion...)
	data = append(data, id.SoftwareID...)
	data = binary.LittleEndian.AppendUint16(data, id.SoftwareVersion)
	data = append(data, module...)
	data = append(data, sim...)
	data = append(data, id.Signal)
	return Frame{Command: 0xa0, Data: data}, nil
}

// ParseRegisterReply 解码 A1 联网结果与平台校时；离线且时间全零时不解析月份 0 而返回 ServerTime=nil。
func ParseRegisterReply(f Frame) (RegisterReply, error) {
	if f.Command != 0xa1 || len(f.Data) != 7 {
		return RegisterReply{}, payloadErr("A1 注册应答")
	}
	status := f.Data[0]
	clock := f.Data[1:7]
	allZero := true
	for _, b := range clock {
		if b != 0 {
			allZero = false
			break
		}
	}
	if status == 1 && allZero {
		return RegisterReply{Status: status, ServerTime: nil}, nil
	}
	parsed, err := parseTime(clock)
	if err != nil {
		return RegisterReply{}, err
	}
	return RegisterReply{Status: status, ServerTime: &parsed}, nil
}

// TimeRequest 构造零会话 A8 校时请求帧（6 字节全零载荷）。
func TimeRequest() Frame {
	return Frame{Command: 0xa8, Data: make([]byte, 6)}
}

// ParseTimeReply 读取 A9 平台北京时间校时应答。
func ParseTimeReply(f Frame) (time.Time, error) {
	if f.Command != CmdTimeReply {
		return time.Time{}, payloadErr("A9 校时应答")
	}
	return parseTime(f.Data)
}

// IdleHeartbeat 构造空闲板 A4 心跳帧；ports为 nil 时发送短心跳，否则上报 1..=64 个空闲端口扩展心跳。
func IdleHeartbeat(id DeviceIdentity, ports *uint8) (Frame, error) {
	prefix, err := heartbeatPrefix(id)
	if err != nil {
		return Frame{}, err
	}
	if ports == nil {
		return Frame{Command: 0xa4, Data: prefix}, nil
	}
	count := *ports
	if count < 1 || count > 64 {
		return Frame{}, payloadErr("心跳端口数必须为 1 至 64")
	}
	states := make([]uint8, count)
	payload, err := encodePortTelemetry(prefix, DefaultDeviceTelemetry(), states, 0, nil)
	if err != nil {
		return Frame{}, err
	}
	return Frame{Command: 0xa4, Data: payload}, nil
}

// PortHeartbeats 使用默认整机读数构造 A4 扩展心跳分片。
func PortHeartbeats(id DeviceIdentity, states []uint8, meters []PortMeter) ([]Frame, error) {
	return PortHeartbeatsWithTelemetry(id, DefaultDeviceTelemetry(), states, meters)
}

// PortHeartbeatsWithTelemetry 构造携带整机读数和端口计量的 A4 扩展心跳。
func PortHeartbeatsWithTelemetry(id DeviceIdentity, device DeviceTelemetry, states []uint8, meters []PortMeter) ([]Frame, error) {
	prefix, err := heartbeatPrefix(id)
	if err != nil {
		return nil, err
	}
	packets, err := portTelemetryPackets(prefix, device, states, meters)
	if err != nil {
		return nil, err
	}
	frames := make([]Frame, 0, len(packets))
	for _, p := range packets {
		frames = append(frames, Frame{Command: 0xa4, Data: p})
	}
	return frames, nil
}

// AllPortsReply 生成 B0 全端口查询对应的 B1 应答分片；0xFE 精简查询仅返回整机读数及端口状态。
func AllPortsReply(req Frame, device DeviceTelemetry, states []uint8, meters []PortMeter) ([]Frame, error) {
	if req.Command != CmdAllPortsQuery || len(req.Data) != 1 {
		return nil, nil
	}
	var packets [][]byte
	var err error
	switch req.Data[0] {
	case 0:
		packets, err = portTelemetryPackets(nil, device, states, meters)
	case 0xfe:
		var brief []byte
		brief, err = encodePortTelemetry(nil, device, states, 0, nil)
		if err == nil && len(states) >= 1 && len(states) <= 64 {
			packets = [][]byte{brief[:len(brief)-1]}
		} else if err == nil {
			err = payloadErr("B1 端口数")
		}
	default:
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	frames := make([]Frame, 0, len(packets))
	for _, p := range packets {
		frames = append(frames, Frame{Command: 0xb1, Session: req.Session, Data: p})
	}
	return frames, nil
}

func portTelemetryPackets(prefix []byte, device DeviceTelemetry, states []uint8, meters []PortMeter) ([][]byte, error) {
	ports := len(states)
	if ports < 1 || ports > 64 || len(meters) > ports {
		return nil, payloadErr("A4/B1 端口数")
	}
	var seen [64]bool
	for _, m := range meters {
		if m.Port < 1 || int(m.Port) > ports || seen[m.Port-1] {
			return nil, payloadErr("A4/B1 充电端口编号")
		}
		seen[m.Port-1] = true
	}
	total := uint8(len(meters))
	var groups [][]PortMeter
	if ports > 12 {
		// 大于 12 路时按物理端口固定两包，即便一组没有充电也保留共同前缀。
		groups = make([][]PortMeter, 2)
		for _, meter := range meters {
			group := 0
			if meter.Port > 10 {
				group = 1
			}
			groups[group] = append(groups[group], meter)
		}
	} else {
		// 12 路及以下沿用既有计量分片，空载时只发一个共同前缀。
		groups = append(groups, meters[:min(10, len(meters))])
		if len(meters) > 10 {
			groups = append(groups, meters[10:])
		}
	}
	packets := make([][]byte, 0, len(groups))
	for _, group := range groups {
		pkt, err := encodePortTelemetry(append([]byte(nil), prefix...), device, states, total, group)
		if err != nil {
			return nil, err
		}
		if len(pkt) > maxPayloadLen {
			return nil, ErrLength
		}
		packets = append(packets, pkt)
	}
	return packets, nil
}

func heartbeatPrefix(id DeviceIdentity) ([]byte, error) {
	board, err := packBoardID(id.BoardID)
	if err != nil {
		return nil, err
	}
	module, err := packHexIdentifier(id.ModuleID, 8, "模块号")
	if err != nil {
		return nil, err
	}
	data := make([]byte, 0, 17)
	data = append(data, board[:]...)
	data = append(data, module...)
	data = append(data, id.Signal)
	return data, nil
}

func encodePortTelemetry(data []byte, device DeviceTelemetry, states []uint8, chargedTotal uint8, meters []PortMeter) ([]byte, error) {
	temp, err := encodeTemperature(device.TemperatureC)
	if err != nil {
		return nil, err
	}
	data = append(data, device.Status)
	data = binary.LittleEndian.AppendUint16(data, device.VoltageV)
	data = append(data, temp, uint8(len(states)))
	data = append(data, states...)
	data = append(data, chargedTotal)
	for _, m := range meters {
		remDur, err := encodeDuration(m.RemainingSeconds)
		if err != nil {
			return nil, err
		}
		chgDur, err := encodeDuration(m.ChargedSeconds)
		if err != nil {
			return nil, err
		}
		data = append(data, m.Port)
		data = append(data, remDur[:]...)
		data = append(data, chgDur[:]...)
		data = binary.LittleEndian.AppendUint16(data, m.RemainingWh)
		data = binary.LittleEndian.AppendUint16(data, m.ChargedWh)
		data = binary.LittleEndian.AppendUint16(data, m.PowerDeciwatts)
	}
	return data, nil
}

func encodeTemperature(celsius int16) (uint8, error) {
	v := int(celsius) + 50
	if v < 0 || v > 255 {
		return 0, payloadErr("DC589 温度超出范围")
	}
	return uint8(v), nil
}

// ParseHeartbeatAck 校验 A5 心跳确认帧（单字节 1）。
func ParseHeartbeatAck(f Frame) error {
	if f.Command != CmdHeartbeatAck || len(f.Data) != 1 || f.Data[0] != 1 {
		return payloadErr("A5 心跳确认")
	}
	return nil
}

// ParseHeartbeatSetting 解码 3 字节 A6 心跳周期设置请求。
func ParseHeartbeatSetting(f Frame) (HeartbeatSetting, error) {
	if f.Command != CmdHeartbeatSetting || len(f.Data) != 3 {
		return HeartbeatSetting{}, payloadErr("A6 心跳设置")
	}
	return HeartbeatSetting{
		Seconds:    binary.LittleEndian.Uint16(f.Data[0:2]),
		PortStatus: f.Data[2] == 1,
	}, nil
}

// HeartbeatSettingReply 构造 A7 应答，回显 A6 会话号；周期为 0 返回拒绝码 1。
func HeartbeatSettingReply(session [6]byte, setting HeartbeatSetting) Frame {
	var code uint8
	if setting.Seconds == 0 {
		code = 1
	}
	return Frame{
		Command: 0xa7,
		Session: session,
		Data:    []byte{code},
	}
}

func packBoardID(value string) ([8]byte, error) {
	var out [8]byte
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return out, payloadErr("板号必须为 16 位十进制数字")
		}
	}
	raw, err := packHexIdentifier(value, 8, "板号必须为 16 位十进制数字")
	if err != nil {
		return out, err
	}
	copy(out[:], raw)
	return out, nil
}

func packHexIdentifier(value string, byteLen int, field string) ([]byte, error) {
	if len(value) != byteLen*2 {
		return nil, payloadErr(field)
	}
	out := make([]byte, byteLen)
	for i := 0; i < byteLen; i++ {
		hi, ok1 := hexNibble(value[i*2])
		lo, ok2 := hexNibble(value[i*2+1])
		if !ok1 || !ok2 {
			return nil, payloadErr(field)
		}
		out[i] = (hi << 4) | lo
	}
	return out, nil
}

func hexNibble(c byte) (uint8, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func parseTime(data []byte) (time.Time, error) {
	if len(data) != 6 {
		return time.Time{}, payloadErr("时间长度")
	}
	var d [6]int
	for i, b := range data {
		hi, lo := b>>4, b&0x0f
		if hi > 9 || lo > 9 {
			return time.Time{}, payloadErr("时间 BCD")
		}
		d[i] = int(hi)*10 + int(lo)
	}
	year, month, day, hour, minute, second := 2000+d[0], d[1], d[2], d[3], d[4], d[5]
	if month < 1 || month > 12 {
		return time.Time{}, payloadErr("无效设备月份")
	}
	if hour > 23 || minute > 59 || second > 59 {
		return time.Time{}, payloadErr("无效设备时分秒")
	}
	t := time.Date(year, time.Month(month), day, hour, minute, second, 0, BeijingLocation)
	if t.Year() != year || int(t.Month()) != month || t.Day() != day {
		return time.Time{}, payloadErr("无效设备日期")
	}
	return t, nil
}

func encodeTime(at time.Time) ([6]byte, error) {
	var out [6]byte
	bj := at.In(BeijingLocation)
	year := bj.Year() - 2000
	if year < 0 || year > 99 {
		return out, payloadErr("设备时间年份")
	}
	vals := [6]int{year, int(bj.Month()), bj.Day(), bj.Hour(), bj.Minute(), bj.Second()}
	for i, v := range vals {
		out[i] = uint8(((v / 10) << 4) | (v % 10))
	}
	return out, nil
}
