package session

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"wattharbor/internal/gateway/eventout"
	"wattharbor/internal/gateway/store"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/protocol/dc589"
)

func openConfigTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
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
			current_order_id TEXT NULL,
			deleted_at DATETIME NULL
		)`,
		`CREATE TABLE charge_command (
			command_id TEXT PRIMARY KEY,
			device_id TEXT NOT NULL,
			status TEXT NOT NULL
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
	if readRes.Local != desired.Local || readRes.RemovePowerDeciWatts == nil || *readRes.RemovePowerDeciWatts != 150 {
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

	// 历史已完成订单保留的终态 charge_command.status='acked' 且端口空闲时，不应阻塞 A2。
	if _, err := db.Exec(`INSERT INTO device_port (device_id, port_no, status, current_order_id) VALUES (?, 1, 'idle', NULL)`, board); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO charge_command (command_id, device_id, status) VALUES ('cmd-acked-history', ?, 'acked')`, board); err != nil {
		t.Fatal(err)
	}

	// 会话态在充、DB 在途命令或 DB 端口占用时严格拒绝 A2。
	reg.SetCharging(board, true)
	_, rcErr := SendRemoteControl(context.Background(), db, reg, board, dc589.RemoteControlCommand{Action: dc589.RemoteControlReset})
	if !errors.Is(rcErr, ErrDeviceCharging) {
		t.Fatalf("会话在充应返回 ErrDeviceCharging，实际 %v", rcErr)
	}
	reg.SetCharging(board, false)

	if _, err := db.Exec(`INSERT INTO charge_command (command_id, device_id, status) VALUES ('cmd-sent-inflight', ?, 'sent')`, board); err != nil {
		t.Fatal(err)
	}
	_, rcErr = SendRemoteControl(context.Background(), db, reg, board, dc589.RemoteControlCommand{Action: dc589.RemoteControlReset})
	if !errors.Is(rcErr, ErrDeviceCharging) {
		t.Fatalf("在途 charge_command 应返回 ErrDeviceCharging，实际 %v", rcErr)
	}
	if _, err := db.Exec(`DELETE FROM charge_command WHERE command_id = 'cmd-sent-inflight'`); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(`UPDATE device_port SET status = 'idle', current_order_id = 'ORD-ACTIVE-1' WHERE device_id = ?`, board); err != nil {
		t.Fatal(err)
	}
	_, rcErr = SendRemoteControl(context.Background(), db, reg, board, dc589.RemoteControlCommand{Action: dc589.RemoteControlReset})
	if !errors.Is(rcErr, ErrDeviceCharging) {
		t.Fatalf("DB current_order_id 占用应返回 ErrDeviceCharging，实际 %v", rcErr)
	}
	if _, err := db.Exec(`UPDATE device_port SET status = 'idle', current_order_id = NULL WHERE device_id = ?`, board); err != nil {
		t.Fatal(err)
	}

	// 仅存在历史 acked 记录且端口全部空闲后下发 A2 复位：模拟设备收到后立即断连（不回 A3），应判定为成功送达。
	rcReply, rcErr := SendRemoteControl(context.Background(), db, reg, board, dc589.RemoteControlCommand{Action: dc589.RemoteControlReset})
	if rcErr != nil || !rcReply.Accepted {
		t.Fatalf("仅存在历史 acked 命令时空闲 A2 复位应成功送达，实际 reply=%+v err=%v", rcReply, rcErr)
	}
	<-done
}

func TestPartialFailurePreservesLastErrorAndReadToleratesE0Timeout(t *testing.T) {
	db := openConfigTestDB(t)
	reg := NewRegistry()
	board := "5348240514082654"
	ctx, writes := reg.Attach(t.Context(), board, [6]byte{3, 3, 3, 3, 3, 3})
	defer reg.Detach(board, [6]byte{3, 3, 3, 3, 3, 3})

	desired := store.DesiredDeviceConfig{
		Local:                    dc589.DefaultLocalConfigSpec(),
		RemovePowerDeciWatts:     120,
		IdleHeartbeatSeconds:     60,
		ChargingHeartbeatSeconds: 15,
	}
	raw, err := json.Marshal(desired)
	if err != nil {
		t.Fatal(err)
	}
	const prevErrMsg = "C3 参数表被设备拒绝：分档功率设置错误"
	if _, err := db.Exec(`INSERT INTO device_config_state
		(device_id, protocol_adapter, desired_version, desired_config_json,
		 sync_status, local_sync_status, remove_power_sync_status, heartbeat_sync_status,
		 synced_version, last_error_code, last_error_msg)
		VALUES (?, 'dc589', 3, ?, 'failed', 'failed', 'pending', 'synced', 0, 7, ?)`,
		board, string(raw), prevErrMsg); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		currentParams := dc589.DefaultParameters()
		for {
			select {
			case <-ctx.Done():
				return
			case tx := <-writes:
				tx.Done <- nil
				switch tx.Frame.Command {
				case dc589.CmdPowerControl:
					// 模拟 E0 设置成功，而读取 E0 查询超时（模拟旧固件不回复查询或拒绝查询）。
					if len(tx.Frame.Data) == 6 && tx.Frame.Data[0] == 1 {
						rep, _, _ := dc589.PowerControlReply(tx.Frame, 120)
						reg.DeliverReply(board, rep)
					}
				case dc589.CmdReadConfig:
					rep, _ := dc589.ConfigReport(tx.Frame, currentParams)
					reg.DeliverReply(board, rep)
				}
			}
		}
	}()

	// 1. 补发 pending 的 E0 成功后，整体仍因 local=failed 保持 failed，且不可覆盖清空既有错误码 7 与说明。
	syncRes, err := SyncDeviceConfig(context.Background(), db, reg, board, false)
	if err != nil {
		t.Fatalf("SyncDeviceConfig 失败: %v", err)
	}
	if syncRes.SyncStatus != store.ConfigSyncFailed || syncRes.RemovePowerSyncStatus != store.ConfigSyncSynced ||
		syncRes.LastErrorCode == nil || *syncRes.LastErrorCode != 7 ||
		syncRes.LastErrorMsg == nil || *syncRes.LastErrorMsg != prevErrMsg {
		t.Fatalf("部分子项补发成功后应保留既有诊断信息: got %+v", syncRes)
	}
	state, ok, err := store.ReadDeviceConfigState(context.Background(), db, board)
	if err != nil || !ok || state.LastErrorCode == nil || *state.LastErrorCode != 7 || state.LastErrorMsg == nil || *state.LastErrorMsg != prevErrMsg {
		t.Fatalf("DB 中既有诊断信息被意外清空: ok=%v state=%+v err=%v", ok, state, err)
	}

	// 2. ReadDeviceConfig 在 C5->C6 成功、E0 超时时仍应返回并持久化 C6 本地参数快照，且 RemovePowerDeciWatts 为 nil。
	readRes, err := ReadDeviceConfig(context.Background(), db, reg, board)
	if err != nil {
		t.Fatalf("E0 超时时 ReadDeviceConfig 应容错返回 C6 快照，实际 err=%v", err)
	}
	if readRes.RemovePowerDeciWatts != nil {
		t.Fatalf("E0 超时时 RemovePowerDeciWatts 应为 nil，实际 %v", *readRes.RemovePowerDeciWatts)
	}
	afterRead, _, err := store.ReadDeviceConfigState(context.Background(), db, board)
	if err != nil || afterRead.ReportedLocal == nil {
		t.Fatalf("E0 超时后仍应保存 C6 本地参数快照: state=%+v err=%v", afterRead, err)
	}

	reg.Detach(board, [6]byte{3, 3, 3, 3, 3, 3})
	<-done
}

func TestRegistrySendFailsFastOnDisconnect(t *testing.T) {
	reg := NewRegistry()
	board := "5348240514082655"
	sid := [6]byte{4, 4, 4, 4, 4, 4}
	_, _ = reg.Attach(t.Context(), board, sid)

	go func() {
		time.Sleep(25 * time.Millisecond)
		reg.Detach(board, sid)
	}()

	start := time.Now()
	err := reg.Send(context.Background(), board, dc589.ReadConfigFrame(sid))
	elapsed := time.Since(start)
	if !errors.Is(err, ErrDeviceOffline) {
		t.Fatalf("连接断开后 Registry.Send 应返回 ErrDeviceOffline，实际 %v", err)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("连接断开后 Registry.Send 不应等待 sendDeadline，耗时 %v", elapsed)
	}
}

type emittedWireFrame struct {
	frame dc589.Frame
	at    time.Time
}

type recordingSessionConn struct {
	mu      sync.Mutex
	emitted []emittedWireFrame
	onFrame func(dc589.Frame)
}

func (*recordingSessionConn) RemoteAddr() string { return "127.0.0.1:45678" }
func (*recordingSessionConn) Close() error       { return nil }
func (c *recordingSessionConn) AsyncWrite(_ context.Context, data []byte) error {
	buf := bytes.NewBuffer(data)
	for {
		f, ok, err := dc589.DecodeNextFrame(buf)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		c.mu.Lock()
		c.emitted = append(c.emitted, emittedWireFrame{frame: f, at: time.Now()})
		cb := c.onFrame
		c.mu.Unlock()
		if cb != nil {
			cb(f)
		}
	}
}

func TestExchangeLoopAutoSyncOnConnect(t *testing.T) {
	db := openConfigTestDB(t)
	reg := NewRegistry()
	board := "5348240514082656"
	desired := store.DesiredDeviceConfig{
		Local:                    dc589.DefaultLocalConfigSpec(),
		RemovePowerDeciWatts:     160,
		IdleHeartbeatSeconds:     45,
		ChargingHeartbeatSeconds: 12,
	}
	desired.Local.Volume = 5
	seedDesiredState(t, db, board, 1, desired, store.ConfigSyncPending)

	incoming := make(chan []byte, 16)
	conn := &recordingSessionConn{
		onFrame: func(f dc589.Frame) {
			switch f.Command {
			case dc589.CmdSetConfig:
				reg.DeliverReply(board, dc589.ConfigAck(f.Session, 0))
			case dc589.CmdPowerControl:
				rep, _, _ := dc589.PowerControlReply(f, 160)
				reg.DeliverReply(board, rep)
			case dc589.CmdHeartbeatSetting:
				hb, _ := dc589.ParseHeartbeatSetting(f)
				reg.DeliverReply(board, dc589.HeartbeatSettingReply(f.Session, hb))
			}
		},
	}

	parentCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sessID := [6]byte{5, 5, 5, 5, 5, 5}
	sessCtx, writes := reg.Attach(parentCtx, board, sessID)
	audit := store.SessionAudit{ID: sessID, Remote: conn.RemoteAddr(), Started: time.Now().UTC(), LastActive: time.Now().UTC()}

	loopDone := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		loopDone <- exchangeLoop(parentCtx, sessCtx, conn, &buf, incoming, writes, Runtime{
			DB:       db,
			Registry: reg,
		}, board, &audit, false)
	}()

	deadline := time.Now().Add(4 * time.Second)
	synced := false
	for time.Now().Before(deadline) {
		st, ok, err := store.ReadDeviceConfigState(context.Background(), db, board)
		if err == nil && ok && st.SyncStatus == store.ConfigSyncSynced {
			synced = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !synced {
		t.Fatal("exchangeLoop 上线自动补发未在预期时间内完成 synced")
	}

	cancel()
	<-loopDone
	reg.Detach(board, sessID)
	reg.CloseAndWaitTasks()

	conn.mu.Lock()
	emitted := append([]emittedWireFrame(nil), conn.emitted...)
	conn.mu.Unlock()

	if len(emitted) < 4 {
		t.Fatalf("期望至少发出 A1/C3/E0/A6 共 4 帧，实际 %d", len(emitted))
	}
	if emitted[0].frame.Command != 0xa1 {
		t.Fatalf("首帧应为 A1 注册应答，实际 0x%02x", emitted[0].frame.Command)
	}
	a6Count := 0
	for i := 1; i < len(emitted); i++ {
		gap := emitted[i].at.Sub(emitted[i-1].at)
		if gap < 15*time.Millisecond {
			t.Fatalf("帧 %d (0x%02x) 与前一帧间隔 %v 小于协议要求的 15ms", i, emitted[i].frame.Command, gap)
		}
		if emitted[i].frame.Command == dc589.CmdHeartbeatSetting {
			a6Count++
			hb, err := dc589.ParseHeartbeatSetting(emitted[i].frame)
			if err != nil || hb.Seconds != 45 || !hb.PortStatus {
				t.Fatalf("A6 心跳周期或端口状态开关异常: %+v err=%v", hb, err)
			}
		}
	}
	if a6Count != 1 {
		t.Fatalf("HeartbeatSyncStatus=pending 时上线应只下发 1 次 A6，实际 %d 次", a6Count)
	}
}

func TestExchangeLoopConfigRequest0xC7MySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过 0xC7 真库自动补发端到端测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sqlDB, err := mysql.Connect(ctx, dsn, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlDB.Close() }()

	board := "99" + strings.ReplaceAll(uuid.NewString(), "-", "")[:14]
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = sqlDB.ExecContext(cleanCtx, `DELETE FROM gateway_event_outbox WHERE event_id IN (SELECT event_key FROM device_event WHERE device_id = ?)`, board)
		_, _ = sqlDB.ExecContext(cleanCtx, `DELETE FROM device_event WHERE device_id = ?`, board)
		_, _ = sqlDB.ExecContext(cleanCtx, `DELETE FROM device_config_state WHERE device_id = ?`, board)
	})

	desired := store.DesiredDeviceConfig{
		Local:                    dc589.DefaultLocalConfigSpec(),
		RemovePowerDeciWatts:     100,
		IdleHeartbeatSeconds:     60,
		ChargingHeartbeatSeconds: 15,
	}
	desiredRaw, err := json.Marshal(desired)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.ExecContext(ctx, `INSERT INTO device_config_state
		(device_id, protocol_adapter, desired_version, desired_config_json,
		 sync_status, local_sync_status, remove_power_sync_status, heartbeat_sync_status, synced_version)
		VALUES (?, 'dc589', 1, ?, 'synced', 'synced', 'synced', 'synced', 1)`,
		board, string(desiredRaw)); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()
	incoming := make(chan []byte, 16)
	c3Sent := make(chan struct{}, 4)
	conn := &recordingSessionConn{
		onFrame: func(f dc589.Frame) {
			if f.Command == dc589.CmdSetConfig {
				raw, _ := dc589.Encode(dc589.ConfigAck(f.Session, 0))
				incoming <- raw
				select {
				case c3Sent <- struct{}{}:
				default:
				}
			} else if f.Command == dc589.CmdHeartbeatSetting {
				hb, _ := dc589.ParseHeartbeatSetting(f)
				raw, _ := dc589.Encode(dc589.HeartbeatSettingReply(f.Session, hb))
				incoming <- raw
			}
		},
	}

	loopCtx, loopCancel := context.WithCancel(ctx)
	defer loopCancel()
	sessID := [6]byte{6, 6, 6, 6, 6, 6}
	sessCtx, writes := reg.Attach(loopCtx, board, sessID)
	audit := store.SessionAudit{ID: sessID, Remote: conn.RemoteAddr(), Started: time.Now().UTC(), LastActive: time.Now().UTC()}

	loopDone := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		loopDone <- exchangeLoop(loopCtx, sessCtx, conn, &buf, incoming, writes, Runtime{
			DB:       sqlDB,
			Outbox:   eventout.TableGateway,
			Registry: reg,
		}, board, &audit, false)
	}()

	// 注入设备主动发送的 0xC7 请求平台参数表上行报文。
	c7Raw, err := dc589.Encode(dc589.ConfigRequest())
	if err != nil {
		t.Fatal(err)
	}
	incoming <- c7Raw

	select {
	case <-c3Sent:
	case <-time.After(5 * time.Second):
		t.Fatal("收到 0xC7 后未在预期时间内强制补发 0xC3")
	}

	loopCancel()
	<-loopDone
	reg.Detach(board, sessID)
	reg.CloseAndWaitTasks()

	var evCount int
	if err := sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM device_event WHERE device_id = ? AND event_type = 'config_result'`, board).Scan(&evCount); err != nil {
		t.Fatal(err)
	}
	if evCount == 0 {
		t.Fatal("0xC7 上行与 C4 回执应持久化至 device_event")
	}
}
