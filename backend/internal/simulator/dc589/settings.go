// Package dc589 实现 DC589 充电桩设备模拟器，覆盖 TCP 协议交互、计量计费与多实例控制内核。
package dc589

import "wattharbor/internal/protocol/dc589"

// Identity 保存注册和心跳上报使用的板身份字段。
type Identity struct {
	BoardID         string `json:"board_id"`
	HardwareVersion string `json:"hardware_version"`
	SoftwareID      string `json:"software_id"`
	SoftwareVersion uint16 `json:"software_version"`
	ModuleID        string `json:"module_id"`
	SIM             string `json:"sim"`
	Signal          uint8  `json:"signal"`
}

// Wire 将持有的设备身份转换为纯协议编解码结构。
func (id Identity) Wire() dc589.DeviceIdentity {
	return dc589.DeviceIdentity{
		BoardID:         id.BoardID,
		HardwareVersion: id.HardwareVersion,
		SoftwareID:      id.SoftwareID,
		SoftwareVersion: id.SoftwareVersion,
		ModuleID:        id.ModuleID,
		SIM:             id.SIM,
		Signal:          id.Signal,
	}
}

// Settings 保存模拟板参数表与 E0 可调移除检测功率。
type Settings struct {
	// Parameters 为通过固件校验的原始五档参数。
	Parameters dc589.Parameters
	// RemovePowerDeciwatts 为 E0 移除检测功率阈值，单位 0.1 W。
	RemovePowerDeciwatts uint16
}

// DefaultSettings 返回出厂默认参数及零移除检测功率阈值。
func DefaultSettings() Settings {
	return Settings{
		Parameters:           dc589.DefaultParameters(),
		RemovePowerDeciwatts: 0,
	}
}

// Apply 将参数表中的高温保护阈值与本地刷卡扣费同步到运行期状态。
func (s Settings) Apply(sensors *Sensors, cards *Cards) {
	table := s.Parameters.Table()
	sensors.TemperatureGuard = table.TemperatureGuard
	cards.DebitTenths = uint8(table.CardAmountCents / 10)
}
