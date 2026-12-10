package dc589

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"wattharbor/internal/protocol/dc589"
)

func testStartCommandFrame(mode uint8, quantity uint16) dc589.Frame {
	data := make([]byte, 19)
	data[0] = 1
	data[8] = 1
	data[9] = mode
	data[10] = 2
	binary.LittleEndian.PutUint16(data[11:13], quantity)
	return dc589.Frame{
		Command: dc589.CmdStartCharge,
		Session: [6]byte{1, 1, 1, 1, 1, 1},
		Data:    data,
	}
}

func TestQuotaUnitsAndNaturalStopAtFirstCompleteSecond(t *testing.T) {
	cases := []struct {
		name        string
		scenario    Scenario
		mode        uint8
		endDelay    time.Duration
		endDuration []byte
		chargedWh   uint8
		reason      uint8
	}{
		{"按时间自然结束", ScenarioByTime, 0, 60 * time.Second, []byte{1, 0, 0}, 2, 0},
		{"按电量自然结束", ScenarioByEnergy, 1, 24 * time.Second, []byte{0, 0, 24}, 1, 10},
	}

	at := time.Unix(1795874400, 0).UTC()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			charging := NewCharging(2, 1500, tc.scenario)
			now := time.Now()
			if _, changed := charging.Start(testStartCommandFrame(tc.mode, 1), now, at); !changed {
				t.Fatal("预期启动成功")
			}
			done, err := charging.CompleteDue(now.Add(tc.endDelay - time.Second))
			if err != nil || done {
				t.Fatalf("未到整秒不应结束: done=%v err=%v", done, err)
			}
			done, err = charging.CompleteDue(now.Add(tc.endDelay + 6*time.Second))
			if err != nil || !done {
				t.Fatalf("到期后应结束: done=%v err=%v", done, err)
			}
			end := charging.Pending[1].Frame.Data
			if !bytes.Equal(end[26:29], tc.endDuration) {
				t.Fatalf("结束时长不匹配: got %v want %v", end[26:29], tc.endDuration)
			}
			if !bytes.Equal(end[32:34], []byte{tc.chargedWh, 0}) {
				t.Fatalf("已充电量不匹配: got %v want %v", end[32:34], []byte{tc.chargedWh, 0})
			}
			if end[40] != tc.reason {
				t.Fatalf("结束原因码不匹配: got %d want %d", end[40], tc.reason)
			}
		})
	}
}

func TestIntegratesEachPowerIntervalAndPausesEnergyWhileUnplugged(t *testing.T) {
	charging := NewCharging(2, 1500, ScenarioByEnergy)
	at := time.Unix(1795874400, 0).UTC()
	start := time.Now()
	after := func(sec int64) time.Time { return start.Add(time.Duration(sec) * time.Second) }

	if _, changed := charging.Start(testStartCommandFrame(1, 2), start, at); !changed {
		t.Fatal("预期启动成功")
	}
	if _, err := charging.UpdatePort(1, after(12), func(p *PortReply) { p.PowerDeciwatts = 3000 }); err != nil {
		t.Fatal(err)
	}
	if _, meters := charging.Telemetry(after(13)); meters[0].ChargedWh != 0 {
		t.Fatalf("13 秒时电量应仍不足 1 Wh: got %d", meters[0].ChargedWh)
	}
	if _, err := charging.UpdatePort(1, after(18), func(p *PortReply) { p.Connected = false }); err != nil {
		t.Fatal(err)
	}
	states, meters := charging.Telemetry(after(48))
	if !bytes.Equal(states, []uint8{1, 0}) || meters[0].PowerDeciwatts != 0 || meters[0].ChargedWh != 1 {
		t.Fatalf("拔出期间遥测异常: states=%v meter=%+v", states, meters[0])
	}
	if done, err := charging.CompleteDue(after(48)); err != nil || done {
		t.Fatalf("拔出期间不应完成电量目标: done=%v err=%v", done, err)
	}
	if _, err := charging.UpdatePort(1, after(48), func(p *PortReply) { p.Connected = true }); err != nil {
		t.Fatal(err)
	}
	if _, m := charging.Telemetry(after(49)); m[0].PowerDeciwatts != 3000 {
		t.Fatalf("重插后功率应恢复 3000: got %d", m[0].PowerDeciwatts)
	}
	if done, _ := charging.CompleteDue(after(59)); done {
		t.Fatal("59 秒时不应结束")
	}
	if done, err := charging.CompleteDue(after(60)); err != nil || !done {
		t.Fatalf("60 秒时应结束: done=%v err=%v", done, err)
	}
	end := charging.Pending[1].Frame.Data
	if !bytes.Equal(end[26:29], []byte{1, 0, 0}) || !bytes.Equal(end[32:34], []byte{2, 0}) {
		t.Fatalf("BB 计量不匹配: duration=%v wh=%v", end[26:29], end[32:34])
	}
}

func TestRetainsSubsecondEnergyWhenPowerChanges(t *testing.T) {
	charging := NewCharging(1, 1500, ScenarioStopOnCommand)
	at := time.Unix(1795874400, 0).UTC()
	start := time.Now()
	if _, changed := charging.Start(testStartCommandFrame(0, 1), start, at); !changed {
		t.Fatal("预期启动成功")
	}
	if _, err := charging.UpdatePort(1, start.Add(500*time.Millisecond), func(p *PortReply) {
		p.PowerDeciwatts = 3000
	}); err != nil {
		t.Fatal(err)
	}
	snap := charging.Snapshot(true, 15*time.Second, start.Add(time.Second), DefaultSensors(), &Cards{}, DefaultSettings())
	if snap.Charging[0].Energy != 2250 {
		t.Fatalf("亚秒级功率切换积分错误: got %d want 2250", snap.Charging[0].Energy)
	}
}

func TestBandIncreaseScalesRemainingTimeAndEnergyOnlyOnce(t *testing.T) {
	at := time.Unix(1795874400, 0).UTC()
	now := time.Now()
	table := dc589.DefaultConfigTable()
	table.TierRatioPercent = [5]uint8{100, 90, 80, 70, 60}
	params, err := dc589.ParametersFromTable(table)
	if err != nil {
		t.Fatal(err)
	}
	settings := Settings{Parameters: params}
	after := func(s int64) time.Time { return now.Add(time.Duration(s) * time.Second) }

	tc := NewCharging(1, 1500, ScenarioByTime)
	if _, err := tc.Configure(settings, now); err != nil {
		t.Fatal(err)
	}
	tc.Start(testStartCommandFrame(0, 100), now, at)
	reports, err := tc.UpdateBands(after(60))
	if err != nil || len(reports) != 1 || !bytes.Equal(reports[0].Data, []byte{1, 1, 99, 0, 89, 0, 2, 0xdc, 5}) {
		t.Fatalf("首次升档报文错误: reports=%+v err=%v", reports, err)
	}
	tc.UpdatePort(1, after(60), func(p *PortReply) { p.PowerDeciwatts = 2500 })
	reports, err = tc.UpdateBands(after(60))
	if err != nil || len(reports) != 1 || !bytes.Equal(reports[0].Data, []byte{1, 2, 89, 0, 79, 0, 3, 0xc4, 9}) {
		t.Fatalf("二次升档报文错误: reports=%+v err=%v", reports, err)
	}
	tc.UpdatePort(1, after(61), func(p *PortReply) { p.PowerDeciwatts = 900 })
	reports, _ = tc.UpdateBands(after(62))
	if len(reports) != 0 || tc.Active[1].Band != 3 {
		t.Fatalf("功率回落不应降档: reports=%d band=%d", len(reports), tc.Active[1].Band)
	}

	ec := NewCharging(1, 1500, ScenarioByEnergy)
	ec.Configure(settings, now)
	ec.Start(testStartCommandFrame(1, 2), now, at)
	reports, err = ec.UpdateBands(after(5))
	if err != nil || len(reports) != 1 {
		t.Fatalf("电量模式应升档: len=%d err=%v", len(reports), err)
	}
	if !ec.Active[1].Quota.IsEnergy || ec.Active[1].Quota.EnergyMwh != 1820 {
		t.Fatalf("电量模式升档额度异常: %+v", ec.Active[1].Quota)
	}
	if again, _ := ec.UpdateBands(after(6)); len(again) != 0 {
		t.Fatalf("同档位不应重复上报: len=%d", len(again))
	}
}

func TestEndReceiptRestoresRemainingMinutesBeforeDiscount(t *testing.T) {
	start := time.Now().UTC()
	charging := NewCharging(1, 1500, ScenarioByTime)
	charging.Start(testStartCommandFrame(0, 100), start, start)
	active := charging.Active[1]
	if active == nil {
		t.Fatal("模拟订单未启动")
	}
	// 折扣后的授权共 50 分钟，已充 20 分钟，BB 应回报基准剩余 60 分钟。
	active.Band = 2
	active.Quota.Duration = 50 * time.Minute
	charging.Rules.tierRatios[0], charging.Rules.tierRatios[1] = 100, 50
	if err := charging.finish(1, 20*time.Minute, 3); err != nil {
		t.Fatal(err)
	}
	frame := charging.Pending[1].Frame
	if frame.Command != dc589.CmdChargeEnded || binary.LittleEndian.Uint16(frame.Data[22:24]) != 60 {
		t.Fatalf("BB 应还原剩余 60 分钟: %x", frame.Data)
	}
}

func TestRemovalWindowResetsAfterReplugAndSkipsLongModes(t *testing.T) {
	at := time.Unix(1795874400, 0).UTC()
	now := time.Now()
	after := func(s int64) time.Time { return now.Add(time.Duration(s) * time.Second) }
	table := dc589.DefaultConfigTable()
	table.RemoveSeconds = 5
	params, err := dc589.ParametersFromTable(table)
	if err != nil {
		t.Fatal(err)
	}
	settings := Settings{Parameters: params, RemovePowerDeciwatts: 100}

	for _, mode := range []uint8{0, 4, 10, 11, 12} {
		ch := NewCharging(1, 1500, ScenarioStopOnCommand)
		ch.Configure(settings, now)
		ch.Start(testStartCommandFrame(mode, 5), now, at)
		ch.UpdatePort(1, after(1), func(p *PortReply) { p.Connected = false })
		if done, _ := ch.CompleteDue(after(5)); done {
			t.Fatalf("mode=%d 未满 5 秒不应结束", mode)
		}
		ch.UpdatePort(1, after(5), func(p *PortReply) { p.Connected = true })
		ch.UpdatePort(1, after(6), func(p *PortReply) { p.PowerDeciwatts = 100 })
		if done, _ := ch.CompleteDue(after(10)); done {
			t.Fatalf("mode=%d 重置后 10 秒不应结束", mode)
		}
		done, _ := ch.CompleteDue(after(11))
		if done != (mode < 10) {
			t.Fatalf("mode=%d 11 秒结束状态错误: got %v", mode, done)
		}
		if mode < 10 {
			if ch.Pending[1].Frame.Data[40] != 1 {
				t.Fatalf("mode=%d 结束原因应为 1: got %d", mode, ch.Pending[1].Frame.Data[40])
			}
		} else if bands, _ := ch.UpdateBands(after(12)); len(bands) != 0 {
			t.Fatalf("long mode %d 不应触发升档", mode)
		}
	}
}

func TestFloatingStopRequiresContinuousPositiveLowPower(t *testing.T) {
	at := time.Unix(1795874400, 0).UTC()
	now := time.Now()
	after := func(s int64) time.Time { return now.Add(time.Duration(s) * time.Second) }
	table := dc589.DefaultConfigTable()
	table.StopWhenFull = 1
	table.FloatDeciWatts = 50
	table.FloatSeconds = 120
	params, err := dc589.ParametersFromTable(table)
	if err != nil {
		t.Fatal(err)
	}
	ch := NewCharging(1, 50, ScenarioStopOnCommand)
	ch.Configure(Settings{Parameters: params}, now)
	ch.Start(testStartCommandFrame(0, 5), now, at)
	ch.UpdatePort(1, after(100), func(p *PortReply) { p.PowerDeciwatts = 0 })
	ch.UpdatePort(1, after(101), func(p *PortReply) { p.PowerDeciwatts = 50 })
	if done, _ := ch.CompleteDue(after(220)); done {
		t.Fatal("浮充连续计时中断后 220 秒不应结束")
	}
	if done, err := ch.CompleteDue(after(221)); err != nil || !done {
		t.Fatalf("221 秒应因浮充结束: done=%v err=%v", done, err)
	}
	if ch.Pending[1].Frame.Data[40] != 2 {
		t.Fatalf("浮充原因码应为 2: got %d", ch.Pending[1].Frame.Data[40])
	}
}
