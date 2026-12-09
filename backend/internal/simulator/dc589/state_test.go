package dc589

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"wattharbor/internal/protocol/dc589"
)

func TestRestoredOrderKeepsBandAndDoesNotDetectRemovalDuringDowntime(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	file, err := OpenStateFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	missing, err := file.Load()
	if err != nil || missing != nil {
		t.Fatalf("状态文件不存在时 Load() 应返回 nil，实际: saved=%v err=%v", missing, err)
	}

	now := time.Now()
	wall := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	charging := NewCharging(2, 1500, ScenarioStopOnCommand)
	tbl := dc589.DefaultConfigTable()
	tbl.RemoveSeconds = 5
	params, err := dc589.ParametersFromTable(tbl)
	if err != nil {
		t.Fatal(err)
	}
	settings := Settings{
		Parameters:           params,
		RemovePowerDeciwatts: DefaultSettings().RemovePowerDeciwatts,
	}
	charging.Configure(settings, now)

	order := [8]uint8{0x20, 0x26, 0x11, 0x28, 0x00, 0x00, 0x00, 0x01}
	startFrame, err := dc589.StartFrame([6]byte{1, 2, 3, 4, 5, 6}, dc589.StartCommand{
		Port:     1,
		Order:    order,
		Mode:     0,
		Consumer: 2,
		Quantity: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, started := charging.Start(startFrame, now, wall); !started {
		t.Fatal("B7 远程启动订单失败")
	}
	if bands, err := charging.UpdateBands(now.Add(time.Second)); err != nil || len(bands) != 1 || charging.Active[1].Band != 2 {
		t.Fatalf("应升至功率档位 2 并生成一条 C2: err=%v bands=%d band=%d", err, len(bands), charging.Active[1].Band)
	}

	charging.UpdatePort(1, now.Add(time.Second), func(p *PortReply) { p.Connected = false })
	id := Identity{
		BoardID:         "5348240514082652",
		HardwareVersion: "SH10HP01",
		SoftwareID:      "DC589SW1",
		SoftwareVersion: 107,
		ModuleID:        "1234567812345678",
		SIM:             "89860000000000000001",
		Signal:          4,
	}
	health := DefaultHealth()
	cards := DefaultCards()

	captured, err := CaptureBoard(id, charging, &health, &cards, settings, now.Add(3*time.Second), wall.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Save(captured); err != nil {
		t.Fatal(err)
	}
	loaded, err := file.Load()
	if err != nil || loaded == nil {
		t.Fatalf("读取检查点失败: saved=%v err=%v", loaded, err)
	}

	reboot := now.Add(63 * time.Second)
	restored := NewCharging(2, 1500, ScenarioStopOnCommand)
	if _, _, _, _, err := loaded.Restore("5348240514082652", restored, reboot, wall.Add(63*time.Second)); err != nil {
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

func TestRejectsOverlappingWritesAndStateFromAnotherBoard(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")

	file, err := OpenStateFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStateFile(target); err == nil {
		t.Fatal("同一状态文件应拒绝并发锁")
	}

	now := time.Now()
	wall := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	charging := NewCharging(2, 1500, ScenarioByEnergy)
	id := Identity{BoardID: "5348240514082652"}
	health := DefaultHealth()
	cards := DefaultCards()
	settings := DefaultSettings()

	snap, err := CaptureBoard(id, charging, &health, &cards, settings, now, wall)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Save(snap); err != nil {
		t.Fatal(err)
	}
	saved, err := file.Load()
	if err != nil || saved == nil {
		t.Fatalf("读取已保存状态失败: saved=%v err=%v", saved, err)
	}

	other := NewCharging(2, 1500, ScenarioByEnergy)
	if _, _, _, _, err := saved.Restore("5348240514082653", other, now, wall); err == nil {
		t.Fatal("不同板号应拒绝恢复")
	}
	if len(other.Active) != 0 {
		t.Fatal("恢复失败不应污染活动订单")
	}
	file.Close()

	reopened, err := OpenStateFile(target)
	if err != nil {
		t.Fatalf("释放锁后应能重新打开: %v", err)
	}
	defer reopened.Close()
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("预期状态文件存在: %v", err)
	}
}
