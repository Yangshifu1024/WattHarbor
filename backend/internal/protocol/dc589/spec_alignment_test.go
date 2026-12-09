package dc589

import (
	"testing"
	"time"
)

func testSpecFrame(command uint8, data []byte) Frame {
	return Frame{
		Command: command,
		Session: [6]byte{1, 2, 3, 4, 5, 6},
		Data:    data,
	}
}

func TestDeviceAlertRecoversByStatusBit(t *testing.T) {
	hot := TelemetryHighTemperature
	smoke := TelemetrySmoke
	voltage := TelemetryInputVoltage
	reserved := uint8(0b1111_1000)
	u8ptr := func(v uint8) *uint8 { return &v }

	if !AlertRecovered("high_temperature", u8ptr(0), nil) {
		t.Fatal("status=0 应允许高温销警")
	}
	if AlertRecovered("high_temperature", u8ptr(hot), nil) {
		t.Fatal("高温位未清零不得销警")
	}
	if !AlertRecovered("high_temperature", u8ptr(smoke|voltage|reserved), nil) {
		t.Fatal("高温位已清零时，其余告警位不应阻挡高温销警")
	}
	if AlertRecovered("smoke", u8ptr(smoke|reserved), nil) || !AlertRecovered("smoke", u8ptr(hot|reserved), nil) {
		t.Fatal("烟雾销警位判定错误")
	}
	if AlertRecovered("device_fault", u8ptr(voltage), nil) || !AlertRecovered("device_fault", u8ptr(hot|smoke|reserved), nil) {
		t.Fatal("整机电压故障销警判定错误")
	}
	if AlertRecovered("smoke", nil, []uint8{0}) || AlertRecovered("high_temperature", nil, []uint8{0}) {
		t.Fatal("缺少整机状态时设备级告警不应恢复")
	}

	if !AlertRecovered("port_fault_1", u8ptr(0xff), []uint8{2}) {
		t.Fatal("端口状态<=2应恢复")
	}
	if AlertRecovered("port_fault_1", u8ptr(0), []uint8{3}) {
		t.Fatal("端口状态=3不应恢复")
	}
	if !AlertRecovered("port_fault_2", nil, []uint8{4, 1}) || AlertRecovered("port_fault_3", u8ptr(0), []uint8{0, 0}) {
		t.Fatal("多端口故障销警边界错误")
	}
}

func TestEndReportAcceptsBandsSixThroughEight(t *testing.T) {
	started := time.Date(2026, time.November, 28, 15, 59, 50, 0, time.UTC)
	buildEnd := func(band uint8) (Frame, error) {
		return ChargeEnd(ChargeEndReport{
			Meter: PortMeter{
				Port: 1, RemainingSeconds: 30, ChargedSeconds: 90, ChargedWh: 3, PowerDeciwatts: 1500,
			},
			Order:     [8]byte{0x00, 0x12, 0x34, 0x56, 0x78, 0x90, 0x12, 0x34},
			StartedAt: started,
			EndedAt:   started.Add(90 * time.Second),
			Mode:      0, Consumer: 2, Reason: 7, Band: band,
		})
	}
	for band := uint8(1); band <= 8; band++ {
		f, err := buildEnd(band)
		if err != nil || f.Data[41] != band {
			t.Fatalf("档位 %d 编码失败: err=%v", band, err)
		}
		parsed, err := ParseEndReport(f)
		if err != nil || parsed.Port != 1 || parsed.ChargedSeconds != 90 || parsed.PowerDeciwatts != 1500 {
			t.Fatalf("档位 %d 解析失败: %+v err=%v", band, parsed, err)
		}
	}
	if _, err := buildEnd(0); err == nil {
		t.Fatal("档位 0 应拒绝编码")
	}
	if _, err := buildEnd(9); err == nil {
		t.Fatal("档位 9 应拒绝编码")
	}
	legacy, _ := buildEnd(5)
	legacy.Data[41] = 0
	if _, err := ParseEndReport(legacy); err != nil {
		t.Fatalf("历史档位 0 结束帧应兼容解析: %v", err)
	}
	legacy.Data[41] = 9
	if _, err := ParseEndReport(legacy); err == nil {
		t.Fatal("档位 9 结束帧应拒绝")
	}
	legacy.Data[41] = 8
	legacy.Data[24] = 60
	if _, err := ParseEndReport(legacy); err == nil {
		t.Fatal("剩余秒数=60应拒绝")
	}
}

func TestHeartbeatSettingReplyMapsMalformedPayloadToDiagnosticCode(t *testing.T) {
	if code, ok := ConfigResult(testSpecFrame(CmdHeartbeatSettingReply, []byte{0})); !ok || code != 0 {
		t.Fatalf("A7=0 应返回 (0, true)")
	}
	for _, rej := range []uint8{1, 2, 0xff} {
		if code, ok := ConfigResult(testSpecFrame(CmdHeartbeatSettingReply, []byte{rej})); !ok || code != 1 {
			t.Fatalf("A7=%#x 应映射为 1，实际 %d", rej, code)
		}
	}
	for _, malformed := range [][]byte{{}, {0, 0}, {1, 0, 0}} {
		if code, ok := ConfigResult(testSpecFrame(CmdHeartbeatSettingReply, malformed)); !ok || code != 0xff {
			t.Fatalf("A7 畸形载荷 %v 应映射为诊断码 0xff，实际 %d", malformed, code)
		}
	}
}

func TestConfigReportAcceptsFiveAndEightTierTables(t *testing.T) {
	for _, l := range []int{33, 42} {
		buf := make([]byte, l)
		for i := range buf {
			buf[i] = 0x11
		}
		if code, ok := ConfigResult(testSpecFrame(0xc6, buf)); !ok || code != 0 {
			t.Fatalf("C6 长度 %d 应返回 0", l)
		}
	}
	for _, l := range []int{0, 32, 34, 41, 43} {
		if code, ok := ConfigResult(testSpecFrame(0xc6, make([]byte, l))); !ok || code != 0xff {
			t.Fatalf("C6 异常长度 %d 应返回 0xff", l)
		}
	}
}

func TestParameterVolumeAllowsZeroThroughEight(t *testing.T) {
	def := DefaultParameters().Bytes()
	for vol := uint8(0); vol <= 8; vol++ {
		b := def
		b[1] = vol
		if _, err := DecodeParameters(b[:]); err != nil {
			t.Fatalf("音量 %d 应允许: %v", vol, err)
		}
	}
	b := def
	b[0] = 4
	b[1] = 8
	p, err := DecodeParameters(b[:])
	if err != nil || p.Table().RunMode != 4 {
		t.Fatalf("mode=4, vol=8 应有效: %v", err)
	}
}

func TestOfflineRegisterReplyDecodesAllZeroClock(t *testing.T) {
	a1 := func(status uint8, clk [6]byte) Frame {
		return testSpecFrame(0xa1, append([]byte{status}, clk[:]...))
	}
	off, err := ParseRegisterReply(a1(1, [6]byte{}))
	if err != nil || off.Status != 1 || off.ServerTime != nil {
		t.Fatalf("离线全零时钟应解析为 ServerTime=nil: %+v err=%v", off, err)
	}
	if _, err := ParseRegisterReply(a1(0, [6]byte{})); err == nil {
		t.Fatal("在线状态不能带全零时间")
	}
	if _, err := ParseRegisterReply(a1(1, [6]byte{0x24, 0x00, 0x15, 0x09, 0x30, 0x30})); err == nil {
		t.Fatal("离线非全零时钟仍需校验月份")
	}
	on, err := ParseRegisterReply(a1(0, [6]byte{0x24, 0x03, 0x15, 0x09, 0x30, 0x30}))
	if err != nil || on.ServerTime == nil {
		t.Fatalf("在线 A1 解析失败: %v", err)
	}
	_, offSec := on.ServerTime.Zone()
	if on.ServerTime.Year() != 2024 || on.ServerTime.Month() != time.March || on.ServerTime.Day() != 15 || offSec != 8*3600 {
		t.Fatalf("在线 A1 时间不符: %v", on.ServerTime)
	}
}
