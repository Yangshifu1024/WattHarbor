package store

import (
	"testing"

	"wattharbor/internal/protocol/dc589"
)

func TestDeviceEventKeysPreservePublishedReceiptVectors(t *testing.T) {
	frame := dc589.Frame{Command: 0xb8, Session: [6]byte{1, 2}, Data: []byte{1, 4}}
	for _, tc := range []struct {
		kind EventKind
		name string
		want string
	}{
		{EventStart, "start_result", "9da9d6307bb5c1810c24a0d31b75bf436456a08d20e9d2318699ce1181117f22"},
		{EventStop, "stop_result", "00834ffd17e48c7661ee30bfede84d59fda483bf52c7147d0c1cafcecd974701"},
		{EventEnd, "charge_end", "610269f034b042f0cdfc096c49a77959cc735af9d735998a6f514e357329daf3"},
	} {
		ev := Event{Kind: tc.kind}
		for _, at := range []string{"2026-12-10T00:00:00Z", "2026-12-10T00:00:01Z"} {
			if got := deviceEventKey("D83", tc.name, frame, ev, at); got != tc.want {
				t.Fatalf("%s 应保持已发布幂等键，得到 %s", tc.name, got)
			}
		}
	}
}

func TestConfigurationAndClockFramesKeepDistinctEvents(t *testing.T) {
	frame := dc589.Frame{Command: dc589.CmdHeartbeatSettingReply, Session: [6]byte{1}, Data: []byte{0}}
	got := deviceEventKey("D83", "config_result", frame, Event{Kind: EventConfiguration}, "先收到")
	frame.Command = 0xc4
	if got == deviceEventKey("D83", "config_result", frame, Event{Kind: EventConfiguration}, "先收到") {
		t.Fatal("A7 与 C4 应分别记录")
	}
	frame.Session = [6]byte{}
	for name, kind := range map[string]EventKind{"config_result": EventConfiguration, "time_sync": EventClock} {
		if deviceEventKey("D83", name, frame, Event{Kind: kind}, "先收到") ==
			deviceEventKey("D83", name, frame, Event{Kind: kind}, "后收到") {
			t.Fatalf("%s 零会话的独立上报不能丢失", name)
		}
	}
}
