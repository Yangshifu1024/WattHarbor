package charging

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"wattharbor/internal/platform/serviceclient"
)

func TestCalculationNumberAndCashRefund(t *testing.T) {
	if got := CalculationNumber("C20240229120100板_1-01", 10); got != "B20240229120100板_1-01" {
		t.Fatalf("闰年订单计算编号转换异常: %s", got)
	}
	for _, invalid := range []string{"C20230229120100板_1-01", "C20240229120100板_1-00", "CH2026", "1234567890"} {
		if got := CalculationNumber(invalid, 9007199254740995); got != "FEE00009007199254740995" {
			t.Fatalf("历史订单计算编号回退异常 (%s): %s", invalid, got)
		}
	}

	if due, err := CashDueCents(1000, 200); err != nil || due != 800 {
		t.Fatalf("CashDueCents(1000,200) = (%d,%v)", due, err)
	}
	if due, err := CashDueCents(100, 200); err != nil || due != 0 {
		t.Fatalf("CashDueCents(100,200) = (%d,%v)", due, err)
	}
	if ref, err := CashRefundCents(800, 0, 600, 200); err != nil || ref != 400 {
		t.Fatalf("CashRefundCents(800,0,600,200) = (%d,%v)", ref, err)
	}
	if ref, err := CashRefundCents(800, 100, 600, 200); err != nil || ref != 300 {
		t.Fatalf("CashRefundCents(800,100,600,200) = (%d,%v)", ref, err)
	}
	if _, err := CashRefundCents(800, 0, 1000, 0); err == nil {
		t.Fatal("应付超过实付时必须返回冲突")
	}
}

func TestBillingRefundMeta(t *testing.T) {
	no, reason := billingRefundMeta(3, true)
	if no != "CARD-R00000000000000000003" || reason != "刷卡累计付款未使用部分退款" {
		t.Fatalf("刷卡退款元信息异常: no=%q reason=%q", no, reason)
	}
	no, reason = billingRefundMeta(3, false)
	if no != "FEE-R00000000000000000003" || reason != "实际计费后的预付差额" {
		t.Fatalf("扫码退款元信息异常: no=%q reason=%q", no, reason)
	}
}

func TestNoPowerSixtySecondsFreshWindow(t *testing.T) {
	base := time.Unix(1_792_000_000, 0).UTC()
	at := func(sec int64) time.Time { return base.Add(time.Duration(sec) * time.Second) }
	read := func(sec int64, power *uint32) Event {
		ev := Event{
			Type:       "heartbeat",
			ReceivedAt: at(sec),
			DeviceID:   "fixture",
		}
		if power != nil {
			ev.ChargingPorts = []Reading{{Port: 1, PowerDeciWatts: *power}}
		}
		return ev
	}
	u0 := uint32(0)
	u1 := uint32(1)

	baseline := []Event{read(0, &u0), read(30, &u0), read(60, &u0)}
	if !NoPower(baseline, "fixture", 1, at(90)) {
		t.Fatal("60s 连续零功率在 30s 新鲜窗口内应触发自动停机")
	}
	if NoPower(baseline, "fixture", 1, at(91)) {
		t.Fatal("超过 30s 新鲜窗口不应触发")
	}
	if NoPower(baseline, "fixture", 2, at(60)) || NoPower(baseline, "other", 1, at(60)) || NoPower(baseline, "fixture", 1, at(59)) {
		t.Fatal("不同端口/设备或未满 60s 不应触发")
	}
	for _, p := range []*uint32{nil, &u1} {
		samples := []Event{read(0, &u0), read(30, p), read(60, &u0)}
		if NoPower(samples, "fixture", 1, at(60)) {
			t.Fatal("中间缺失读数或存在功率后不应触发")
		}
	}
	reordered := []Event{read(0, &u0), read(30, &u0), read(5, &u0), read(60, &u0)}
	if NoPower(reordered, "fixture", 1, at(60)) {
		t.Fatal("心跳时间戳回退应清空累计窗口")
	}
}

func TestMeasurementsAndReadLiveBatchSplitRecovery(t *testing.T) {
	now := time.Now().UTC().Add(-time.Second)
	start := now.Add(-10 * time.Minute)
	endEv := Event{
		Type:           "end",
		DeviceID:       "board",
		Port:           1,
		StartedAt:      start,
		EndedAt:        now,
		EnergyWh:       200,
		ChargedSeconds: 600,
	}
	m, ok := NewMeasurementsForEnd(start, &endEv)
	if !ok {
		t.Fatal("合法结束帧应成功构建 Measurements")
	}
	if !m.Push(&Event{
		Type:       "heartbeat",
		DeviceID:   "board",
		ReceivedAt: start.Add(5 * time.Minute),
		ChargingPorts: []Reading{{
			Port: 1, ChargedSeconds: 300, ChargedMWh: 100_000, PowerDeciWatts: 1200,
		}},
	}) {
		t.Fatal("合法中间心跳应通过 Push")
	}
	segs, ok := m.Finish()
	if !ok || len(segs) != 2 || segs[0].EnergyWh != 100 || segs[1].EnergyWh != 100 {
		t.Fatalf("实测分段划分异常: ok=%v segs=%+v", ok, segs)
	}

	// 验证 ReadLiveBatch 对包含窗口外(400)/正常订单的批次自动二分拆分隔离。
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Requests []EvidenceTarget `json:"requests"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		var pages []EvidencePage
		for _, target := range req.Requests {
			if now.Sub(target.StartedAt) > 7*24*time.Hour || strings.HasPrefix(target.DeviceID, "bad") {
				http.Error(w, "bad target", http.StatusBadRequest)
				return
			}
			pages = append(pages, EvidencePage{
				DeviceID: target.DeviceID,
				PortNo:   target.PortNo,
				Complete: true,
				Samples: []Event{{
					Type:       "heartbeat",
					DeviceID:   target.DeviceID,
					ReceivedAt: now,
					ChargingPorts: []Reading{{
						Port: target.PortNo, ChargedSeconds: 600, ChargedMWh: 500_000, PowerDeciWatts: 5000,
					}},
				}},
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "message": "ok",
			"data": map[string]any{"evidence": pages},
		})
	}))
	defer gwSrv.Close()

	gwCli, err := serviceclient.New(gwSrv.URL, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("serviceclient 初始化失败: %v", err)
	}
	res := ReadLiveBatch(context.Background(), nil, gwCli, []TargetOrder{
		{ID: 1, DeviceID: "bad-dev", PortNo: 1, StartedAt: start},
		{ID: 2, DeviceID: "good-dev", PortNo: 2, StartedAt: start},
	})
	if len(res) != 2 || res[0].View != nil || res[1].View == nil || res[1].View.KWh != 0.5 {
		t.Fatalf("ReadLiveBatch 二分隔离结果异常: %+v", res)
	}
}

func TestFrozenBillingSourcePrecision(t *testing.T) {
	a := json.RawMessage(`{"meter":[{"user_id":18446744073709551615,"power":1.0}]}`)
	b := json.RawMessage(`{"meter":[{"power":1e0,"user_id":18446744073709551615}]}`)
	if !equalJSONValues(a, b) || equalJSONValues(a, json.RawMessage(strings.Replace(string(b), "615", "614", 1))) ||
		equalJSONValues(a, append(b, 'x')) {
		t.Fatal("冻结凭证必须精确比较用户编号，并兼容等价字段顺序和数值表示")
	}
}
