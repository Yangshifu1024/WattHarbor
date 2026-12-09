package dc589

import "encoding/binary"

const (
	cmdCardSwipe uint8 = 0xb6
	// CmdCardDenied 为平台回复在线卡刷卡拒绝的指令 BD。
	CmdCardDenied       uint8 = 0xbd
	cmdCardBalanceQuery uint8 = 0xd0
	// CmdCardBalanceReply 为平台回复在线卡余额查询的指令 D1。
	CmdCardBalanceReply uint8 = 0xd1
)

// CardStatusReply 表示 BD 与 D1 共用的卡号、有效性与余额信息。
type CardStatusReply struct {
	// Card 为 32 位在线卡编号。
	Card uint32
	// Valid 为 true 表示卡有效；BD 即使有效也表示本次启动被拒绝。
	Valid bool
	// BalanceTenths 为卡余额，单位 0.1 元。
	BalanceTenths uint16
	// Denied 为 true 表示来自 BD 拒刷应答。
	Denied bool
}

// CardSwipe 编码零会话 B6 刷卡帧，debitTenths 为设备本地申报扣费额（单位 0.1 元，<= 250）。
func CardSwipe(port uint8, card uint32, debitTenths uint8) (Frame, error) {
	if port == 0 || card == 0 || debitTenths > 250 {
		return Frame{}, payloadErr("B6 刷卡端口、卡号或金额非法")
	}
	data := make([]byte, 10)
	data[0] = port
	binary.LittleEndian.PutUint32(data[1:5], card)
	data[5] = debitTenths
	return Frame{Command: cmdCardSwipe, Data: data}, nil
}

// CardBalanceQuery 编码零会话 D0 余额查询帧，卡号须非零。
func CardBalanceQuery(card uint32) (Frame, error) {
	if card == 0 {
		return Frame{}, payloadErr("D0 卡号必须非零")
	}
	data := make([]byte, 5)
	binary.LittleEndian.PutUint32(data[1:5], card)
	return Frame{Command: cmdCardBalanceQuery, Data: data}, nil
}

// ParseCardStatusReply 解码 BD 或 D1 卡状态应答帧。
func ParseCardStatusReply(f Frame) (CardStatusReply, error) {
	var okLen bool
	switch f.Command {
	case CmdCardDenied:
		okLen = len(f.Data) == 9
	case CmdCardBalanceReply:
		okLen = len(f.Data) == 7
	}
	if !okLen {
		return CardStatusReply{}, payloadErr("BD/D1 卡状态应答长度")
	}
	status := f.Data[0]
	if status != 0 && status != 1 {
		return CardStatusReply{}, payloadErr("BD/D1 卡状态值")
	}
	return CardStatusReply{
		Card:          binary.LittleEndian.Uint32(f.Data[1:5]),
		Valid:         status == 0,
		BalanceTenths: binary.LittleEndian.Uint16(f.Data[5:7]),
		Denied:        f.Command == CmdCardDenied,
	}, nil
}
