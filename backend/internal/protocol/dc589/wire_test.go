package dc589

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"slices"
	"testing"
	"time"
)

func TestLargeBoardUsesPortNumberForTwoTelemetryPackets(t *testing.T) {
	identity := DeviceIdentity{BoardID: "0000000000000012", ModuleID: "00abcdef00000000"}
	for _, tc := range []struct {
		name   string
		states []uint8
		ports  []uint8
		groups [2][]uint8
	}{
		{"低端口空闲", make([]uint8, 16), []uint8{11, 16}, [2][]uint8{nil, {11, 16}}},
		{"后一包含所有高端口", make([]uint8, 24), []uint8{24, 1, 11, 10, 21}, [2][]uint8{{1, 10}, {24, 11, 21}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meters := make([]PortMeter, 0, len(tc.ports))
			for _, port := range tc.ports {
				meters = append(meters, PortMeter{Port: port})
			}
			device := DeviceTelemetry{TemperatureC: 20}
			pings, err := PortHeartbeatsWithTelemetry(identity, device, tc.states, meters)
			if err != nil {
				t.Fatal(err)
			}
			replies, err := AllPortsReply(Frame{Command: CmdAllPortsQuery, Data: []byte{0}}, device, tc.states, meters)
			if err != nil {
				t.Fatal(err)
			}
			for i, frames := range [][]Frame{pings, replies} {
				if len(frames) != 2 {
					t.Fatalf("应固定两包，得到 %d 包", len(frames))
				}
				for j, frame := range frames {
					if _, err := Encode(frame); err != nil {
						t.Fatal(err)
					}
					data := frame.Data
					if i == 0 {
						data = data[17:]
					}
					telemetry, err := parseTelemetry(data)
					if err != nil || telemetry.ChargingPortCount != uint8(len(tc.ports)) || !slices.Equal(telemetry.PortStates, tc.states) {
						t.Fatalf("两包均应携带整机计量总数和端口状态: %+v %v", telemetry, err)
					}
					var ports []uint8
					for _, meter := range telemetry.Meters {
						ports = append(ports, meter.Port)
					}
					if !slices.Equal(ports, tc.groups[j]) {
						t.Fatalf("第 %d 包端口为 %v，期望 %v", j+1, ports, tc.groups[j])
					}
				}
			}
		})
	}
	meters := make([]PortMeter, 16)
	for i := range meters {
		meters[i].Port = uint8(i + 11)
	}
	if _, err := PortHeartbeatsWithTelemetry(identity, DeviceTelemetry{}, make([]uint8, 26), meters); !errors.Is(err, ErrLength) {
		t.Fatalf("超出最大帧载荷时应拒绝发送: %v", err)
	}
}

// 由历史 Go DC589 Build* 与 Encode 生成的静态十六进制字节夹具（对齐 go_wire.rs）。
// 平台时间固定为 2026-11-28 13:30:00 UTC，会话号固定为 010203040506。
const (
	hexRegister              = "EE35A00000000000005348240514082652534831304850303153483130535030326B000863121077410587898604041018C0013999111E"
	hexRegisterReply         = "EE0FA101020304050600261128213000A7"
	hexHeartbeat             = "EE21A4000000000000534824051408265208631210774105871100DC004B020000008E"
	hexHeartbeatAck          = "EE09A500000000000001AD"
	hexHeartbeatSetting      = "EE0BA60102030405063C000197"
	hexHeartbeatSettingReply = "EE09A701020304050600A9"
	hexTimeRequest           = "EE0EA8000000000000000000000000A6"
	hexTimeReply             = "EE0EA9000000000000261128213000A9"
	hexStop                  = "EE09B900000000000005B5"
)

func wireBytes(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("十六进制夹具 %q 无效: %v", s, err)
	}
	return b
}

func sampleIdentity() DeviceIdentity {
	return DeviceIdentity{
		BoardID:         "5348240514082652",
		HardwareVersion: "SH10HP01",
		SoftwareID:      "SH10SP02",
		SoftwareVersion: 107,
		ModuleID:        "0863121077410587",
		SIM:             "898604041018C0013999",
		Signal:          17,
	}
}

func mustEncode(t *testing.T, f Frame) []byte {
	t.Helper()
	raw, err := Encode(f)
	if err != nil {
		t.Fatalf("编码帧 %#x 失败: %v", f.Command, err)
	}
	return raw
}

func mustDecode(t *testing.T, s string) Frame {
	t.Helper()
	f, err := Decode(wireBytes(t, s))
	if err != nil {
		t.Fatalf("解码夹具 %s 失败: %v", s, err)
	}
	return f
}

func TestPlatformRegistrationHeartbeatAndClockMatchGo(t *testing.T) {
	reg := mustDecode(t, hexRegister)
	id, err := ParseRegistration(reg)
	if err != nil {
		t.Fatalf("解析 A0 失败: %v", err)
	}
	if id.BoardID != "5348240514082652" ||
		string(id.HardwareVersion[:]) != "SH10HP01" ||
		string(id.SoftwareID[:]) != "SH10SP02" ||
		id.SoftwareVersion != 107 ||
		id.ModuleID != "0863121077410587" ||
		id.SIM != "898604041018C0013999" ||
		id.Signal != 17 {
		t.Fatalf("注册字段不符: %+v", id)
	}
	reg.Data[0] = 0x0a
	if _, err := ParseRegistration(reg); err == nil {
		t.Fatal("非十进制板号应被拒绝")
	}

	hb := mustDecode(t, hexHeartbeat)
	sample, err := ParseHeartbeat(hb)
	if err != nil {
		t.Fatalf("解析 A4 失败: %v", err)
	}
	if sample.BoardID != id.BoardID || sample.ModuleID != id.ModuleID || sample.Signal != 17 || sample.Telemetry == nil {
		t.Fatalf("A4 字段不符: %+v", sample)
	}
	if sample.Telemetry.Device != DefaultDeviceTelemetry() ||
		!bytes.Equal(sample.Telemetry.PortStates, []byte{0, 0}) ||
		sample.Telemetry.ChargingPortCount != 0 ||
		len(sample.Telemetry.Meters) != 0 {
		t.Fatalf("A4 遥测不符: %+v", sample.Telemetry)
	}
	hb.Data = hb.Data[:17]
	shortSample, err := ParseHeartbeat(hb)
	if err != nil || shortSample.Telemetry != nil {
		t.Fatalf("短心跳应成功且 Telemetry=nil: err=%v sample=%+v", err, shortSample)
	}
	hb.Data = hb.Data[:16]
	if _, err := ParseHeartbeat(hb); err == nil {
		t.Fatal("不足 17 字节 A4 必须报错")
	}

	instant := time.Date(2026, time.November, 28, 13, 30, 0, 0, time.UTC)
	session := [6]byte{1, 2, 3, 4, 5, 6}
	regReply, err := RegistrationReply(session, instant)
	if err != nil {
		t.Fatalf("RegistrationReply 失败: %v", err)
	}
	hbSet, err := SetHeartbeat(session, 60, true)
	if err != nil {
		t.Fatalf("SetHeartbeat 失败: %v", err)
	}
	clkReply, err := ClockReply([6]byte{}, instant)
	if err != nil {
		t.Fatalf("ClockReply 失败: %v", err)
	}
	for _, tc := range []struct {
		frame Frame
		hex   string
	}{
		{regReply, hexRegisterReply},
		{HeartbeatReply([6]byte{}), hexHeartbeatAck},
		{hbSet, hexHeartbeatSetting},
		{clkReply, hexTimeReply},
	} {
		if got := mustEncode(t, tc.frame); !bytes.Equal(got, wireBytes(t, tc.hex)) {
			t.Fatalf("帧 %#x 编码不一致: got=%X want=%s", tc.frame.Command, got, tc.hex)
		}
	}
	if _, err := SetHeartbeat(session, 0, false); err == nil {
		t.Fatal("周期为 0 必须拒绝")
	}
	reply := mustDecode(t, hexHeartbeatSettingReply)
	if ok, err := HeartbeatSettingAccepted(reply); err != nil || !ok {
		t.Fatalf("A7 应解析为接受: ok=%v err=%v", ok, err)
	}
	reply.Data[0] = 13
	if ok, err := HeartbeatSettingAccepted(reply); err != nil || ok {
		t.Fatalf("A7 非零应解析为拒绝: ok=%v err=%v", ok, err)
	}
	reply.Data = append(reply.Data, 0)
	if _, err := HeartbeatSettingAccepted(reply); err == nil {
		t.Fatal("A7 畸形长度必须报错")
	}
}

func TestPlatformPreservesHeartbeatFragmentsAndFieldBounds(t *testing.T) {
	id := DeviceIdentity{
		BoardID:         "0000000000000012",
		HardwareVersion: "TESTHW01",
		SoftwareID:      "TESTSW01",
		SoftwareVersion: 19,
		ModuleID:        "00abcdef00000000",
		SIM:             "01234567890123456789",
		Signal:          4,
	}
	device := DeviceTelemetry{Status: 5, VoltageV: 260, TemperatureC: -4}
	meters := make([]PortMeter, 11)
	for i := range meters {
		meters[i] = PortMeter{
			Port:             uint8(i + 1),
			RemainingSeconds: 613,
			ChargedSeconds:   395,
			RemainingWh:      303,
			ChargedWh:        398,
			PowerDeciwatts:   1333,
		}
	}
	states := make([]uint8, 12)
	for i := range states {
		states[i] = 1
	}
	frames, err := PortHeartbeatsWithTelemetry(id, device, states, meters)
	if err != nil {
		t.Fatalf("构造分片心跳失败: %v", err)
	}
	if len(frames) != 2 {
		t.Fatalf("期望 2 个分片，实际 %d", len(frames))
	}
	for idx, f := range frames {
		hb, err := ParseHeartbeat(f)
		if err != nil {
			t.Fatalf("解析第 %d 分片失败: %v", idx, err)
		}
		if hb.BoardID != id.BoardID || hb.ModuleID != "00ABCDEF00000000" {
			t.Fatalf("分片身份不符: %+v", hb)
		}
		if hb.Telemetry.Device != device || hb.Telemetry.ChargingPortCount != 11 {
			t.Fatalf("分片遥测不符: %+v", hb.Telemetry)
		}
		wantMeters := meters[:10]
		if idx == 1 {
			wantMeters = meters[10:]
		}
		if len(hb.Telemetry.Meters) != len(wantMeters) {
			t.Fatalf("分片计量数量不符")
		}
	}

	firstMeter := 23 + 12
	for _, tc := range []struct {
		offset int
		val    uint8
	}{
		{21, 65},
		{22 + 12, 9},
		{22 + 12, 13},
		{firstMeter, 0},
		{firstMeter, 13},
		{firstMeter + 3, 60},
		{firstMeter + 6, 60},
		{firstMeter + 13, 1},
	} {
		bad := Frame{Command: frames[0].Command, Data: append([]byte(nil), frames[0].Data...)}
		bad.Data[tc.offset] = tc.val
		if _, err := ParseHeartbeat(bad); err == nil {
			t.Fatalf("错误字段偏移 %d 应报错", tc.offset)
		}
	}
}

func TestOnlineCardRequestsAndRepliesMatchGo(t *testing.T) {
	const card uint32 = 17564161
	fSwipe, err := CardSwipe(2, card, 10)
	if err != nil || !bytes.Equal(mustEncode(t, fSwipe), wireBytes(t, "EE12B60000000000000201020C010A00000000A2")) {
		t.Fatalf("B6 编码不符: err=%v", err)
	}
	fBal, err := CardBalanceQuery(card)
	if err != nil || !bytes.Equal(mustEncode(t, fBal), wireBytes(t, "EE0DD00000000000000001020C01D3")) {
		t.Fatalf("D0 编码不符: err=%v", err)
	}
	sw, err := ParseCardSwipe(mustDecode(t, "EE12B60000000000000201020C010A00000000A2"))
	if err != nil || sw.Port != 2 || sw.Number != card {
		t.Fatalf("B6 解码不符: %+v err=%v", sw, err)
	}
	if num, err := ParseCardBalance(mustDecode(t, "EE0DD00000000000000001020C01D3")); err != nil || num != card {
		t.Fatalf("D0 解码不符: num=%d err=%v", num, err)
	}
	d1, err := PlatformCardBalanceReply([6]byte{}, card, false, 100)
	if err != nil || !bytes.Equal(mustEncode(t, d1), wireBytes(t, "EE0FD10000000000000001020C016400B4")) {
		t.Fatalf("D1 编码不符: err=%v", err)
	}
	bd, err := PlatformCardDeniedReply([6]byte{}, card, true, 88)
	if err != nil || !bytes.Equal(mustEncode(t, bd), wireBytes(t, "EE11BD0000000000000101020C0100000000A3")) {
		t.Fatalf("BD 编码不符: err=%v", err)
	}

	for _, tc := range []struct {
		hex     string
		valid   bool
		balance uint16
		denied  bool
	}{
		{"EE0FD10000000000000001020C016400B4", true, 100, false},
		{"EE11BD0000000000000001020C0158000000FA", true, 88, true},
		{"EE11BD0000000000000101020C0100000000A3", false, 0, true},
	} {
		rep, err := ParseCardStatusReply(mustDecode(t, tc.hex))
		if err != nil || rep.Card != card || rep.Valid != tc.valid || rep.BalanceTenths != tc.balance || rep.Denied != tc.denied {
			t.Fatalf("卡应答 %s 解析不符: %+v err=%v", tc.hex, rep, err)
		}
	}
	if CardBalanceUnits(-10) != 0 || CardBalanceUnits(10000000) != math.MaxUint16 {
		t.Fatal("CardBalanceUnits 钳位逻辑错误")
	}
}

func TestPlatformFaultAndChargeEndAcrossMidnight(t *testing.T) {
	f := mustDecode(t, "EE0DC0000000000000FFAA82E700FD")
	evt, err := ParseFault(f)
	if err != nil || evt.Port != 0xff || evt.Code != 0xaa {
		t.Fatalf("C0 解析不符: %+v err=%v", evt, err)
	}
	if !bytes.Equal(mustEncode(t, FaultReply(f.Session, evt.Port)), wireBytes(t, "EE0AC100000000000000FF34")) {
		t.Fatal("C1 编码不符")
	}

	endFrame := mustDecode(t, "EE34BB0000000000000101001234567890123426112823595026112900012000001E0001001E02000003000000000000000702DC05E7")
	rpt, err := ParseEndReport(endFrame)
	if err != nil {
		t.Fatalf("BB 解析失败: %v", err)
	}
	if rpt.Order != "0012345678901234" || rpt.ChargedSeconds != 90 || rpt.ChargedWh != 3 || rpt.PowerDeciwatts != 1500 {
		t.Fatalf("BB 字段不符: %+v", rpt)
	}
	if rpt.EndedAt.Sub(rpt.StartedAt) != 90*time.Second {
		t.Fatalf("BB 跨午夜时长不符: %v", rpt.EndedAt.Sub(rpt.StartedAt))
	}
	if !bytes.Equal(mustEncode(t, EndReportReply(endFrame.Session, rpt.Port)), wireBytes(t, "EE0ABC0000000000000001B7")) {
		t.Fatal("BC 编码不符")
	}
}

func TestChargeEndEnergyPreservesUint16Bounds(t *testing.T) {
	frame := mustDecode(t, "EE34BB0000000000000101001234567890123426112823595026112900012000001E0001001E02000003000000000000000702DC05E7")
	for _, wh := range []uint16{math.MaxUint16 - 1, math.MaxUint16} {
		binary.LittleEndian.PutUint16(frame.Data[32:34], wh)
		report, err := ParseEndReport(frame)
		if err != nil || report.ChargedWh != wh {
			t.Fatalf("结束帧电量应保留 %d Wh，实际 %d: %v", wh, report.ChargedWh, err)
		}
	}
}

func TestFiveTierConfigAndPowerControlMatchGo(t *testing.T) {
	read := mustDecode(t, "EE09C501020304050600CB")
	rep, ok := ConfigReport(read, DefaultParameters())
	if !ok || !bytes.Equal(mustEncode(t, rep), wireBytes(t, "EE29C601020304050600043C003C000A00E803D007B80BA00F8813646464646400320008072C01B82250E3")) {
		t.Fatalf("C6 默认参数编码不符")
	}
	set := mustDecode(t, "EE29C301020304050600023C003C000F00E903D007B80BA00F8813646464646400320008079001D2045F1B")
	params, err := DecodeParameters(set.Data)
	if err != nil {
		t.Fatalf("C3 参数表解码失败: %v", err)
	}
	tbl := params.Table()
	if tbl.CardAmountCents != 150 || tbl.TemperatureGuard != 95 || tbl.RemoveSeconds != 400 || tbl.TierWatts[0] != 100 {
		t.Fatalf("C3 参数表字段不符: %+v", tbl)
	}
	rep2, ok := ConfigReport(read, params)
	if !ok || !bytes.Equal(mustEncode(t, rep2), wireBytes(t, "EE29C601020304050600023C003C000F00E903D007B80BA00F8813646464646400320008079001D2045F1E")) {
		t.Fatalf("C6 自定义参数编码不符")
	}
	set.Data[32] = 49
	_, err = DecodeParameters(set.Data)
	var rej *ConfigRejectedError
	if !errors.As(err, &rej) || rej.Code != 13 {
		t.Fatalf("期望 C4 错误码 13，实际 %v", err)
	}
	if !bytes.Equal(mustEncode(t, ConfigAck(set.Session, rej.Code)), wireBytes(t, "EE09C40102030405060DC7")) {
		t.Fatal("C4 编码不符")
	}
	if !bytes.Equal(mustEncode(t, ConfigRequest()), wireBytes(t, "EE09C700000000000000CE")) {
		t.Fatal("C7 编码不符")
	}

	e0Set := mustDecode(t, "EE0EE001020304050601007D00000095")
	e0Query := mustDecode(t, "EE0EE0010203040506000000000000E9")
	e1Reply, changed, err := PowerControlReply(e0Set, 0)
	if err != nil || changed == nil || *changed != 125 || !bytes.Equal(mustEncode(t, e1Reply), wireBytes(t, "EE0EE101020304050601007D00000094")) {
		t.Fatalf("E0 设置应答不符: err=%v changed=%v", err, changed)
	}
	e1Query, changedQ, err := PowerControlReply(e0Query, 125)
	if err != nil || changedQ != nil || !bytes.Equal(mustEncode(t, e1Query), wireBytes(t, "EE0EE101020304050600007D00000095")) {
		t.Fatalf("E0 查询应答不符: err=%v changed=%v", err, changedQ)
	}
}

func TestBandAndDiagnosticPortReportsMatchGo(t *testing.T) {
	rawBand := wireBytes(t, "EE11C2000000000000010164005A0002D00738")
	fBand, err := ChargingBand(ChargingBandReport{
		Port: 1, BandBefore: 1, BandAfter: 2, MinutesBefore: 100, MinutesAfter: 90, PowerDeciwatts: 2000,
	})
	if err != nil || !bytes.Equal(mustEncode(t, fBand), rawBand) {
		t.Fatalf("C2 编码不符: err=%v", err)
	}
	meter, err := ParseBandMeter(mustDecode(t, "EE11C2000000000000010164005A0002D00738"))
	if err != nil || meter.Port != 1 || meter.RemainingSeconds != 5400 || meter.PowerDeciwatts != 2000 {
		t.Fatalf("C2 解码不符: %+v err=%v", meter, err)
	}

	startedAt := time.Date(2024, time.August, 28, 2, 0, 0, 0, time.UTC)
	single, err := SinglePortReply([6]byte{}, 1, 1, &PortChargeReport{
		Meter: PortMeter{
			Port: 1, RemainingSeconds: 6000, ChargedSeconds: 600, RemainingWh: 0, ChargedWh: 10, PowerDeciwatts: 1000,
		},
		StartedAt: startedAt, Mode: 0, Consumer: 2, Band: 1,
	})
	if err != nil || !bytes.Equal(mustEncode(t, single), wireBytes(t, "EE2CB300000000000001010000000000000000240828100000640000000A00000200000A00E80300000000000006")) {
		t.Fatalf("B3 编码不符: err=%v", err)
	}
}

func TestDeviceChargingAndSensorFramesMatchGo(t *testing.T) {
	id := sampleIdentity()
	twoPorts := uint8(2)
	if !bytes.Equal(mustEncode(t, func() Frame { f, _ := Register(id); return f }()), wireBytes(t, hexRegister)) {
		t.Fatal("A0 编码不符")
	}
	if !bytes.Equal(mustEncode(t, func() Frame { f, _ := IdleHeartbeat(id, &twoPorts); return f }()), wireBytes(t, hexHeartbeat)) {
		t.Fatal("A4 空闲编码不符")
	}
	if !bytes.Equal(mustEncode(t, TimeRequest()), wireBytes(t, hexTimeRequest)) {
		t.Fatal("A8 编码不符")
	}

	startFrame := mustDecode(t, "EE1BB70102030405060100123456789012340002020000000000000014")
	cmd, err := ParseStartCommand(startFrame)
	if err != nil {
		t.Fatalf("B7 解析失败: %v", err)
	}
	rebuilt, err := StartFrame(startFrame.Session, cmd)
	if err != nil || !rebuilt.Equal(startFrame) {
		t.Fatalf("B7 往返不一致: err=%v", err)
	}
	if !bytes.Equal(mustEncode(t, StartReply(startFrame.Session, 0, 1)), wireBytes(t, "EE0AB80102030405060001B4")) {
		t.Fatal("B8 编码不符")
	}

	stopFrame := mustDecode(t, "EE09B901020304050601B6")
	if port, err := ParseStopCommand(stopFrame); err != nil || port != 1 {
		t.Fatalf("B9 解析不符: port=%d err=%v", port, err)
	}
	if !bytes.Equal(mustEncode(t, StopReply(stopFrame.Session, 0x10, 1)), wireBytes(t, "EE0ABA0102030405061001A6")) {
		t.Fatal("BA 编码不符")
	}

	dev := DeviceTelemetry{Status: 2, VoltageV: 231, TemperatureC: 80}
	hbs, err := PortHeartbeatsWithTelemetry(id, dev, []uint8{3, 0}, nil)
	if err != nil || !bytes.Equal(mustEncode(t, hbs[0]), wireBytes(t, "EE21A4000000000000534824051408265208631210774105871102E70082020300007D")) {
		t.Fatalf("带传感器 A4 编码不符: err=%v", err)
	}
	for _, tc := range []struct {
		port uint8
		code uint8
		hex  string
	}{
		{0xff, 0xaa, "EE0DC0000000000000FFAA82E700FD"},
		{0xff, 0xbb, "EE0DC0000000000000FFBB82E700EC"},
		{1, 3, "EE0DC0000000000000010382E700AA"},
	} {
		f, err := FaultReport(tc.port, tc.code, 80, 231)
		if err != nil || !bytes.Equal(mustEncode(t, f), wireBytes(t, tc.hex)) {
			t.Fatalf("C0(%d,%#x) 编码不符: err=%v", tc.port, tc.code, err)
		}
	}
}

func TestStreamFramingShortReadsAndBounds(t *testing.T) {
	reg := wireBytes(t, hexRegister)
	stop := wireBytes(t, hexStop)
	for split := 0; split < len(reg); split++ {
		var buf bytes.Buffer
		buf.Write(reg[:split])
		if _, ok, err := DecodeNextFrame(&buf); err != nil || ok {
			t.Fatalf("半帧 split=%d 不应成功解出: ok=%v err=%v", split, ok, err)
		}
		buf.Write(reg[split:])
		buf.Write(stop)

		f1, ok1, err1 := DecodeNextFrame(&buf)
		if err1 != nil || !ok1 || !f1.Equal(mustDecode(t, hexRegister)) {
			t.Fatalf("第 1 帧解码失败 split=%d: ok=%v err=%v", split, ok1, err1)
		}
		f2, ok2, err2 := DecodeNextFrame(&buf)
		if err2 != nil || !ok2 || !f2.Equal(mustDecode(t, hexStop)) || buf.Len() != 0 {
			t.Fatalf("第 2 帧解码失败 split=%d: ok=%v err=%v rem=%d", split, ok2, err2, buf.Len())
		}
	}

	raw := wireBytes(t, hexStop)
	raw[len(raw)-1] ^= 1
	if _, err := Decode(raw); !errors.Is(err, ErrChecksum) {
		t.Fatalf("期望 ErrChecksum，实际 %v", err)
	}
	raw[1] = 8
	if _, err := Decode(raw); !errors.Is(err, ErrLength) {
		t.Fatalf("期望 ErrLength，实际 %v", err)
	}
	raw[0] = 0xff
	if _, err := Decode(raw); !errors.Is(err, ErrHeader) {
		t.Fatalf("期望 ErrHeader，实际 %v", err)
	}
}
