package dc589

import (
	"testing"

	"wattharbor/internal/protocol/dc589"
)

func TestSmokeAndHighTemperatureShareStatusByte(t *testing.T) {
	cases := []struct {
		name      string
		sensors   Sensors
		wantBits  uint8
		wantFault uint8
	}{
		{
			name:      "高温与烟感同时置位",
			sensors:   Sensors{VoltageV: 220, TemperatureC: 80, Smoke: true, TemperatureGuard: 80},
			wantBits:  dc589.TelemetryHighTemperature | dc589.TelemetrySmoke,
			wantFault: 0xaa,
		},
		{
			name:      "仅高温",
			sensors:   Sensors{VoltageV: 220, TemperatureC: 80, Smoke: false, TemperatureGuard: 80},
			wantBits:  dc589.TelemetryHighTemperature,
			wantFault: 0xaa,
		},
		{
			name:      "仅烟感",
			sensors:   Sensors{VoltageV: 220, TemperatureC: 79, Smoke: true, TemperatureGuard: 80},
			wantBits:  dc589.TelemetrySmoke,
			wantFault: 0,
		},
		{
			name:      "关闭高温保护后仍保留烟感位",
			sensors:   Sensors{VoltageV: 220, TemperatureC: 200, Smoke: true, TemperatureGuard: 0xff},
			wantBits:  dc589.TelemetrySmoke,
			wantFault: 0,
		},
		{
			name:      "正常无故障",
			sensors:   Sensors{VoltageV: 220, TemperatureC: 25, Smoke: false, TemperatureGuard: 80},
			wantBits:  0,
			wantFault: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.sensors.Telemetry().Status; got != tc.wantBits {
				t.Fatalf("状态位掩码不匹配: got %02x want %02x", got, tc.wantBits)
			}
			if got := tc.sensors.TemperatureFaultCode(); got != tc.wantFault {
				t.Fatalf("高温故障码不匹配: got %02x want %02x", got, tc.wantFault)
			}
		})
	}
}
