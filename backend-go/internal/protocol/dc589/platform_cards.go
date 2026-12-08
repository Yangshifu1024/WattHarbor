package dc589

import (
	"encoding/binary"
	"math"
)

const (
	// CmdCardSwipe 为设备上报在线卡刷卡的指令 B6。
	CmdCardSwipe uint8 = 0xb6
	// CmdCardBalanceRequest 为设备请求在线卡余额的指令 D0。
	CmdCardBalanceRequest uint8 = 0xd0
)

// CardBalanceUnits 将以分为单位的钱包余额转换为设备使用的 0.1 元整数并钳位至 uint16 上限。
func CardBalanceUnits(cents int64) uint16 {
	tenths := cents / 10
	if tenths < 0 {
		return 0
	}
	if tenths > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(tenths)
}

// CardSwipeEvent 表示平台从 B6 提取的刷卡端口与卡号。
type CardSwipeEvent struct {
	Port   uint8
	Number uint32
}

// ParseCardSwipe 解析 10 字节 B6 刷卡上报帧。
func ParseCardSwipe(f Frame) (CardSwipeEvent, error) {
	if f.Command != CmdCardSwipe || len(f.Data) != 10 || f.Data[0] == 0 {
		return CardSwipeEvent{}, payloadErr("B6 刷卡上报")
	}
	num := binary.LittleEndian.Uint32(f.Data[1:5])
	if num == 0 {
		return CardSwipeEvent{}, payloadErr("B6 卡号")
	}
	return CardSwipeEvent{Port: f.Data[0], Number: num}, nil
}

// ParseCardBalance 解析 5 字节 D0 余额查询（允许卡号为 0，由业务按无效卡回复）。
func ParseCardBalance(f Frame) (uint32, error) {
	if f.Command != CmdCardBalanceRequest || len(f.Data) != 5 || f.Data[0] != 0 {
		return 0, payloadErr("D0 余额查询")
	}
	return binary.LittleEndian.Uint32(f.Data[1:5]), nil
}

// PlatformCardBalanceReply 构造平台下发的 D1 余额应答帧；无效卡强制余额为 0。
func PlatformCardBalanceReply(session [6]byte, number uint32, invalid bool, balance uint16) (Frame, error) {
	if number == 0 && !invalid {
		return Frame{}, payloadErr("D1 有效卡号")
	}
	return buildCardReply(CmdCardBalanceReply, session, number, invalid, balance), nil
}

// PlatformCardDeniedReply 构造平台下发的 BD 刷卡拒绝应答帧（9 字节载荷）。
func PlatformCardDeniedReply(session [6]byte, number uint32, invalid bool, balance uint16) (Frame, error) {
	if number == 0 {
		return Frame{}, payloadErr("BD 卡号")
	}
	f := buildCardReply(CmdCardDenied, session, number, invalid, balance)
	f.Data = append(f.Data, 0, 0)
	return f, nil
}

func buildCardReply(command uint8, session [6]byte, number uint32, invalid bool, balance uint16) Frame {
	if invalid {
		balance = 0
	}
	var status uint8
	if invalid {
		status = 1
	}
	data := make([]byte, 0, 9)
	data = append(data, status)
	data = binary.LittleEndian.AppendUint32(data, number)
	data = binary.LittleEndian.AppendUint16(data, balance)
	return Frame{Command: command, Session: session, Data: data}
}
