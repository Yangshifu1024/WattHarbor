package dc589

import "encoding/binary"

const (
	// CmdRemoteControlResult 为设备上报远程控制结果的指令 A3。
	CmdRemoteControlResult uint8 = 0xa3
	// CmdBandReport 为设备上报充电功率分档变化的指令 C2。
	CmdBandReport uint8 = 0xc2
	cmdConfigAck  uint8 = 0xc4
	cmdConfigRpt  uint8 = 0xc6
	cmdPowerReply uint8 = 0xe1
)

// ParseRemoteResult 读取 A3 控制回执的结果字节。
func ParseRemoteResult(f Frame) (uint8, error) {
	if f.Command != CmdRemoteControlResult || len(f.Data) != 2 {
		return 0, payloadErr("A3 远程控制回执")
	}
	return f.Data[1], nil
}

// ParseBandMeter 解析 C2 充电分档上报中的剩余时间与当前功率（其余计量字段保持 0）。
func ParseBandMeter(f Frame) (PortMeter, error) {
	if f.Command != CmdBandReport || len(f.Data) != 9 || f.Data[0] == 0 {
		return PortMeter{}, payloadErr("C2 充电分档上报")
	}
	return PortMeter{
		Port:             f.Data[0],
		RemainingSeconds: uint32(binary.LittleEndian.Uint16(f.Data[4:6])) * 60,
		PowerDeciwatts:   binary.LittleEndian.Uint16(f.Data[7:9]),
	}, nil
}

// ConfigResult 提取已知配置回执（A7/C4/C6/E1）的诊断结果码；非配置指令返回 (0, false)。
// 畸形载荷统一返回 (0xff, true) 以便持久化原始报文排查（对齐提交 #99）。
func ConfigResult(f Frame) (uint8, bool) {
	switch f.Command {
	case CmdHeartbeatSettingReply:
		accepted, err := HeartbeatSettingAccepted(f)
		if err != nil {
			return 0xff, true
		}
		if accepted {
			return 0, true
		}
		return 1, true
	case cmdConfigAck:
		if len(f.Data) == 1 {
			return f.Data[0], true
		}
		return 0xff, true
	case cmdConfigRpt:
		if len(f.Data) == 33 || len(f.Data) == 42 {
			return 0, true
		}
		return 0xff, true
	case cmdPowerReply:
		if len(f.Data) != 6 {
			return 0xff, true
		}
		if f.Data[0] == 2 || binary.LittleEndian.Uint16(f.Data[2:4]) == PowerControlFailure {
			return 1, true
		}
		if (f.Data[0] == 0 || f.Data[0] == 1) && f.Data[1] == 0 && f.Data[4] == 0 && f.Data[5] == 0 {
			return 0, true
		}
		return 0xff, true
	default:
		return 0, false
	}
}
