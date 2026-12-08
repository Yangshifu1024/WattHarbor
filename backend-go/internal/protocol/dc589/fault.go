package dc589

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
)

const (
	// CmdFault 为设备主动上报本地故障的指令 C0。
	CmdFault uint8 = 0xc0
	// CmdFaultAck 为平台确认故障上报的指令 C1。
	CmdFaultAck uint8 = 0xc1
)

// FaultReport 编码零会话 C0 故障上报帧（端口 1..=64 或整机 0xff）。
func FaultReport(port, code uint8, temperatureC int16, voltageV uint16) (Frame, error) {
	temp, err := encodeTemperature(temperatureC)
	if err != nil {
		return Frame{}, err
	}
	data := make([]byte, 5)
	data[0] = port
	data[1] = code
	data[2] = temp
	binary.LittleEndian.PutUint16(data[3:5], voltageV)
	frame := Frame{Command: CmdFault, Data: data}
	if _, err := FaultPort(frame); err != nil {
		return Frame{}, err
	}
	return frame, nil
}

// FaultPort 校验待发送 C0 的命令、长度、零会话与合法故障码，并返回端口号。
func FaultPort(f Frame) (uint8, error) {
	if f.Command == CmdFault && f.Session == [6]byte{} && len(f.Data) == 5 {
		port, code := f.Data[0], f.Data[1]
		if port >= 1 && port <= 64 && (code == 3 || code == 4 || code == 0x35) {
			return port, nil
		}
		if port == 0xff && (code == 0xaa || code == 0xbb || code == 0xcc) {
			return port, nil
		}
	}
	return 0, payloadErr("C0 故障报告")
}

// ParseFaultAck 仅返回合法零会话成功 C1 确认的端口号（1..=64 或 0xff）。
func ParseFaultAck(f Frame) (uint8, bool) {
	if f.Command == CmdFaultAck && f.Session == [6]byte{} && len(f.Data) == 2 && f.Data[0] == 0 {
		port := f.Data[1]
		if (port >= 1 && port <= 64) || port == 0xff {
			return port, true
		}
	}
	return 0, false
}

// AlertDescription 将 DC589 故障端口及原码映射为治理侧指标名、严重级别与中文描述。
func AlertDescription(port, code uint8) (metric, severity, note string) {
	if port == 0xff {
		switch code {
		case 0xbb:
			return "smoke", "fatal", "设备上报烟雾告警（0xBB）"
		case 0xaa:
			return "high_temperature", "critical", "设备上报高温告警（0xAA）"
		default:
			return "device_fault", "critical", fmt.Sprintf("设备上报故障（0x%02X）", code)
		}
	}
	return fmt.Sprintf("port_fault_%d", port), "critical", fmt.Sprintf("端口 %d 上报故障（0x%02X）", port, code)
}

// AlertRecovered 根据最新设备状态位与端口状态切片判断告警是否已满足自动销警条件。
func AlertRecovered(metric string, deviceStatus *uint8, ports []uint8) bool {
	var bit uint8
	switch metric {
	case "high_temperature":
		bit = TelemetryHighTemperature
	case "smoke":
		bit = TelemetrySmoke
	case "device_fault":
		bit = TelemetryInputVoltage
	default:
		raw := strings.TrimPrefix(metric, "port_fault_")
		portNum, err := strconv.Atoi(raw)
		if err != nil || portNum < 1 || portNum > len(ports) {
			return false
		}
		return ports[portNum-1] <= 2
	}
	return deviceStatus != nil && (*deviceStatus&bit) == 0
}
