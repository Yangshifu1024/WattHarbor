package dc589

import (
	"encoding/binary"
	"time"
)

const (
	// CmdSinglePortQuery 为平台请求单路端口状态的指令 B2。
	CmdSinglePortQuery uint8 = 0xb2
	// CmdLocalStart 为设备主动上报本地启动的指令 B4。
	CmdLocalStart uint8 = 0xb4
	// CmdLocalStartAck 为平台确认本地启动上报的指令 B5。
	CmdLocalStartAck uint8 = 0xb5
)

// PortChargeReport 表示 B3 应答与 B4 本地启动共用的活动订单端口读数。
type PortChargeReport struct {
	// Meter 为当前端口的时间、电量与功率遥测。
	Meter PortMeter
	// Order 为 8 字节 BCD 订单号。
	Order [8]byte
	// StartedAt 为启动时刻（编码时转为北京时间）。
	StartedAt time.Time
	// Mode 为充电模式原码。
	Mode uint8
	// Consumer 为消费类型原码。
	Consumer uint8
	// Band 为实际充电档位（1..=5），编码时减 1。
	Band uint8
	// DebitTenths 为本地金额，单位 0.1 元。
	DebitTenths uint8
	// Card 为卡号，非卡模式为 0。
	Card uint32
}

// LocalStartReport 编码与 Go 兼容的零会话 B4 本地启动上报帧。
func LocalStartReport(charge PortChargeReport) (Frame, error) {
	f, err := SinglePortReply([6]byte{}, charge.Meter.Port, 1, &charge)
	if err != nil {
		return Frame{}, err
	}
	f.Command = CmdLocalStart
	return f, nil
}

// LocalStartPort 校验状态文件中保存的 B4 本地启动帧并返回其端口号。
func LocalStartPort(f Frame) (uint8, error) {
	if f.Command == CmdLocalStart &&
		f.Session == [6]byte{} &&
		len(f.Data) == 36 &&
		f.Data[0] != 0 &&
		f.Data[1] == 1 &&
		(f.Data[23] == 0 || f.Data[23] == 1 || f.Data[23] == 4) {
		return f.Data[0], nil
	}
	return 0, payloadErr("B4 本地启动")
}

// ParseLocalStartAck 仅返回匹配零会话成功 B5 应答的端口号。
func ParseLocalStartAck(f Frame) (uint8, bool) {
	if f.Command == CmdLocalStartAck && f.Session == [6]byte{} && len(f.Data) == 2 && f.Data[0] == 0 && f.Data[1] != 0 {
		return f.Data[1], true
	}
	return 0, false
}

// SinglePortReply 编码 B3 单端口查询应答；status=0xff 表示端口不存在，charge=nil 时其余字段填零。
func SinglePortReply(session [6]byte, port, status uint8, charge *PortChargeReport) (Frame, error) {
	data := make([]byte, 36)
	data[0] = port
	data[1] = status
	if charge != nil {
		if port != charge.Meter.Port || charge.Band < 1 || charge.Band > 5 {
			return Frame{}, payloadErr("B3 端口或档位")
		}
		startedBCD, err := encodeTime(charge.StartedAt)
		if err != nil {
			return Frame{}, err
		}
		remDur, err := encodeDuration(charge.Meter.RemainingSeconds)
		if err != nil {
			return Frame{}, err
		}
		chgDur, err := encodeDuration(charge.Meter.ChargedSeconds)
		if err != nil {
			return Frame{}, err
		}
		copy(data[2:10], charge.Order[:])
		copy(data[10:16], startedBCD[:])
		copy(data[16:19], remDur[:])
		data[19] = charge.Mode
		copy(data[20:23], chgDur[:])
		data[23] = charge.Consumer
		binary.LittleEndian.PutUint16(data[24:26], charge.Meter.RemainingWh)
		binary.LittleEndian.PutUint16(data[26:28], charge.Meter.ChargedWh)
		binary.LittleEndian.PutUint16(data[28:30], charge.Meter.PowerDeciwatts)
		data[30] = charge.Band - 1
		data[31] = charge.DebitTenths
		binary.LittleEndian.PutUint32(data[32:36], charge.Card)
	}
	return Frame{
		Command: 0xb3,
		Session: session,
		Data:    data,
	}, nil
}
