package dc589

import (
	"encoding/binary"
	"time"
)

const (
	// CmdStartCharge 为平台远程启动指令 B7。
	CmdStartCharge uint8 = 0xb7
	// CmdStopCharge 为平台远程停止指令 B9。
	CmdStopCharge uint8 = 0xb9
	// CmdChargeEndAck 为平台确认充电结束上报的指令 BC。
	CmdChargeEndAck uint8 = 0xbc
)

// StartCommand 表示 B7 远程启动指令携带的授权参数（命令会话号在帧头）。
type StartCommand struct {
	// Port 为从 1 开始的端口号。
	Port uint8
	// Order 为 8 字节 BCD 订单号，结束上报时原样回显。
	Order [8]byte
	// Mode 为设备充电模式原码，决定 Quantity 单位（0/4 为时间，1 为电量）。
	Mode uint8
	// Consumer 为消费类型，2 为扫码，3 为在线卡。
	Consumer uint8
	// Quantity 为授权额度，时间模式单位为分钟，电量模式单位为 Wh。
	Quantity uint16
	// Card 为在线卡号，非在线卡模式为 0。
	Card uint32
	// CardBalance 为在线卡余额，单位 0.1 元。
	CardBalance uint16
}

// PortMeter 表示 A4、B1、B3、B4 与 BB 共用的单端口充电遥测读数。
type PortMeter struct {
	// Port 为从 1 开始的端口号。
	Port uint8
	// RemainingSeconds 为预计剩余时长，单位秒。
	RemainingSeconds uint32
	// ChargedSeconds 为已充电时长，单位秒。
	ChargedSeconds uint32
	// RemainingWh 为剩余授权电量，单位 Wh；非电量模式为 0。
	RemainingWh uint16
	// ChargedWh 为累计充入电量，单位 Wh。
	ChargedWh uint16
	// PowerDeciwatts 为瞬时功率，单位 0.1 W。
	PowerDeciwatts uint16
}

// ChargeEndReport 表示设备上报的 BB 最终计量与订单结果。
type ChargeEndReport struct {
	// Meter 为最终端口时长、电量与功率读数。
	Meter PortMeter
	// Order 为 B7 授权或本地生成的 8 字节 BCD 订单号。
	Order [8]byte
	// StartedAt 为开始充电时刻（按北京时间秒精度编码）。
	StartedAt time.Time
	// EndedAt 为结束充电时刻（不得早于 StartedAt）。
	EndedAt time.Time
	// Mode 为充电模式原码。
	Mode uint8
	// Consumer 为消费类型原码。
	Consumer uint8
	// Card 为卡号，非卡模式为 0。
	Card uint32
	// Reason 为结束原因码（0 时间耗尽、1 拔出/移除、2 浮充充满、3 端口故障、7 远程停止、10 电量耗尽）。
	Reason uint8
	// AmountCents 为投币或离线卡的本地金额，单位分。
	AmountCents uint16
	// Band 为设备充电档位（1..=5 原五档，6..=8 双口八档扩展档）。
	Band uint8
}

// ParseStartCommand 解码 19 字节 B7 启动命令；零端口或非十进制订单号返回 PayloadError。
func ParseStartCommand(f Frame) (StartCommand, error) {
	if f.Command != CmdStartCharge || len(f.Data) != 19 || f.Data[0] == 0 {
		return StartCommand{}, payloadErr("B7 启动命令")
	}
	var order [8]byte
	copy(order[:], f.Data[1:9])
	if !IsBCDOrder(order) {
		return StartCommand{}, payloadErr("B7 订单号 BCD")
	}
	return StartCommand{
		Port:        f.Data[0],
		Order:       order,
		Mode:        f.Data[9],
		Consumer:    f.Data[10],
		Quantity:    binary.LittleEndian.Uint16(f.Data[11:13]),
		Card:        binary.LittleEndian.Uint32(f.Data[13:17]),
		CardBalance: binary.LittleEndian.Uint16(f.Data[17:19]),
	}, nil
}

// StartReply 构造 B8 启动应答，回显 B7 会话号与端口号，result=0 表示启动成功。
func StartReply(session [6]byte, result, port uint8) Frame {
	return Frame{
		Command: 0xb8,
		Session: session,
		Data:    []byte{result, port},
	}
}

// ParseStopCommand 解码 B9 远程停止指令中唯一的非零端口号。
func ParseStopCommand(f Frame) (uint8, error) {
	if f.Command != CmdStopCharge || len(f.Data) != 1 || f.Data[0] == 0 {
		return 0, payloadErr("B9 停止命令")
	}
	return f.Data[0], nil
}

// StopReply 构造 BA 停止应答，回显 B9 会话号与端口号，0x10 表示停止成功。
func StopReply(session [6]byte, result, port uint8) Frame {
	return Frame{
		Command: 0xba,
		Session: session,
		Data:    []byte{result, port},
	}
}

// ChargeEnd 编码固定 44 字节的 BB 充电结束上报帧（零会话）。
func ChargeEnd(r ChargeEndReport) (Frame, error) {
	if r.Meter.Port == 0 || r.Band < 1 || r.Band > 8 || r.EndedAt.Before(r.StartedAt) || !IsBCDOrder(r.Order) {
		return Frame{}, payloadErr("BB 结束上报")
	}
	startedBCD, err := encodeTime(r.StartedAt)
	if err != nil {
		return Frame{}, err
	}
	endedBCD, err := encodeTime(r.EndedAt)
	if err != nil {
		return Frame{}, err
	}
	remDur, err := encodeDuration(r.Meter.RemainingSeconds)
	if err != nil {
		return Frame{}, err
	}
	chgDur, err := encodeDuration(r.Meter.ChargedSeconds)
	if err != nil {
		return Frame{}, err
	}

	data := make([]byte, 44)
	data[0] = 1
	data[1] = r.Meter.Port
	copy(data[2:10], r.Order[:])
	copy(data[10:16], startedBCD[:])
	copy(data[16:22], endedBCD[:])
	copy(data[22:25], remDur[:])
	data[25] = r.Mode
	copy(data[26:29], chgDur[:])
	data[29] = r.Consumer
	binary.LittleEndian.PutUint16(data[30:32], r.Meter.RemainingWh)
	binary.LittleEndian.PutUint16(data[32:34], r.Meter.ChargedWh)
	binary.LittleEndian.PutUint16(data[34:36], r.AmountCents)
	binary.LittleEndian.PutUint32(data[36:40], r.Card)
	data[40] = r.Reason
	data[41] = r.Band
	binary.LittleEndian.PutUint16(data[42:44], r.Meter.PowerDeciwatts)
	return Frame{Command: 0xbb, Data: data}, nil
}

// ChargingBandReport 表示设备升档时上报的 C2 计量数据。
type ChargingBandReport struct {
	// Port 为从 1 开始的端口号。
	Port uint8
	// BandBefore 为调整前档位（1..=5）。
	BandBefore uint8
	// BandAfter 为调整后档位（1..=5）。
	BandAfter uint8
	// MinutesBefore 为调整前剩余整分钟。
	MinutesBefore uint16
	// MinutesAfter 为调整后剩余整分钟。
	MinutesAfter uint16
	// PowerDeciwatts 为此次上报的有效功率，单位 0.1 W。
	PowerDeciwatts uint16
}

// ChargingBand 构造零会话 C2 分档上报帧，字段布局与 Go Gateway 一致。
func ChargingBand(r ChargingBandReport) (Frame, error) {
	if r.Port == 0 || r.BandBefore < 1 || r.BandBefore > 5 || r.BandAfter < 1 || r.BandAfter > 5 {
		return Frame{}, payloadErr("C2 端口或档位")
	}
	data := make([]byte, 0, 9)
	data = append(data, r.Port, r.BandBefore)
	data = binary.LittleEndian.AppendUint16(data, r.MinutesBefore)
	data = binary.LittleEndian.AppendUint16(data, r.MinutesAfter)
	data = append(data, r.BandAfter)
	data = binary.LittleEndian.AppendUint16(data, r.PowerDeciwatts)
	return Frame{Command: 0xc2, Data: data}, nil
}

// ParseChargeEndAck 提取对零会话 BB 的成功确认端口号；无效或拒绝返回 (0, false)。
func ParseChargeEndAck(f Frame) (uint8, bool) {
	if f.Command == CmdChargeEndAck && f.Session == [6]byte{} && len(f.Data) == 2 && f.Data[0] == 0 && f.Data[1] != 0 {
		return f.Data[1], true
	}
	return 0, false
}

// IsBCDOrder 检查 8 字节订单号每半字节是否均为十进制数字 0..9。
func IsBCDOrder(order [8]byte) bool {
	for _, b := range order {
		if b>>4 > 9 || b&0x0f > 9 {
			return false
		}
	}
	return true
}

func encodeDuration(seconds uint32) ([3]byte, error) {
	var out [3]byte
	minutes := seconds / 60
	if minutes > 0xffff {
		return out, payloadErr("端口计量时长")
	}
	binary.LittleEndian.PutUint16(out[0:2], uint16(minutes))
	out[2] = uint8(seconds % 60)
	return out, nil
}
