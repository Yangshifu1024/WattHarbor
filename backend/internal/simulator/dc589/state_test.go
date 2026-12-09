package dc589

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wattharbor/internal/protocol/dc589"
)

//go:embed testdata/go_dc589_snapshot.json
var goSnapshotFixture []byte

func TestImportsGoCheckpointWithNoEnergyAddedForDowntime(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "go.json")
	target := filepath.Join(dir, "state.json")
	if err := os.WriteFile(source, goSnapshotFixture, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := OpenStateFile(target)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	saved, err := file.Load(source)
	if err != nil || saved == nil {
		t.Fatalf("加载 Go 快照失败: saved=%v err=%v", saved, err)
	}
	charging := NewCharging(2, 1500, ScenarioByEnergy)
	wall := saved.SavedAt.Add(time.Minute)
	now := time.Now()
	id, health, cards, settings, err := saved.Restore("5348240514082652", charging, now, wall)
	if err != nil {
		t.Fatal(err)
	}
	if id.SoftwareID != "DC589SW2" || id.SoftwareVersion != 108 || charging.Ports[1].Connected {
		t.Fatalf("恢复身份或端口状态不匹配: id=%+v port2=%+v", id, charging.Ports[1])
	}

	_, telemetry := charging.Telemetry(now)
	if telemetry[0].ChargedSeconds != 120 || telemetry[0].ChargedWh != 2 || telemetry[0].RemainingWh != 5 || telemetry[0].PowerDeciwatts != 2500 {
		t.Fatalf("停机后首帧遥测错误: %+v", telemetry[0])
	}
	_, later := charging.Telemetry(now.Add(8 * time.Second))
	if later[0].ChargedWh != 3 {
		t.Fatalf("续跑 8 秒电量应升至 3 Wh: got %d", later[0].ChargedWh)
	}
	pendingRaw, err := dc589.Encode(charging.Pending[2].Frame)
	if err != nil {
		t.Fatal(err)
	}
	gotHex := strings.ToUpper(hex.EncodeToString(pendingRaw))
	wantHex := "EE34BB000000000000010200000000000000022611282128002611282129000000000001000002000002000000000000000702DC0552"
	if gotHex != wantHex {
		t.Fatalf("待确认 BB 字节不一致:\n got: %s\nwant: %s", gotHex, wantHex)
	}

	snap, err := CaptureBoard(id, charging, &health, &cards, settings, now, wall)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Save(snap); err != nil {
		t.Fatal(err)
	}
	srcAfter, _ := os.ReadFile(source)
	if !bytes.Equal(srcAfter, goSnapshotFixture) {
		t.Fatal("Go 源文件应保持只读不变")
	}
	loadedAgain, err := file.Load(filepath.Join(dir, "missing.json"))
	if err != nil || loadedAgain == nil {
		t.Fatalf("已有目标文件时应优先读取目标检查点: err=%v", err)
	}
}

func TestImportsGoSensorStateCardCacheAndPendingFaults(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "go.json")
	var legacy map[string]any
	if err := json.Unmarshal(goSnapshotFixture, &legacy); err != nil {
		t.Fatal(err)
	}
	legacy["smoke"] = true
	legacy["temperature_c"] = 80
	legacy["voltage_v"] = 231
	cfg := legacy["config"].(map[string]any)
	cfg["TemperatureGuard"] = 95
	cfg["CardAmountCents"] = 150
	ports := legacy["ports"].(map[string]any)
	p1 := ports["1"].(map[string]any)
	p1["fault"] = 3
	p1["present_card"] = 17564161
	legacy["cards"] = map[string]any{
		"17564161": map[string]any{"valid": true, "balance_tenths": 88, "denied": true},
	}
	pend := legacy["pending_reports"].([]any)
	pend = append(pend, map[string]any{
		"Command": 192,
		"Session": []int{0, 0, 0, 0, 0, 0},
		"Data":    base64.StdEncoding.EncodeToString([]byte{1, 3, 130, 231, 0}),
	})
	legacy["pending_reports"] = pend
	raw, _ := json.Marshal(legacy)
	os.WriteFile(source, raw, 0o600)

	saved, err := ImportGoSnapshot(source)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	charging := NewCharging(2, 1500, ScenarioByEnergy)
	_, health, cards, _, err := saved.Restore("5348240514082652", charging, now, saved.SavedAt)
	if err != nil {
		t.Fatal(err)
	}
	if !health.Sensors.Smoke || health.Sensors.TemperatureGuard != 95 || health.Sensors.Telemetry().Status != 2 {
		t.Fatalf("传感器状态恢复错误: %+v", health.Sensors)
	}
	if charging.Ports[0].Fault != 3 || charging.Ports[0].PresentCard != 17564161 || cards.DebitTenths != 15 {
		t.Fatalf("端口故障/贴卡/扣费恢复错误: port=%+v debit=%d", charging.Ports[0], cards.DebitTenths)
	}
	if _, m := charging.Telemetry(now); m[0].PowerDeciwatts != 0 {
		t.Fatalf("故障端口有效功率应为 0: got %d", m[0].PowerDeciwatts)
	}
	encodedFault, err := dc589.Encode(health.Faults.Queues[1].Frames[0])
	if err != nil {
		t.Fatal(err)
	}
	wantFault := []byte{0xee, 0x0d, 0xc0, 0, 0, 0, 0, 0, 0, 1, 3, 130, 231, 0, 0xaa}
	if !bytes.Equal(encodedFault, wantFault) {
		t.Fatalf("C0 待确认故障帧不一致: got %x want %x", encodedFault, wantFault)
	}
}

func TestImportedGoRawParametersKeepPrecisionAndRemovalPower(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "go.json")
	var legacy map[string]any
	json.Unmarshal(goSnapshotFixture, &legacy)
	b := dc589.DefaultParameters().Bytes()
	b[1] = 2
	binary.LittleEndian.PutUint16(b[8:10], 1001)
	binary.LittleEndian.PutUint16(b[30:32], 1234)
	b[32] = 95
	legacy["raw_config"] = base64.StdEncoding.EncodeToString(b[:])
	legacy["remove_power_deciwatts"] = 125
	raw, _ := json.Marshal(legacy)
	os.WriteFile(source, raw, 0o600)

	saved, err := ImportGoSnapshot(source)
	if err != nil {
		t.Fatal(err)
	}
	charging := NewCharging(2, 1500, ScenarioByEnergy)
	_, health, _, settings, err := saved.Restore("5348240514082652", charging, time.Now(), saved.SavedAt)
	if err != nil {
		t.Fatal(err)
	}
	gotBytes := settings.Parameters.Bytes()
	if !bytes.Equal(gotBytes[:], b[:]) || settings.RemovePowerDeciwatts != 125 || health.Sensors.TemperatureGuard != 95 {
		t.Fatalf("raw_config 或移除功率恢复错误: remove=%d guard=%d", settings.RemovePowerDeciwatts, health.Sensors.TemperatureGuard)
	}
}

func TestRestoredOrderKeepsBandAndDoesNotDetectRemovalDuringDowntime(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "go.json")
	os.WriteFile(source, goSnapshotFixture, 0o600)
	saved, err := ImportGoSnapshot(source)
	if err != nil {
		t.Fatal(err)
	}
	wall := saved.SavedAt
	now := time.Now()
	charging := NewCharging(2, 1500, ScenarioStopOnCommand)
	id, health, cards, settings, err := saved.Restore("5348240514082652", charging, now, wall)
	if err != nil {
		t.Fatal(err)
	}
	tbl := settings.Parameters.Table()
	tbl.RemoveSeconds = 5
	params, _ := dc589.ParametersFromTable(tbl)
	settings.Parameters = params
	charging.Configure(settings, now)
	charging.UpdatePort(1, now, func(p *PortView) { p.Connected = false })

	captured, err := CaptureBoard(id, charging, &health, &cards, settings, now.Add(2*time.Second), wall.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	reboot := now.Add(62 * time.Second)
	restored := NewCharging(2, 1500, ScenarioStopOnCommand)
	if _, _, _, _, err := captured.Restore("5348240514082652", restored, reboot, wall.Add(62*time.Second)); err != nil {
		t.Fatal(err)
	}
	if restored.Active[1].Band != 2 {
		t.Fatalf("恢复后应保持档位 2: got %d", restored.Active[1].Band)
	}
	if bands, _ := restored.UpdateBands(reboot); len(bands) != 0 {
		t.Fatalf("恢复后同档位不应重复报 C2: len=%d", len(bands))
	}
	if done, _ := restored.CompleteDue(reboot.Add(2 * time.Second)); done {
		t.Fatal("停机期间不应计入移除窗口")
	}
	if done, _ := restored.CompleteDue(reboot.Add(3 * time.Second)); !done {
		t.Fatal("补足剩余 3 秒后应结束")
	}
	if !bytes.Equal(restored.Pending[1].Frame.Data[40:42], []byte{1, 2}) {
		t.Fatalf("BB 结束原因与档位不匹配: %v", restored.Pending[1].Frame.Data[40:42])
	}
}

func TestImportsGoLocalOrderAndUnacknowledgedB4(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "go.json")
	var snap map[string]any
	json.Unmarshal(goSnapshotFixture, &snap)
	chList := snap["charging"].([]any)
	c0 := chList[0].(map[string]any)
	c0["Consumer"] = 1
	c0["Order"] = []int{0, 0, 0, 0, 0, 0, 0, 0}
	b4Data := make([]byte, 36)
	b4Data[0], b4Data[1], b4Data[23] = 1, 1, 1
	pend := snap["pending_reports"].([]any)
	pend = append(pend, map[string]any{
		"Command": dc589.CmdLocalStart,
		"Session": []int{0, 0, 0, 0, 0, 0},
		"Data":    base64.StdEncoding.EncodeToString(b4Data),
	})
	snap["pending_reports"] = pend
	raw, _ := json.Marshal(snap)
	os.WriteFile(source, raw, 0o600)

	saved, err := ImportGoSnapshot(source)
	if err != nil {
		t.Fatal(err)
	}
	charging := NewCharging(2, 1500, ScenarioStopOnCommand)
	if _, _, _, _, err := saved.Restore("5348240514082652", charging, time.Now(), saved.SavedAt); err != nil {
		t.Fatal(err)
	}
	if charging.Active[1].Authorization.Consumer != 1 || !bytes.Equal(charging.PendingStart[1].Frame.Data, b4Data) {
		t.Fatal("Go 本地订单或待确认 B4 导入失败")
	}
}

func TestRejectsOverlappingWritesAndStateFromAnotherBoard(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "go.json")
	target := filepath.Join(dir, "state.json")
	os.WriteFile(source, goSnapshotFixture, 0o600)

	file, err := OpenStateFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStateFile(target); err == nil {
		t.Fatal("同一状态文件应拒绝并发锁")
	}
	saved, err := file.Load(source)
	if err != nil {
		t.Fatal(err)
	}
	charging := NewCharging(2, 1500, ScenarioByEnergy)
	if _, _, _, _, err := saved.Restore("5348240514082653", charging, time.Now(), saved.SavedAt); err == nil {
		t.Fatal("不同板号应拒绝恢复")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("导入失败不应写出状态文件")
	}
	if len(charging.Active) != 0 {
		t.Fatal("恢复失败不应污染活动订单")
	}
	file.Close()
	reopened, err := OpenStateFile(target)
	if err != nil {
		t.Fatalf("释放锁后应能重新打开: %v", err)
	}
	reopened.Close()
}
