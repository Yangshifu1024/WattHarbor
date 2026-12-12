package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"wattharbor/internal/gateway/store"
	"wattharbor/internal/protocol/dc589"
)

func openConfigTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	stmts := []string{
		`CREATE TABLE device_config_state (
			device_id TEXT PRIMARY KEY,
			protocol_adapter TEXT NOT NULL DEFAULT 'dc589',
			desired_version INTEGER NOT NULL DEFAULT 0,
			desired_config_json TEXT NULL,
			source_template_id INTEGER NULL,
			source_template_name TEXT NULL,
			reported_local_json TEXT NULL,
			reported_remove_power_deciwatts INTEGER NULL,
			reported_at DATETIME NULL,
			sync_status TEXT NOT NULL DEFAULT 'unconfigured',
			local_sync_status TEXT NOT NULL DEFAULT 'unconfigured',
			remove_power_sync_status TEXT NOT NULL DEFAULT 'unconfigured',
			heartbeat_sync_status TEXT NOT NULL DEFAULT 'unconfigured',
			synced_version INTEGER NOT NULL DEFAULT 0,
			last_error_code INTEGER NULL,
			last_error_msg TEXT NULL,
			last_synced_at DATETIME NULL,
			updated_by INTEGER NULL,
			created_at DATETIME NULL,
			updated_at DATETIME NULL
		)`,
		`CREATE TABLE device_port (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			device_id TEXT NOT NULL,
			port_no INTEGER NOT NULL,
			status TEXT NOT NULL DEFAULT 'idle',
			deleted_at DATETIME NULL
		)`,
		`CREATE TABLE charge_command (
			command_id TEXT PRIMARY KEY,
			device_id TEXT NOT NULL,
			status TEXT NOT NULL
		)`,
		`CREATE TABLE charge_order (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			device_id TEXT NOT NULL,
			business_status TEXT NOT NULL,
			deleted_at DATETIME NULL
		)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("建表失败 %s: %v", s, err)
		}
	}
	return db
}

func seedDesiredState(t *testing.T, db *sql.DB, board string, version uint64, desired store.DesiredDeviceConfig, syncStatus string) {
	t.Helper()
	raw, err := json.Marshal(desired)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT OR REPLACE INTO device_config_state
		(device_id, protocol_adapter, desired_version, desired_config_json,
		 sync_status, local_sync_status, remove_power_sync_status, heartbeat_sync_status, synced_version)
		VALUES (?, 'dc589', ?, ?, ?, ?, ?, ?, 0)`,
		board, version, string(raw), syncStatus, syncStatus, syncStatus, syncStatus)
	if err != nil {
		t.Fatal(err)
	}
}

func TestReadAndSyncDeviceConfigWithRegistry(t *testing.T) {
	db := openConfigTestDB(t)
	reg := NewRegistry()
	board := "5348240514082652"
	ctx, writes := reg.Attach(t.Context(), board, [6]byte{1, 2, 3, 4, 5, 6})
	defer reg.Detach(board, [6]byte{1, 2, 3, 4, 5, 6})

	desired := store.DesiredDeviceConfig{
		Local:                    dc589.DefaultLocalConfigSpec(),
		RemovePowerDeciWatts:     150,
		IdleHeartbeatSeconds:     90,
		ChargingHeartbeatSeconds: 20,
	}
	desired.Local.Volume = 6
	desired.Local.Password = 9999
	seedDesiredState(t, db, board, 1, desired, store.ConfigSyncPending)

	// 模拟设备协程响应 C3/E0/A6/C5/E0。
	done := make(chan struct{})
	go func() {
		defer close(done)
		currentParams := dc589.DefaultParameters()
		currentRemove := uint16(0)
		for {
			select {
			case <-ctx.Done():
				return
			case tx := <-writes:
				tx.Done <- nil
				switch tx.Frame.Command {
				case dc589.CmdSetConfig:
					p, err := dc589.DecodeParameters(tx.Frame.Data)
					var code uint8
					if err != nil {
						code = 1
					} else {
						currentParams = p
					}
					reg.DeliverReply(board, dc589.ConfigAck(tx.Frame.Session, code))
				case dc589.CmdReadConfig:
					rep, _ := dc589.ConfigReport(tx.Frame, currentParams)
					reg.DeliverReply(board, rep)
				case dc589.CmdPowerControl:
					rep, changed, _ := dc589.PowerControlReply(tx.Frame, currentRemove)
					if changed != nil {
						currentRemove = *changed
					}
					reg.DeliverReply(board, rep)
				case dc589.CmdHeartbeatSetting:
					hb, _ := dc589.ParseHeartbeatSetting(tx.Frame)
					reg.DeliverReply(board, dc589.HeartbeatSettingReply(tx.Frame.Session, hb))
				}
			}
		}
	}()

	syncRes, err := SyncDeviceConfig(context.Background(), db, reg, board, false)
	if err != nil {
		t.Fatalf("SyncDeviceConfig 失败: %v", err)
	}
	if syncRes.SyncStatus != store.ConfigSyncSynced || syncRes.SyncedVersion != 1 {
		t.Fatalf("期望 synced version=1，实际 %+v", syncRes)
	}
	idle, chg := reg.HeartbeatPeriods(board)
	if idle != 90 || chg != 20 {
		t.Fatalf("期望心跳周期 90/20，实际 %d/%d", idle, chg)
	}

	readRes, err := ReadDeviceConfig(context.Background(), db, reg, board)
	if err != nil {
		t.Fatalf("ReadDeviceConfig 失败: %v", err)
	}
	if readRes.Local != desired.Local || readRes.RemovePowerDeciWatts != 150 {
		t.Fatalf("读取实机快照不一致: got %+v", readRes)
	}

	state, ok, err := store.ReadDeviceConfigState(context.Background(), db, board)
	if err != nil || !ok || state.ReportedLocal == nil || *state.ReportedLocal != desired.Local || state.ReportedRemovePowerDeciwatts == nil || *state.ReportedRemovePowerDeciwatts != 150 {
		t.Fatalf("DB 快照持久化异常: ok=%v state=%+v err=%v", ok, state, err)
	}
	reg.Detach(board, [6]byte{1, 2, 3, 4, 5, 6})
	<-done
}

func TestSyncRejectedStaysFailedWithoutAutoRetryAndRemoteControlChargingGuard(t *testing.T) {
	db := openConfigTestDB(t)
	reg := NewRegistry()
	board := "5348240514082653"
	ctx, writes := reg.Attach(t.Context(), board, [6]byte{2, 2, 2, 2, 2, 2})
	defer reg.Detach(board, [6]byte{2, 2, 2, 2, 2, 2})

	desired := store.DesiredDeviceConfig{
		Local:                    dc589.DefaultLocalConfigSpec(),
		RemovePowerDeciWatts:     80,
		IdleHeartbeatSeconds:     60,
		ChargingHeartbeatSeconds: 15,
	}
	seedDesiredState(t, db, board, 2, desired, store.ConfigSyncPending)

	c3Count := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case tx := <-writes:
				tx.Done <- nil
				switch tx.Frame.Command {
				case dc589.CmdSetConfig:
					c3Count++
					// 模拟设备硬件明确拒绝（错误码 7）
					reg.DeliverReply(board, dc589.ConfigAck(tx.Frame.Session, 7))
				case dc589.CmdPowerControl:
					rep, _, _ := dc589.PowerControlReply(tx.Frame, 80)
					reg.DeliverReply(board, rep)
				case dc589.CmdHeartbeatSetting:
					hb, _ := dc589.ParseHeartbeatSetting(tx.Frame)
					reg.DeliverReply(board, dc589.HeartbeatSettingReply(tx.Frame.Session, hb))
				case dc589.CmdRemoteControl:
					// 模拟设备收到 A2 后直接复位断连（不返回 A3）
					time.AfterFunc(30*time.Millisecond, func() {
						reg.Detach(board, [6]byte{2, 2, 2, 2, 2, 2})
					})
				}
			}
		}
	}()

	res, err := SyncDeviceConfig(context.Background(), db, reg, board, false)
	if err != nil {
		t.Fatalf("SyncDeviceConfig 异常: %v", err)
	}
	if res.SyncStatus != store.ConfigSyncFailed || res.LocalSyncStatus != store.ConfigSyncFailed || res.LastErrorCode == nil || *res.LastErrorCode != 7 {
		t.Fatalf("期望 local failed code=7，实际 %+v", res)
	}

	// 再次自动补发（forceLocal=false）时，处于 failed 的 C3 不应死循环重发。
	if _, err := SyncDeviceConfig(context.Background(), db, reg, board, false); err != nil {
		t.Fatal(err)
	}
	if c3Count != 1 {
		t.Fatalf("failed 状态自动触发不应重发 C3，实际发送次数=%d", c3Count)
	}

	// 在充拦截：会话态在充或 DB 存在在充端口时严格拒绝 A2。
	reg.SetCharging(board, true)
	_, rcErr := SendRemoteControl(context.Background(), db, reg, board, dc589.RemoteControlCommand{Action: dc589.RemoteControlReset})
	if !errors.Is(rcErr, ErrDeviceCharging) {
		t.Fatalf("会话在充应返回 ErrDeviceCharging，实际 %v", rcErr)
	}
	reg.SetCharging(board, false)

	if _, err := db.Exec(`INSERT INTO device_port (device_id, port_no, status) VALUES (?, 1, 'charging')`, board); err != nil {
		t.Fatal(err)
	}
	_, rcErr = SendRemoteControl(context.Background(), db, reg, board, dc589.RemoteControlCommand{Action: dc589.RemoteControlReset})
	if !errors.Is(rcErr, ErrDeviceCharging) {
		t.Fatalf("DB 在充端口应返回 ErrDeviceCharging，实际 %v", rcErr)
	}
	if _, err := db.Exec(`UPDATE device_port SET status = 'idle' WHERE device_id = ?`, board); err != nil {
		t.Fatal(err)
	}

	// 端口全部空闲后下发 A2 复位：模拟设备收到后立即断连（不回 A3），应判定为成功送达。
	rcReply, rcErr := SendRemoteControl(context.Background(), db, reg, board, dc589.RemoteControlCommand{Action: dc589.RemoteControlReset})
	if rcErr != nil || !rcReply.Accepted {
		t.Fatalf("空闲 A2 复位应成功送达，实际 reply=%+v err=%v", rcReply, rcErr)
	}
	<-done
}
