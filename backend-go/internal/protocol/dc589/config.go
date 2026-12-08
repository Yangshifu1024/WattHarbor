package dc589

import (
	"encoding/binary"
	"fmt"
)

const (
	// CmdSetConfig 为平台下发五档参数表的指令 C3。
	CmdSetConfig uint8 = 0xc3
	// CmdReadConfig 为平台读取参数表的指令 C5。
	CmdReadConfig uint8 = 0xc5
	// CmdPowerControl 为平台查询或设置移除检测功率的指令 E0。
	CmdPowerControl uint8 = 0xe0
	// PowerControlFailure 为 E1 应答中的失败标记（2 字节）。
	PowerControlFailure uint16 = 0xfff1
)

// ConfigTable 为本地控制及历史 Go 快照兼容的五档参数表 JSON 视图。
type ConfigTable struct {
	RunMode          uint8     `json:"RunMode"`
	LocalCoinTime    uint16    `json:"LocalCoinTime"`
	LocalCardTime    uint16    `json:"LocalCardTime"`
	CardAmountCents  uint16    `json:"CardAmountCents"`
	CardRefund       uint8     `json:"CardRefund"`
	TierWatts        [5]uint16 `json:"TierWatts"`
	TierRatioPercent [5]uint8  `json:"TierRatioPercent"`
	StopWhenFull     uint8     `json:"StopWhenFull"`
	FloatDeciWatts   uint16    `json:"FloatDeciWatts"`
	FloatSeconds     uint16    `json:"FloatSeconds"`
	RemoveSeconds    uint16    `json:"RemoveSeconds"`
	TemperatureGuard uint8     `json:"TemperatureGuard"`
}

// DefaultConfigTable 返回模拟板出厂默认配置表。
func DefaultConfigTable() ConfigTable {
	return ConfigTable{
		RunMode:          0,
		LocalCoinTime:    60,
		LocalCardTime:    60,
		CardAmountCents:  100,
		CardRefund:       0,
		TierWatts:        [5]uint16{100, 200, 300, 400, 500},
		TierRatioPercent: [5]uint8{100, 100, 100, 100, 100},
		StopWhenFull:     0,
		FloatDeciWatts:   50,
		FloatSeconds:     1800,
		RemoveSeconds:    300,
		TemperatureGuard: 80,
	}
}

// ConfigRejectedError 表示参数表未通过校验，携带对应 C4 协议错误码。
type ConfigRejectedError struct {
	Code uint8
}

func (e *ConfigRejectedError) Error() string {
	return fmt.Sprintf("参数表被拒绝（C4 错误码 %d）", e.Code)
}

// Parameters 保存已校验通过的 33 字节五档参数表原始字节（保留音量、密码及 0.1 W 精度）。
type Parameters struct {
	raw [33]byte
}

// DefaultParameters 返回模拟板出厂已校验参数表。
func DefaultParameters() Parameters {
	p, err := ParametersFromTable(DefaultConfigTable())
	if err != nil {
		panic(err)
	}
	return p
}

// ParametersFromTable 将 Go 兼容配置视图编码并校验为 33 字节参数表。
func ParametersFromTable(table ConfigTable) (Parameters, error) {
	if table.CardAmountCents > 2500 || table.CardAmountCents%10 != 0 {
		return Parameters{}, &ConfigRejectedError{Code: 5}
	}
	for _, watts := range table.TierWatts {
		if watts > 999 {
			return Parameters{}, &ConfigRejectedError{Code: 7}
		}
	}
	var b [33]byte
	b[0] = table.RunMode
	b[1] = 4 // 默认音量
	binary.LittleEndian.PutUint16(b[2:4], table.LocalCoinTime)
	binary.LittleEndian.PutUint16(b[4:6], table.LocalCardTime)
	b[6] = uint8(table.CardAmountCents / 10)
	b[7] = table.CardRefund
	for i, watts := range table.TierWatts {
		binary.LittleEndian.PutUint16(b[8+i*2:10+i*2], watts*10)
	}
	copy(b[18:23], table.TierRatioPercent[:])
	b[18] = 100
	b[23] = table.StopWhenFull
	binary.LittleEndian.PutUint16(b[24:26], table.FloatDeciWatts)
	binary.LittleEndian.PutUint16(b[26:28], table.FloatSeconds)
	binary.LittleEndian.PutUint16(b[28:30], table.RemoveSeconds)
	binary.LittleEndian.PutUint16(b[30:32], 8888)
	b[32] = table.TemperatureGuard
	return DecodeParameters(b[:])
}

// DecodeParameters 按固件校验顺序检验 33 字节五档参数表，首个越界字段返回对应 C4 错误码。
func DecodeParameters(data []byte) (Parameters, error) {
	if len(data) != 33 {
		return Parameters{}, &ConfigRejectedError{Code: 1}
	}
	var b [33]byte
	copy(b[:], data)
	switch {
	case b[0] > 4:
		return Parameters{}, &ConfigRejectedError{Code: 1}
	case b[1] > 8:
		return Parameters{}, &ConfigRejectedError{Code: 2}
	case word(b[:], 2) > 999:
		return Parameters{}, &ConfigRejectedError{Code: 3}
	case word(b[:], 4) > 999:
		return Parameters{}, &ConfigRejectedError{Code: 4}
	case b[6] > 250:
		return Parameters{}, &ConfigRejectedError{Code: 5}
	case b[7] > 1:
		return Parameters{}, &ConfigRejectedError{Code: 6}
	}
	var prev uint16
	for i := 0; i < 5; i++ {
		power := word(b[:], 8+i*2)
		if power > 9990 || (power != 0 && power <= prev) {
			return Parameters{}, &ConfigRejectedError{Code: 7}
		}
		if power != 0 {
			prev = power
		}
		ratio := b[18+i]
		if (i == 0 && ratio != 100) || (power != 0 && (ratio < 1 || ratio > 100)) {
			return Parameters{}, &ConfigRejectedError{Code: 8}
		}
	}
	switch {
	case b[23] > 1:
		return Parameters{}, &ConfigRejectedError{Code: 9}
	case word(b[:], 24) < 10 || word(b[:], 24) > 500:
		return Parameters{}, &ConfigRejectedError{Code: 10}
	case word(b[:], 26) < 120 || word(b[:], 26) > 10800:
		return Parameters{}, &ConfigRejectedError{Code: 11}
	case word(b[:], 28) < 5 || word(b[:], 28) > 3600:
		return Parameters{}, &ConfigRejectedError{Code: 12}
	case (b[32] < 50 || b[32] > 100) && b[32] != 0xff:
		return Parameters{}, &ConfigRejectedError{Code: 13}
	}
	return Parameters{raw: b}, nil
}

// Bytes 返回 33 字节原始参数载荷拷贝。
func (p Parameters) Bytes() [33]byte {
	return p.raw
}

// Table 返回与 Go JSON 视图兼容的配置摘要（功率向下取整至 W）。
func (p Parameters) Table() ConfigTable {
	d := p.raw[:]
	var watts [5]uint16
	for i := 0; i < 5; i++ {
		watts[i] = word(d, 8+i*2) / 10
	}
	return ConfigTable{
		RunMode:          d[0],
		LocalCoinTime:    word(d, 2),
		LocalCardTime:    word(d, 4),
		CardAmountCents:  uint16(d[6]) * 10,
		CardRefund:       d[7],
		TierWatts:        watts,
		TierRatioPercent: [5]uint8{d[18], d[19], d[20], d[21], d[22]},
		StopWhenFull:     d[23],
		FloatDeciWatts:   word(d, 24),
		FloatSeconds:     word(d, 26),
		RemoveSeconds:    word(d, 28),
		TemperatureGuard: d[32],
	}
}

// ConfigAck 构造与 C3 同会话的 C4 配置应答帧；code=0 表示应用成功。
func ConfigAck(session [6]byte, code uint8) Frame {
	return Frame{
		Command: 0xc4,
		Session: session,
		Data:    []byte{code},
	}
}

// ConfigReport 对合法 C5 请求（空载荷或单字节 0）构造 C6 应答。
func ConfigReport(req Frame, p Parameters) (Frame, bool) {
	if req.Command != CmdReadConfig || (len(req.Data) != 0 && !(len(req.Data) == 1 && req.Data[0] == 0)) {
		return Frame{}, false
	}
	raw := p.Bytes()
	data := make([]byte, 33)
	copy(data, raw[:])
	return Frame{
		Command: 0xc6,
		Session: req.Session,
		Data:    data,
	}, true
}

// ConfigRequest 构造供旧固件联调的零会话 C7 参数请求帧。
func ConfigRequest() Frame {
	return Frame{Command: 0xc7, Data: []byte{0}}
}

// PowerControlReply 处理 E0 查询/设置移除检测功率，返回 E1 应答帧及可选的新阈值（仅合法设置时非空）。
func PowerControlReply(f Frame, current uint16) (Frame, *uint16, error) {
	if f.Command != CmdPowerControl || len(f.Data) != 6 {
		return Frame{}, nil, payloadErr("E0 移除检测功率")
	}
	data := append([]byte(nil), f.Data...)
	requested := word(data, 2)
	var value uint16
	var changed *uint16
	switch {
	case data[0] == 0 && data[1] == 0 && data[4] == 0 && data[5] == 0:
		value = current
	case data[0] == 1 && data[1] == 0 && data[4] == 0 && data[5] == 0 && requested != PowerControlFailure:
		value = requested
		v := requested
		changed = &v
	default:
		data[0] = 2
		value = PowerControlFailure
	}
	binary.LittleEndian.PutUint16(data[2:4], value)
	return Frame{
		Command: 0xe1,
		Session: f.Session,
		Data:    data,
	}, changed, nil
}

func word(b []byte, offset int) uint16 {
	return binary.LittleEndian.Uint16(b[offset : offset+2])
}
