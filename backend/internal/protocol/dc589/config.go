package dc589

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
)

const (
	// CmdSetConfig 为平台下发五档参数表的指令 C3。
	CmdSetConfig uint8 = 0xc3
	// CmdConfigAck 为设备返回参数配置结果的指令 C4。
	CmdConfigAck uint8 = 0xc4
	// CmdReadConfig 为平台读取参数表的指令 C5。
	CmdReadConfig uint8 = 0xc5
	// CmdConfigReport 为设备上传本地参数表的指令 C6。
	CmdConfigReport uint8 = 0xc6
	// CmdConfigRequest 为设备请求平台参数表的指令 C7。
	CmdConfigRequest uint8 = 0xc7
	// CmdPowerControl 为平台查询或设置移除检测功率的指令 E0。
	CmdPowerControl uint8 = 0xe0
	// CmdPowerControlReply 为设备应答移除检测功率查询或设置的指令 E1。
	CmdPowerControlReply uint8 = 0xe1
	// PowerControlFailure 为 E1 应答中的失败标记（2 字节）。
	PowerControlFailure uint16 = 0xfff1
)

// TierRatios 表示五档按比例收费百分比。
// 显式实现 JSON 整数数组编解码，避免 Go json/v2 将定长 [5]uint8 编码为 Base64 字符串。
type TierRatios [5]uint8

// MarshalJSON 将五档百分比编码为 5 元素 JSON 整数数组。
func (r TierRatios) MarshalJSON() ([]byte, error) {
	vals := [5]uint16{uint16(r[0]), uint16(r[1]), uint16(r[2]), uint16(r[3]), uint16(r[4])}
	return json.Marshal(vals)
}

// UnmarshalJSON 从 5 元素 JSON 整数数组（每项 0..255）解码五档百分比。
func (r *TierRatios) UnmarshalJSON(data []byte) error {
	var vals []uint16
	if err := json.Unmarshal(data, &vals); err != nil {
		return err
	}
	if len(vals) != 5 {
		return fmt.Errorf("tier_ratio_percent 长度必须为 5，实际为 %d", len(vals))
	}
	for i, v := range vals {
		if v > 255 {
			return fmt.Errorf("tier_ratio_percent[%d] 超出 0..255 范围: %d", i, v)
		}
		r[i] = uint8(v)
	}
	return nil
}

// LocalConfigSpec 描述 DC589 标准五档（33 字节，22 项）完整本地参数表。
type LocalConfigSpec struct {
	RunMode            uint8      `json:"run_mode"`
	Volume             uint8      `json:"volume"`
	LocalCoinQuantity  uint16     `json:"local_coin_quantity"`
	LocalCardQuantity  uint16     `json:"local_card_quantity"`
	CardDeductDeciYuan uint8      `json:"card_deduct_deci_yuan"`
	CardRefund         uint8      `json:"card_refund"`
	TierDeciWatts      [5]uint16  `json:"tier_deci_watts"`
	TierRatioPercent   TierRatios `json:"tier_ratio_percent"`
	StopWhenFull       uint8      `json:"stop_when_full"`
	FloatDeciWatts     uint16     `json:"float_deci_watts"`
	FloatSeconds       uint16     `json:"float_seconds"`
	RemoveSeconds      uint16     `json:"remove_seconds"`
	Password           uint16     `json:"password"`
	TemperatureGuard   uint8      `json:"temperature_guard"`
}

// DefaultLocalConfigSpec 返回对齐 DC589 附件一的默认五档本地参数。
func DefaultLocalConfigSpec() LocalConfigSpec {
	return LocalConfigSpec{
		RunMode:            0,
		Volume:             4,
		LocalCoinQuantity:  240,
		LocalCardQuantity:  240,
		CardDeductDeciYuan: 10,
		CardRefund:         0,
		TierDeciWatts:      [5]uint16{1000, 2000, 3000, 4000, 5000},
		TierRatioPercent:   TierRatios{100, 100, 100, 100, 100},
		StopWhenFull:       1,
		FloatDeciWatts:     100,
		FloatSeconds:       1800,
		RemoveSeconds:      300,
		Password:           8888,
		TemperatureGuard:   0xff,
	}
}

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

// NewParameters 将完整的 33 字节五档本地参数规格编码并按固件顺序校验。
func NewParameters(spec LocalConfigSpec) (Parameters, error) {
	var b [33]byte
	b[0] = spec.RunMode
	b[1] = spec.Volume
	binary.LittleEndian.PutUint16(b[2:4], spec.LocalCoinQuantity)
	binary.LittleEndian.PutUint16(b[4:6], spec.LocalCardQuantity)
	b[6] = spec.CardDeductDeciYuan
	b[7] = spec.CardRefund
	for i, dw := range spec.TierDeciWatts {
		binary.LittleEndian.PutUint16(b[8+i*2:10+i*2], dw)
	}
	copy(b[18:23], spec.TierRatioPercent[:])
	b[23] = spec.StopWhenFull
	binary.LittleEndian.PutUint16(b[24:26], spec.FloatDeciWatts)
	binary.LittleEndian.PutUint16(b[26:28], spec.FloatSeconds)
	binary.LittleEndian.PutUint16(b[28:30], spec.RemoveSeconds)
	binary.LittleEndian.PutUint16(b[30:32], spec.Password)
	b[32] = spec.TemperatureGuard
	return DecodeParameters(b[:])
}

// LocalSpec 无损还原已校验参数表中的完整 22 项配置（保留音量、密码与 0.1 W 功率精度）。
func (p Parameters) LocalSpec() LocalConfigSpec {
	d := p.raw[:]
	var tiers [5]uint16
	for i := 0; i < 5; i++ {
		tiers[i] = word(d, 8+i*2)
	}
	return LocalConfigSpec{
		RunMode:            d[0],
		Volume:             d[1],
		LocalCoinQuantity:  word(d, 2),
		LocalCardQuantity:  word(d, 4),
		CardDeductDeciYuan: d[6],
		CardRefund:         d[7],
		TierDeciWatts:      tiers,
		TierRatioPercent:   TierRatios{d[18], d[19], d[20], d[21], d[22]},
		StopWhenFull:       d[23],
		FloatDeciWatts:     word(d, 24),
		FloatSeconds:       word(d, 26),
		RemoveSeconds:      word(d, 28),
		Password:           word(d, 30),
		TemperatureGuard:   d[32],
	}
}

// ConfigRejectionMessage 返回 C4 应答码对应的中文协议说明。
func ConfigRejectionMessage(code uint8) string {
	switch code {
	case 0:
		return "成功"
	case 1:
		return "模式超出范围"
	case 2:
		return "音量超出范围"
	case 3:
		return "投币时间/电量超出范围"
	case 4:
		return "刷卡时间/电量超出范围"
	case 5:
		return "刷卡金额超出范围"
	case 6:
		return "刷卡退费设置错误"
	case 7:
		return "分档功率设置错误"
	case 8:
		return "分档比例值设置错误"
	case 9:
		return "充满自停设置错误"
	case 10:
		return "浮充功率超出范围"
	case 11:
		return "浮充时间超出范围"
	case 12:
		return "充电器移除检查时间超出范围"
	case 13:
		return "温度保护值超出范围"
	default:
		return fmt.Sprintf("未知错误码 %d", code)
	}
}

// SetConfigFrame 构造平台主动下发的 C3 参数设置帧。
func SetConfigFrame(session [6]byte, p Parameters) Frame {
	raw := p.Bytes()
	data := make([]byte, 33)
	copy(data, raw[:])
	return Frame{
		Command: CmdSetConfig,
		Session: session,
		Data:    data,
	}
}

// ReadConfigFrame 构造平台读取本地参数表的 C5 请求帧。
func ReadConfigFrame(session [6]byte) Frame {
	return Frame{
		Command: CmdReadConfig,
		Session: session,
		Data:    []byte{0},
	}
}

// ParseConfigAck 解析设备返回的 C4 参数配置结果码。
func ParseConfigAck(f Frame) (uint8, error) {
	if f.Command != CmdConfigAck || len(f.Data) != 1 {
		return 0, payloadErr("C4 参数配置应答")
	}
	return f.Data[0], nil
}

// ParseConfigReport 解析设备上报的 C6 本地参数表（仅支持标准 33 字节五档）。
func ParseConfigReport(f Frame) (Parameters, error) {
	if f.Command != CmdConfigReport {
		return Parameters{}, payloadErr("C6 参数表应答")
	}
	if len(f.Data) == 42 {
		return Parameters{}, payloadErr("暂不支持双口八档（42 字节）参数扩展")
	}
	if len(f.Data) != 33 {
		return Parameters{}, payloadErr("C6 参数表长度")
	}
	return DecodeParameters(f.Data)
}

// IsConfigRequest 判断帧是否为合法的 C7 请求平台参数表上行报文。
func IsConfigRequest(f Frame) bool {
	return f.Command == CmdConfigRequest && (len(f.Data) == 0 || (len(f.Data) == 1 && f.Data[0] == 0))
}

// QueryRemovePowerFrame 构造平台查询 E0 移除检测功率的请求帧。
func QueryRemovePowerFrame(session [6]byte) Frame {
	return Frame{
		Command: CmdPowerControl,
		Session: session,
		Data:    make([]byte, 6),
	}
}

// SetRemovePowerFrame 构造平台设置 E0 移除检测功率的请求帧（单位 0.1 W），拒绝传入失败保留值。
func SetRemovePowerFrame(session [6]byte, deciWatts uint16) (Frame, error) {
	if deciWatts == PowerControlFailure {
		return Frame{}, payloadErr("E0 移除检测功率不能使用保留失败值")
	}
	data := make([]byte, 6)
	data[0] = 1
	binary.LittleEndian.PutUint16(data[2:4], deciWatts)
	return Frame{
		Command: CmdPowerControl,
		Session: session,
		Data:    data,
	}, nil
}

// RemovePowerReply 表示解码 E1 默认参数查询/设置应答后的结果。
type RemovePowerReply struct {
	ControlType    uint8
	OpType         uint8
	ValueDeciWatts uint16
	Failed         bool
}

// ParseRemovePowerReply 解析设备返回的 E1 移除检测功率查询或设置应答帧。
func ParseRemovePowerReply(f Frame) (RemovePowerReply, error) {
	if f.Command != CmdPowerControlReply || len(f.Data) != 6 ||
		f.Data[0] > 2 || f.Data[1] != 0 || f.Data[4] != 0 || f.Data[5] != 0 {
		return RemovePowerReply{}, payloadErr("E1 移除检测功率应答")
	}
	val := word(f.Data, 2)
	return RemovePowerReply{
		ControlType:    f.Data[0],
		OpType:         f.Data[1],
		ValueDeciWatts: val,
		Failed:         f.Data[0] == 2 || val == PowerControlFailure,
	}, nil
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
