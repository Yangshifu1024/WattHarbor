package dc589

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"wattharbor/internal/protocol/dc589"
)

func TestControlAcceptsPowerAndReturnsDeviceState(t *testing.T) {
	input := make(chan ControlRequest, 1)
	go func() {
		req := <-input
		if req.Event.Type != "power" || req.Event.Port != 1 || req.Event.PowerDeciwatts != 2500 {
			req.Reply <- ControlResult{ErrMsg: "事件解析错误"}
			return
		}
		req.Reply <- ControlResult{
			Snapshot: &Snapshot{
				Online:           true,
				VoltageV:         220,
				TemperatureC:     25,
				TemperatureGuard: 80,
				Cards:            map[uint32]CardStatus{},
				Config:           dc589.DefaultConfigTable(),
				Ports: map[uint8]PortView{
					1: {Connected: true, PowerDeciwatts: 2500},
				},
				Charging:         []ChargeView{},
				HeartbeatSeconds: 60,
			},
		}
	}()

	req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewBufferString(`{"type":"power","port":1,"power_deciwatts":2500}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	ControlHandler(input).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200: got %d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	state := body["state"].(map[string]any)
	if state["online"] != true {
		t.Fatalf("online 应为 true: %v", state)
	}
	ports := state["ports"].(map[string]any)
	p1 := ports["1"].(map[string]any)
	if p1["power_deciwatts"].(float64) != 2500 || p1["connected"] != true {
		t.Fatalf("端口视图不匹配: %v", p1)
	}
}

func TestControlRejectsInvalidControlsBeforeEnqueuingEvent(t *testing.T) {
	input := make(chan ControlRequest, 1)
	if _, err := BindControl("0.0.0.0:0"); err == nil {
		t.Fatal("应拒绝非环回地址")
	}

	handler := ControlHandler(input)
	for _, payload := range []string{
		`{"type":"unplug","port":1,"extra":4}`,
		`{"type":"power","port":1,"power_deciwatts":65536}`,
		strings.Repeat(" ", 4097),
	} {
		req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(payload))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("非法输入 %q 期望 400: got %d", payload, rec.Code)
		}
	}
	select {
	case req := <-input:
		t.Fatalf("非法控制不应入队: %+v", req.Event)
	default:
	}
}
