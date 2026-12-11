package internalapi

import (
	"encoding/json"
	"testing"
	"time"

	"wattharbor/internal/domain/charging"
)

func TestSplitHeartbeatPortEvidence(t *testing.T) {
	start := time.Unix(1700000000, 0).UTC()
	for _, target := range []uint8{1, 11} {
		states := make([]byte, 20)
		states[0], states[10] = 1, 1
		var samples []evidenceSample
		project := func(sec int, meters ...evidenceMeter) (evidenceSample, bool) {
			t.Helper()
			raw, err := json.Marshal(storedHeartbeat{Type: "heartbeat", DeviceID: "board", ReceivedAt: start.Add(time.Duration(sec) * time.Second), PortStates: states, ChargingPorts: meters})
			if err != nil {
				t.Fatal(err)
			}
			sample, ok, err := parseEvidenceSample(string(raw), "board", target)
			if err != nil {
				t.Fatal(err)
			}
			return sample, ok
		}
		for sec := 0; sec <= 60; sec += 15 {
			for _, port := range []uint8{1, 11} {
				s, ok := project(sec, evidenceMeter{Port: port})
				if ok != (target == port) {
					t.Fatalf("端口 %d 分包 %d 投影错误", target, port)
				}
				if ok {
					samples = append(samples, s)
				}
			}
		}
		raw, err := json.Marshal(samples)
		if err != nil {
			t.Fatal(err)
		}
		var events []charging.Event
		if err := json.Unmarshal(raw, &events); err != nil {
			t.Fatal(err)
		}
		if len(events) != 5 || !charging.NoPower(events, "board", target, start.Add(time.Minute)) || charging.NoPower(events, "board", target, start.Add(91*time.Second)) {
			t.Fatal("双包心跳应只在新鲜的连续一分钟零功率时触发停机")
		}
		if charging.NoPower(append(events[:1:1], events[3:]...), "board", target, start.Add(time.Minute)) {
			t.Fatal("缺失目标端口读数超过 30 秒时必须重新计时")
		}
		if _, ok := project(75); ok {
			t.Fatal("空的另一分包不能刷新计量")
		}
		if s, ok := project(75, evidenceMeter{Port: target, PowerDeciWatts: 4}); !ok || s.ChargingPorts[0].PowerDeciWatts != 4 {
			t.Fatal("非零功率必须保留")
		}
		states[target-1] = 0
		if s, ok := project(90); !ok || len(s.ChargingPorts) != 0 {
			t.Fatal("非充电状态必须中断连续计量")
		}
	}
}
