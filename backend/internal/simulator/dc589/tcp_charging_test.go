package dc589

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net"
	"testing"
	"time"

	"wattharbor/internal/protocol/dc589"
)

func wireHex(t *testing.T, hexStr string) dc589.Frame {
	t.Helper()
	raw, err := hex.DecodeString(hexStr)
	if err != nil {
		t.Fatalf("十六进制样例错误 %q: %v", hexStr, err)
	}
	f, err := dc589.Decode(raw)
	if err != nil {
		t.Fatalf("解码夹具帧失败 %q: %v", hexStr, err)
	}
	return f
}

type mockConn struct {
	conn net.Conn
	r    *bufio.Reader
	buf  bytes.Buffer
}

func newMockConn(c net.Conn) *mockConn {
	return &mockConn{conn: c, r: bufio.NewReader(c)}
}

func (m *mockConn) send(t *testing.T, f dc589.Frame) {
	t.Helper()
	if err := sendFrame(m.conn, f); err != nil {
		t.Fatalf("发送夹具帧失败: %v", err)
	}
}

func (m *mockConn) tryNext(timeout time.Duration) (dc589.Frame, bool, error) {
	if err := m.conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return dc589.Frame{}, false, err
	}
	defer m.conn.SetReadDeadline(time.Time{})
	f, err := readNextFrame(m.r, &m.buf)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return dc589.Frame{}, false, nil
		}
		return dc589.Frame{}, false, err
	}
	return f, true, nil
}

func (m *mockConn) receiveUntil(t *testing.T, pred func(uint8) bool) dc589.Frame {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		f, ok, err := m.tryNext(time.Until(deadline))
		if err != nil {
			t.Fatalf("读取设备帧失败: %v", err)
		}
		if !ok {
			break
		}
		switch f.Command {
		case 0xa8:
			m.send(t, wireHex(t, "EE0EA9000000000000261128213000A9"))
		case 0xa4:
			m.send(t, wireHex(t, "EE09A500000000000001AD"))
		}
		if pred(f.Command) {
			return f
		}
	}
	t.Fatal("等待预期指令超时")
	return dc589.Frame{}
}

func (m *mockConn) receiveCmd(t *testing.T, cmd uint8) dc589.Frame {
	t.Helper()
	return m.receiveUntil(t, func(c uint8) bool { return c == cmd })
}

func acceptAndRegister(t *testing.T, ln net.Listener) *mockConn {
	t.Helper()
	if tl, ok := ln.(*net.TCPListener); ok {
		_ = tl.SetDeadline(time.Now().Add(10 * time.Second))
		defer tl.SetDeadline(time.Time{})
	}
	c, err := ln.Accept()
	if err != nil {
		t.Fatalf("接受模拟器连接失败: %v", err)
	}
	mc := newMockConn(c)
	mc.receiveCmd(t, 0xa0)
	mc.send(t, wireHex(t, "EE0FA101020304050600261128213000A7"))
	mc.send(t, wireHex(t, "EE0BA60102030405063C000197"))
	return mc
}

func startInstance(t *testing.T, gateway string, power uint16, scenario string, faultSec, reconnSec uint16) *Instance {
	t.Helper()
	if faultSec == 0 {
		faultSec = 5
	}
	if reconnSec == 0 {
		reconnSec = 3
	}
	opts := DefaultOptions()
	opts.Gateway = gateway
	opts.PowerDeciwatts = power
	opts.Scenario = scenario
	opts.FaultAfterSeconds = faultSec
	opts.ReconnectAfterSeconds = reconnSec

	inst, err := NewInstance(opts, nil)
	if err != nil {
		t.Fatalf("创建模拟器实例失败: %v", err)
	}
	if err := inst.Start(context.Background()); err != nil {
		t.Fatalf("启动模拟器实例失败: %v", err)
	}
	t.Cleanup(inst.Stop)
	return inst
}

func mustControl(t *testing.T, inst *Instance, ev ControlEvent) *Snapshot {
	t.Helper()
	snap, errMsg, ok := inst.Control(context.Background(), ev)
	if !ok {
		t.Fatalf("控制通道不可用: %+v", ev)
	}
	if errMsg != "" {
		t.Fatalf("控制操作被拒绝 (%+v): %s", ev, errMsg)
	}
	return snap
}

func TestFaultScenarioQueuesReportsAndReplaysOnReconnect(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	inst := startInstance(t, ln.Addr().String(), 1500, "fault", 1, 1)
	mc := acceptAndRegister(t, ln)

	mc.send(t, wireHex(t, "EE1BB70102030405060100123456789012340002020000000000000014"))
	if got := mc.receiveCmd(t, 0xb8); !bytes.Equal(got.Data, []byte{0, 1}) {
		t.Fatalf("B8 响应错误: %v", got.Data)
	}
	fault := mc.receiveCmd(t, 0xc0)
	if !bytes.Equal(fault.Data, []byte{1, 0x35, 75, 220, 0}) {
		t.Fatalf("C0 数据不匹配: %v", fault.Data)
	}
	end := mc.receiveCmd(t, 0xbb)
	if end.Data[40] != 3 {
		t.Fatalf("故障结束原因码应为 3: got %d", end.Data[40])
	}

	snap := mustControl(t, inst, ControlEvent{Type: "state"})
	if len(snap.Charging) != 0 || snap.PendingEnds != 1 || snap.PendingFaults != 1 {
		t.Fatalf("故障停充待确认计数异常: %+v", snap)
	}
	mc.conn.Close()

	mc2 := acceptAndRegister(t, ln)
	defer mc2.conn.Close()
	if replayedFault := mc2.receiveCmd(t, 0xc0); !replayedFault.Equal(fault) {
		t.Fatalf("重连未重放 C0: got %+v", replayedFault)
	}
	if replayedEnd := mc2.receiveCmd(t, 0xbb); !replayedEnd.Equal(end) {
		t.Fatalf("重连未重放 BB: got %+v", replayedEnd)
	}
}

func TestSilentScenarioSendsInitialTimeRequestThenHolds(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	inst := startInstance(t, ln.Addr().String(), 1500, "silent", 5, 3)
	mc := acceptAndRegister(t, ln)
	defer mc.conn.Close()

	mc.receiveCmd(t, 0xa8)
	snap := mustControl(t, inst, ControlEvent{Type: "state"})
	if !snap.Online || !snap.Registered {
		t.Fatalf("silent 状态查询异常: %+v", snap)
	}
	if _, errMsg, ok := inst.Control(context.Background(), ControlEvent{Type: "request-time"}); !ok || errMsg == "" {
		t.Fatalf("silent 模式应拒绝 request-time: ok=%v err=%q", ok, errMsg)
	}
	if f, ok, _ := mc.tryNext(350 * time.Millisecond); ok {
		t.Fatalf("silent 模式不应继续发送报文: %+v", f)
	}
}

func TestReconnectKeepsOrderAndRebootEndsIt(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	inst := startInstance(t, ln.Addr().String(), 1500, "reconnect", 5, 2)
	mc := acceptAndRegister(t, ln)
	mc.receiveCmd(t, 0xa8)
	mustControl(t, inst, ControlEvent{Type: "request-time"})
	mc.receiveCmd(t, 0xa8)
	mc.send(t, wireHex(t, "EE1BB70102030405060100123456789012340002020000000000000014"))
	if got := mc.receiveCmd(t, 0xb8); !bytes.Equal(got.Data, []byte{0, 1}) {
		t.Fatalf("B8 错误: %v", got.Data)
	}

	deadline := time.Now().Add(4 * time.Second)
	closed := false
	for time.Now().Before(deadline) {
		_, _, err := mc.tryNext(time.Until(deadline))
		if err != nil {
			closed = true
			break
		}
	}
	mc.conn.Close()
	if !closed {
		t.Fatal("预期 reconnect 场景主动关闭连接")
	}

	mc2 := acceptAndRegister(t, ln)
	activeHb := mc2.receiveCmd(t, 0xa4)
	if activeHb.Data[22] != 1 {
		t.Fatalf("重连后活动端口应仍处于充电状态: got %d", activeHb.Data[22])
	}
	mustControl(t, inst, ControlEvent{Type: "disconnect"})
	mc2.conn.Close()

	mc3 := acceptAndRegister(t, ln)
	defer mc3.conn.Close()
	rebootData := make([]byte, 10)
	rebootData[0] = 1
	mc3.send(t, dc589.Frame{Command: 0xa2, Session: [6]byte{1, 2, 3, 4, 5, 6}, Data: rebootData})

	var endBeforeClose *dc589.Frame
	for i := 0; i < 20; i++ {
		f, ok, err := mc3.tryNext(3 * time.Second)
		if err != nil {
			break
		}
		if !ok {
			t.Fatal("等待复位断开超时")
		}
		if f.Command == 0xa3 {
			t.Fatal("复位不应回发 A3")
		}
		if f.Command == 0xbb {
			cp := f
			endBeforeClose = &cp
		}
	}
	mc3.conn.Close()

	mc4 := acceptAndRegister(t, ln)
	defer mc4.conn.Close()
	end := mc4.receiveCmd(t, 0xbb)
	if end.Data[40] != 3 {
		t.Fatalf("复位结束原因码应为 3: got %d", end.Data[40])
	}
	if endBeforeClose != nil {
		b1, _ := dc589.Encode(end)
		b2, _ := dc589.Encode(*endBeforeClose)
		if !bytes.Equal(b1, b2) {
			t.Fatal("复位重连后应重发原 BB")
		}
	}
}

func TestStopReplaysIdenticalEndOnReconnectUntilAcknowledged(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	startInstance(t, ln.Addr().String(), 1500, "stop-on-command", 5, 1)
	mc := acceptAndRegister(t, ln)

	start := wireHex(t, "EE1BB70102030405060100123456789012340002020000000000000014")
	idle := mc.receiveCmd(t, 0xa4)
	if !bytes.Equal(idle.Data[22:], []byte{0, 0, 0}) {
		t.Fatalf("空闲 A4 不匹配: %v", idle.Data[22:])
	}
	mc.send(t, start)
	if !mc.receiveCmd(t, 0xb8).Equal(wireHex(t, "EE0AB80102030405060001B4")) {
		t.Fatal("B8 启动应答不匹配")
	}
	chHb := mc.receiveCmd(t, 0xa4)
	if !bytes.Equal(chHb.Data[22:26], []byte{1, 0, 1, 1}) || !bytes.Equal(chHb.Data[len(chHb.Data)-2:], []byte{0xdc, 0x05}) {
		t.Fatalf("充电心跳不匹配: %v", chHb.Data[22:])
	}

	retry := start
	retry.Session = [6]byte{6, 5, 4, 3, 2, 1}
	retry.Data = append([]byte(nil), start.Data...)
	retry.Data[11] = 9
	mc.send(t, retry)
	rep := mc.receiveCmd(t, 0xb8)
	if rep.Session != retry.Session || !bytes.Equal(rep.Data, []byte{0, 1}) {
		t.Fatalf("重复 B7 应保留原会话并成功应答: %+v", rep)
	}

	stop := wireHex(t, "EE09B901020304050601B6")
	mc.send(t, stop)
	if !mc.receiveCmd(t, 0xba).Equal(wireHex(t, "EE0ABA0102030405061001A6")) {
		t.Fatal("BA 停机应答不匹配")
	}
	end := mc.receiveCmd(t, 0xbb)
	if !bytes.Equal(end.Data[2:10], start.Data[1:9]) || end.Data[40] != 7 || end.Data[22] > 2 {
		t.Fatalf("BB 内容异常: reason=%d rem=%d", end.Data[40], end.Data[22])
	}
	mc.send(t, stop)
	if ba := mc.receiveCmd(t, 0xba); !bytes.Equal(ba.Data, []byte{1, 1}) {
		t.Fatalf("空闲端口 B9 应返回 1: %v", ba.Data)
	}
	mc.conn.Close()

	mc2 := acceptAndRegister(t, ln)
	defer mc2.conn.Close()
	end2 := mc2.receiveCmd(t, 0xbb)
	raw1, _ := dc589.Encode(end)
	raw2, _ := dc589.Encode(end2)
	if !bytes.Equal(raw1, raw2) {
		t.Fatal("重连未逐字节重发原 BB")
	}
	newOrder := start
	newOrder.Data = append([]byte(nil), start.Data...)
	newOrder.Data[8] = 0x35
	wrongAck := wireHex(t, "EE0ABC0000000000000001B7")
	wrongAck.Data[1] = 2
	mc2.send(t, wrongAck)
	mc2.send(t, newOrder)
	if !bytes.Equal(mc2.receiveCmd(t, 0xb8).Data, []byte{2, 1}) {
		t.Fatal("错误端口 BC 不应清除未确认 BB")
	}

	mc2.send(t, wireHex(t, "EE0ABC0000000000000001B7"))
	mc2.send(t, start)
	if !bytes.Equal(mc2.receiveCmd(t, 0xb8).Data, []byte{2, 1}) {
		t.Fatal("已完成订单应拒绝迟到 B7")
	}
	mc2.send(t, newOrder)
	if !bytes.Equal(mc2.receiveCmd(t, 0xb8).Data, []byte{0, 1}) {
		t.Fatal("新订单在 BC 确认后应允许启动")
	}
}

func TestRuntimeTuningAndFrameLogsWorkLiveWithoutDroppingTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	inst := startInstance(t, ln.Addr().String(), 2500, "stop-on-command", 5, 1)
	mc := acceptAndRegister(t, ln)
	defer mc.conn.Close()

	start := wireHex(t, "EE1BB70102030405060100123456789012340002020000000000000014")
	mc.send(t, start)
	if !bytes.Equal(mc.receiveCmd(t, 0xb8).Data, []byte{0, 1}) {
		t.Fatal("B8 启动失败")
	}
	chHb := mc.receiveCmd(t, 0xa4)
	if binary.LittleEndian.Uint16(chHb.Data[len(chHb.Data)-2:]) != 2500 {
		t.Fatalf("充电功率应为 2500: %v", chHb.Data)
	}

	next := inst.Options()
	next.Scenario = "by-energy"
	next.HeartbeatSeconds = 12
	next.PowerDeciwatts = 3200
	if err := inst.ApplyRuntimeUpdate(context.Background(), next, true); err != nil {
		t.Fatalf("热更新失败: %v", err)
	}
	hbAfter := mc.receiveCmd(t, 0xa4)
	if binary.LittleEndian.Uint16(hbAfter.Data[len(hbAfter.Data)-2:]) != 3200 {
		t.Fatalf("热更新全端口功率后心跳应携带 3200: %v", hbAfter.Data)
	}

	logsAll := inst.Logs(true)
	logsEventOnly := inst.Logs(false)
	if len(logsAll) <= len(logsEventOnly) {
		t.Fatalf("开启原始帧日志后数量应多于纯事件日志: all=%d event=%d", len(logsAll), len(logsEventOnly))
	}
}

func TestOnlineCardSentOnceAndConfigSurvivesReconnect(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	inst := startInstance(t, ln.Addr().String(), 2500, "stop-on-command", 5, 1)
	mc1 := acceptAndRegister(t, ln)
	const card = uint32(17564161)
	swipe := wireHex(t, "EE12B60000000000000201020C010A00000000A2")
	query := wireHex(t, "EE0DD00000000000000001020C01D3")
	denied := wireHex(t, "EE11BD0000000000000001020C0158000000FA")

	if _, errMsg, ok := inst.Control(context.Background(), ControlEvent{Type: "card", Port: 2, Card: 0}); !ok || errMsg == "" {
		t.Fatalf("0 号卡应返回错误: ok=%v err=%q", ok, errMsg)
	}
	mustControl(t, inst, ControlEvent{Type: "card", Port: 2, Card: card})
	if got := mc1.receiveUntil(t, func(cmd uint8) bool { return cmd == 0xb6 || cmd == 0xd0 }); !got.Equal(swipe) {
		t.Fatalf("B6 刷卡帧不匹配: %+v", got)
	}
	mustControl(t, inst, ControlEvent{Type: "card", Port: 2, Card: card})
	mustControl(t, inst, ControlEvent{Type: "balance", Card: card})
	if got := mc1.receiveUntil(t, func(cmd uint8) bool { return cmd == 0xb6 || cmd == 0xd0 }); !got.Equal(query) {
		t.Fatal("未移除卡前不应重发 B6，D0 应直接紧随")
	}
	mc1.send(t, denied)
	hbSetting := wireHex(t, "EE0BA60102030405063C000197")
	hbSetting.Session = [6]byte{6, 5, 4, 3, 2, 1}
	mc1.send(t, hbSetting)
	for {
		a7 := mc1.receiveCmd(t, 0xa7)
		if a7.Session == hbSetting.Session {
			break
		}
	}
	mustControl(t, inst, ControlEvent{Type: "disconnect"})
	mc1.conn.Close()

	mc2 := acceptAndRegister(t, ln)
	defer mc2.conn.Close()

	snap := mustControl(t, inst, ControlEvent{Type: "state"})
	cEntry := snap.Cards[card]
	if !cEntry.Denied || cEntry.BalanceTenths != 88 {
		t.Fatalf("重连后卡缓存丢失: %+v", cEntry)
	}

	readCfg := wireHex(t, "EE09C501020304050600CB")
	setCfg := wireHex(t, "EE29C301020304050600023C003C000F00E903D007B80BA00F8813646464646400320008079001D2045F1B")
	expectedCfg := wireHex(t, "EE29C601020304050600023C003C000F00E903D007B80BA00F8813646464646400320008079001D2045F1E")
	mc2.send(t, setCfg)
	if !bytes.Equal(mc2.receiveCmd(t, 0xc4).Data, []byte{0}) {
		t.Fatal("合法 C3 应返回 0")
	}
	mc2.send(t, readCfg)
	if got := mc2.receiveCmd(t, 0xc6); !got.Equal(expectedCfg) {
		t.Fatalf("C6 参数读回不匹配: got %+v", got.Data)
	}
}

func TestLocalStartReplaysOriginalReportUntilValidAck(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	inst := startInstance(t, ln.Addr().String(), 1500, "stop-on-command", 5, 1)
	mc1 := acceptAndRegister(t, ln)
	mc1.receiveCmd(t, 0xa8)
	input := ControlEvent{Type: "local-start", Port: 1, Consumer: 1, Card: 16909060}
	mustControl(t, inst, input)
	orig := mc1.receiveCmd(t, 0xb4)
	if !bytes.Equal(orig.Data[31:], []byte{10, 4, 3, 2, 1}) {
		t.Fatalf("B4 载荷不匹配: %v", orig.Data[31:])
	}
	if _, errMsg, ok := inst.Control(context.Background(), input); !ok || errMsg == "" {
		t.Fatalf("同端口忙碌时 local-start 应拒绝: ok=%v err=%q", ok, errMsg)
	}
	mustControl(t, inst, ControlEvent{Type: "disconnect"})
	mc1.conn.Close()

	mc2 := acceptAndRegister(t, ln)
	defer mc2.conn.Close()
	replayed := mc2.receiveCmd(t, 0xb4)
	if !replayed.Equal(orig) {
		t.Fatal("重连后未重放原始 B4")
	}
	wrong := wireHex(t, "EE0AB50000000000000001BE")
	wrong.Data[1] = 2
	mc2.send(t, wrong)
	mc2.send(t, wireHex(t, "EE09B901020304050601B6"))
	if ba := mc2.receiveCmd(t, 0xba); !bytes.Equal(ba.Data, []byte{0x10, 1}) {
		t.Fatalf("BA 错误: %v", ba.Data)
	}
	end := mc2.receiveCmd(t, 0xbb)
	if end.Data[29] != 1 {
		t.Fatalf("离线卡 BB consumer 应为 1: got %d", end.Data[29])
	}
	mc2.send(t, wireHex(t, "EE0AB50000000000000001BE"))
	mc2.send(t, wireHex(t, "EE0ABC0000000000000001B7"))
	mc2.send(t, wireHex(t, "EE09B201020304050601BD"))
	if b3 := mc2.receiveCmd(t, 0xb3); b3.Data[1] != 0 {
		t.Fatalf("停机确认后 B3 应返回空闲 0: got %d", b3.Data[1])
	}
	mustControl(t, inst, input)
}
