package dc589

import (
	"net"
	"testing"
	"time"

	"wattharbor/internal/protocol/dc589"
)

func TestSimulatorConfigRoundTripRejectionAndRemoteUpgrade(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	inst := startInstance(t, ln.Addr().String(), 1800, string(ScenarioByEnergy), 5, 1)

	mc := acceptAndRegister(t, ln)
	defer func() { _ = mc.conn.Close() }()

	session := [6]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66}
	wantSpec := dc589.LocalConfigSpec{
		RunMode:            1,
		Volume:             2,
		LocalCoinQuantity:  300,
		LocalCardQuantity:  150,
		CardDeductDeciYuan: 25,
		CardRefund:         1,
		TierDeciWatts:      [5]uint16{1150, 2250, 3350, 4450, 5550},
		TierRatioPercent:   dc589.TierRatios{100, 90, 80, 70, 60},
		StopWhenFull:       1,
		FloatDeciWatts:     155,
		FloatSeconds:       2100,
		RemoveSeconds:      450,
		Password:           1234,
		TemperatureGuard:   68,
	}
	params, err := dc589.NewParameters(wantSpec)
	if err != nil {
		t.Fatalf("构造期望参数失败: %v", err)
	}

	// 1. 下发 C3 并校验 C4(0) -> C5 -> C6 无损回显音量、密码和 0.1 W 五档功率。
	mc.send(t, dc589.SetConfigFrame(session, params))
	ack := mc.receiveCmd(t, dc589.CmdConfigAck)
	if ack.Session != session {
		t.Fatalf("C4 会话号不匹配: got %x want %x", ack.Session, session)
	}
	code, err := dc589.ParseConfigAck(ack)
	if err != nil || code != 0 {
		t.Fatalf("C4 应返回成功 0，实际 code=%d err=%v", code, err)
	}

	mc.send(t, dc589.ReadConfigFrame(session))
	report := mc.receiveCmd(t, dc589.CmdConfigReport)
	parsedParams, err := dc589.ParseConfigReport(report)
	if err != nil {
		t.Fatalf("ParseConfigReport 失败: %v", err)
	}
	if parsedParams.LocalSpec() != wantSpec {
		t.Fatalf("C6 回显配置被截断或丢失精度: got %+v want %+v", parsedParams.LocalSpec(), wantSpec)
	}

	// 2. 下发越界音量（volume=9）应返回 C4(2)，且原有有效参数不被覆盖。
	invalidRaw := params.Bytes()
	invalidRaw[1] = 9
	mc.send(t, dc589.Frame{Command: dc589.CmdSetConfig, Session: session, Data: invalidRaw[:]})
	rejAck := mc.receiveCmd(t, dc589.CmdConfigAck)
	if rejCode, err := dc589.ParseConfigAck(rejAck); err != nil || rejCode != 2 {
		t.Fatalf("越界音量应返回 C4 错误码 2，实际 code=%d err=%v", rejCode, err)
	}
	mc.send(t, dc589.ReadConfigFrame(session))
	if afterParams, err := dc589.ParseConfigReport(mc.receiveCmd(t, dc589.CmdConfigReport)); err != nil || afterParams.LocalSpec() != wantSpec {
		t.Fatalf("非法 C3 不应覆盖既有参数: got %+v err=%v", afterParams.LocalSpec(), err)
	}

	// 3. E0 设置与查询校验。
	e0Set, err := dc589.SetRemovePowerFrame(session, 185)
	if err != nil {
		t.Fatal(err)
	}
	mc.send(t, e0Set)
	e1Set, err := dc589.ParseRemovePowerReply(mc.receiveCmd(t, dc589.CmdPowerControlReply))
	if err != nil || e1Set.Failed || e1Set.ValueDeciWatts != 185 {
		t.Fatalf("E0 设置应答异常: %+v err=%v", e1Set, err)
	}
	mc.send(t, dc589.QueryRemovePowerFrame(session))
	e1Query, err := dc589.ParseRemovePowerReply(mc.receiveCmd(t, dc589.CmdPowerControlReply))
	if err != nil || e1Query.Failed || e1Query.ValueDeciWatts != 185 {
		t.Fatalf("E0 查询应答异常: %+v err=%v", e1Query, err)
	}

	// 4. 触发 request-config 控制事件验证合法 0xC7 上行。
	if _, errMsg, ok := inst.Control(t.Context(), ControlEvent{Type: "request-config"}); !ok || errMsg != "" {
		t.Fatalf("触发 request-config 失败: ok=%v err=%q", ok, errMsg)
	}
	cfgReq := mc.receiveCmd(t, dc589.CmdConfigRequest)
	if !dc589.IsConfigRequest(cfgReq) {
		t.Fatalf("模拟器上行的 0xC7 报文格式不合法: %+v", cfgReq)
	}

	// 5. A2 版本更新模式一：不应返回 A3，直接断线并在重连后仍保留既有参数。
	upgFrame, err := dc589.RemoteControlFrame(session, dc589.RemoteControlCommand{
		Action:          dc589.RemoteControlUpgradeMode1,
		UseNewUpgradeID: true,
		UpgradeID:       "SH10SP09",
	})
	if err != nil {
		t.Fatal(err)
	}
	mc.send(t, upgFrame)

	// 等待旧连接收到 EOF（期间绝不能先收到 A3）。
	deadline := time.Now().Add(5 * time.Second)
	closed := false
	for time.Now().Before(deadline) {
		f, ok, rerr := mc.tryNext(200 * time.Millisecond)
		if rerr != nil {
			closed = true
			break
		}
		if ok && f.Command == dc589.CmdRemoteControlResult {
			t.Fatalf("A2 升级成功时协议规定不应向平台上报 A3，却收到: %+v", f)
		}
	}
	if !closed {
		t.Fatal("A2 版本更新后模拟器未断开旧连接重连")
	}

	mc2 := acceptAndRegister(t, ln)
	defer func() { _ = mc2.conn.Close() }()
	mc2.send(t, dc589.ReadConfigFrame(session))
	reconnectedParams, err := dc589.ParseConfigReport(mc2.receiveCmd(t, dc589.CmdConfigReport))
	if err != nil || reconnectedParams.LocalSpec() != wantSpec {
		t.Fatalf("A2 重连后应继续保留原有已下发参数: got %+v err=%v", reconnectedParams.LocalSpec(), err)
	}
}
