package dc589

import (
	"context"
	"strings"
	"testing"
)

func TestControlAcceptsPowerRemovePowerAndRuntimeTuning(t *testing.T) {
	ev, err := ParseControlEvent([]byte(`{"type":"power","port":1,"power_deciwatts":2500}`))
	if err != nil {
		t.Fatalf("合法 power 事件解析失败: %v", err)
	}
	if ev.Type != "power" || ev.Port != 1 || ev.PowerDeciwatts != 2500 {
		t.Fatalf("power 事件字段异常: %+v", ev)
	}

	ev2, err := ParseControlEvent([]byte(`{"type":"remove-power","remove_power_deciwatts":35}`))
	if err != nil || ev2.RemovePowerDeciwatts != 35 {
		t.Fatalf("remove-power 解析失败: ev=%+v err=%v", ev2, err)
	}

	ev3, err := ParseControlEvent([]byte(`{"type":"runtime-tuning","scenario":"by-time","heartbeat_seconds":20,"apply_power_to_ports":true}`))
	if err != nil || ev3.Scenario == nil || *ev3.Scenario != "by-time" || *ev3.HeartbeatSeconds != 20 || !ev3.ApplyPowerToPorts {
		t.Fatalf("runtime-tuning 解析失败: ev=%+v err=%v", ev3, err)
	}

	input := make(chan ControlRequest, 1)
	done := make(chan struct{})
	go func() {
		req := <-input
		snap := Snapshot{Online: true, DefaultPowerDeciwatts: req.Event.PowerDeciwatts}
		req.Reply <- ControlReply{Snapshot: &snap}
	}()
	snap, errMsg, ok := ExecuteControl(context.Background(), input, done, ev)
	if !ok || errMsg != "" || snap == nil || !snap.Online {
		t.Fatalf("ExecuteControl 失败: ok=%v err=%q snap=%+v", ok, errMsg, snap)
	}
}

func TestControlRejectsInvalidControlsBeforeEnqueuingEvent(t *testing.T) {
	for _, payload := range []string{
		`{"type":"unplug","port":1,"extra":4}`,
		`{"type":"power","port":1,"power_deciwatts":65536}`,
		`{"type":"remove-power","remove_power_deciwatts":65521}`,
		`{"type":"runtime-tuning","scenario":"unknown"}`,
		`{"type":"runtime-tuning","heartbeat_seconds":0}`,
		strings.Repeat(" ", 4097),
	} {
		if _, err := ParseControlEvent([]byte(payload)); err == nil {
			t.Fatalf("非法输入 %q 应返回错误", payload)
		}
	}
}
