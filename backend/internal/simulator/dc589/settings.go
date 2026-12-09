// Package dc589 实现 DC589 充电桩设备模拟器，覆盖 TCP 协议交互、计量计费、状态持久化、环回控制接口与终端界面。
package dc589

import "wattharbor/internal/protocol/dc589"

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
