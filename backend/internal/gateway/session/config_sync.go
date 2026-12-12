package session

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"wattharbor/internal/gateway/store"
	"wattharbor/internal/protocol/dc589"
)

const (
	configCommandTimeout    = 3 * time.Second
	remoteControlWaitWindow = 1500 * time.Millisecond
	interFrameInterval      = 20 * time.Millisecond
)

var (
	// ErrDeviceCharging 表示目标设备存在正在充电端口，禁止执行会断电重启的远程控制。
	ErrDeviceCharging = errors.New("设备存在正在充电的端口，禁止执行远程复位或升级")
	// ErrConfigNotFound 表示设备尚未保存期望参数配置。
	ErrConfigNotFound = errors.New("设备尚未保存期望参数配置")
)

// DeviceConfigReadReply 表示从在线实机实时读取 C5+E0 参数后的快照。
type DeviceConfigReadReply struct {
	DeviceID                 string                `json:"device_id"`
	Local                    dc589.LocalConfigSpec `json:"local"`
	RemovePowerDeciWatts     *uint16               `json:"remove_power_deciwatts,omitempty"`
	IdleHeartbeatSeconds     uint16                `json:"idle_heartbeat_seconds"`
	ChargingHeartbeatSeconds uint16                `json:"charging_heartbeat_seconds"`
	ReportedAt               time.Time             `json:"reported_at"`
}

// DeviceConfigSyncReply 表示向在线/离线设备执行一次期望参数下发的结果汇总。
type DeviceConfigSyncReply struct {
	DeviceID              string     `json:"device_id"`
	Online                bool       `json:"online"`
	DesiredVersion        uint64     `json:"desired_version"`
	SyncStatus            string     `json:"sync_status"`
	LocalSyncStatus       string     `json:"local_sync_status"`
	RemovePowerSyncStatus string     `json:"remove_power_sync_status"`
	HeartbeatSyncStatus   string     `json:"heartbeat_sync_status"`
	SyncedVersion         uint64     `json:"synced_version"`
	LastErrorCode         *uint8     `json:"last_error_code,omitempty"`
	LastErrorMsg          *string    `json:"last_error_msg,omitempty"`
	LastSyncedAt          *time.Time `json:"last_synced_at,omitempty"`
}

// RemoteControlReply 表示下发 A2 远程复位/升级指令的执行结果。
type RemoteControlReply struct {
	DeviceID  string `json:"device_id"`
	Action    uint8  `json:"action"`
	UpgradeID string `json:"upgrade_id,omitempty"`
	Accepted  bool   `json:"accepted"`
	Message   string `json:"message"`
}

func randomSessionID() ([6]byte, error) {
	var id [6]byte
	if _, err := rand.Read(id[:]); err != nil {
		return id, err
	}
	return id, nil
}

func waitFrameGap(ctx context.Context) error {
	t := time.NewTimer(interFrameInterval)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ReadDeviceConfig 向在线设备依次发送 C5（读取本地参数表）与 E0（查询移除检测功率），并持久化实机快照。
// 若 C6 读取成功但后续等待、取消或旧固件未响应/拒绝 E0，仍保存 C6 本地参数快照（移除检测功率置 nil）。
func ReadDeviceConfig(
	ctx context.Context,
	db *sql.DB,
	reg *Registry,
	board string,
) (DeviceConfigReadReply, error) {
	if !reg.Connected(board) {
		return DeviceConfigReadReply{}, ErrDeviceOffline
	}
	release := reg.Operation(board)
	defer release()
	if !reg.Connected(board) {
		return DeviceConfigReadReply{}, ErrDeviceOffline
	}

	s1, err := randomSessionID()
	if err != nil {
		return DeviceConfigReadReply{}, err
	}
	c6Frame, err := reg.SendAndWait(ctx, board, dc589.ReadConfigFrame(s1), dc589.CmdConfigReport, configCommandTimeout)
	if err != nil {
		return DeviceConfigReadReply{}, err
	}
	params, err := dc589.ParseConfigReport(c6Frame)
	if err != nil {
		return DeviceConfigReadReply{}, err
	}
	localSpec := params.LocalSpec()
	savePartial := func() {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = store.SaveReportedConfig(saveCtx, db, board, &localSpec, nil, time.Now().UTC().Truncate(time.Millisecond))
	}

	if err := waitFrameGap(ctx); err != nil {
		savePartial()
		return DeviceConfigReadReply{}, err
	}

	s2, err := randomSessionID()
	if err != nil {
		savePartial()
		return DeviceConfigReadReply{}, err
	}
	var removePower *uint16
	e1Frame, e1Err := reg.SendAndWait(ctx, board, dc589.QueryRemovePowerFrame(s2), dc589.CmdPowerControlReply, configCommandTimeout)
	switch {
	case e1Err == nil:
		rpReply, rerr := dc589.ParseRemovePowerReply(e1Frame)
		if rerr != nil {
			savePartial()
			return DeviceConfigReadReply{}, rerr
		}
		if !rpReply.Failed {
			v := rpReply.ValueDeciWatts
			removePower = &v
		}
	case errors.Is(e1Err, ErrWaitReplyTimeout):
		// 旧固件可能不支持 0xE0/0xE1；保留已读到的 C6 本地参数快照，移除检测功率置空返回。
	default:
		savePartial()
		return DeviceConfigReadReply{}, e1Err
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := store.SaveReportedConfig(ctx, db, board, &localSpec, removePower, now); err != nil {
		return DeviceConfigReadReply{}, err
	}
	idlePeriod, chargingPeriod := reg.HeartbeatPeriods(board)
	return DeviceConfigReadReply{
		DeviceID:                 board,
		Local:                    localSpec,
		RemovePowerDeciWatts:     removePower,
		IdleHeartbeatSeconds:     idlePeriod,
		ChargingHeartbeatSeconds: chargingPeriod,
		ReportedAt:               now,
	}, nil
}

// SyncDeviceConfig 读取设备期望配置并向在线设备按子项下发（forceLocal 为 true 时响应 0xC7 强制重发本地参数）。
// 设备离线时不报错，保留 pending 以便后续上线或 C7 自动补发；明确协议拒绝标记 failed 且后续上线不死循环重发。
// 中途因超时或取消退出时，若已有子项完成设备交互则使用独立上下文落库中间进度，避免重复下发或丢失拒绝状态。
func SyncDeviceConfig(
	ctx context.Context,
	db *sql.DB,
	reg *Registry,
	board string,
	forceLocal bool,
) (DeviceConfigSyncReply, error) {
	release := reg.Operation(board)
	defer release()
	endSync := reg.BeginConfigSync(board)
	defer endSync()

	state, ok, err := store.ReadDeviceConfigState(ctx, db, board)
	if err != nil {
		return DeviceConfigSyncReply{}, err
	}
	if !ok || state.Desired == nil || state.SyncStatus == store.ConfigSyncUnconfigured {
		return DeviceConfigSyncReply{}, ErrConfigNotFound
	}

	out := DeviceConfigSyncReply{
		DeviceID:              board,
		Online:                reg.Connected(board),
		DesiredVersion:        state.DesiredVersion,
		SyncStatus:            state.SyncStatus,
		LocalSyncStatus:       state.LocalSyncStatus,
		RemovePowerSyncStatus: state.RemovePowerSyncStatus,
		HeartbeatSyncStatus:   state.HeartbeatSyncStatus,
		SyncedVersion:         state.SyncedVersion,
		LastErrorCode:         state.LastErrorCode,
		LastErrorMsg:          state.LastErrorMsg,
		LastSyncedAt:          state.LastSyncedAt,
	}
	if !out.Online {
		return out, nil
	}

	needLocal := state.LocalSyncStatus == store.ConfigSyncPending || (forceLocal && state.LocalSyncStatus == store.ConfigSyncSynced)
	needRemovePower := state.RemovePowerSyncStatus == store.ConfigSyncPending
	needHeartbeat := state.HeartbeatSyncStatus == store.ConfigSyncPending
	if !needLocal && !needRemovePower && !needHeartbeat {
		return out, nil
	}

	var firstErrCode *uint8
	var firstErrMsg *string
	setErr := func(code *uint8, msg string) {
		if firstErrMsg == nil {
			firstErrCode = code
			m := msg
			firstErrMsg = &m
		}
	}
	sentAny := false
	progressed := false

	persistOutcome := func() error {
		now := time.Now().UTC().Truncate(time.Millisecond)
		out.SyncStatus = combineSyncStatus(out.LocalSyncStatus, out.RemovePowerSyncStatus, out.HeartbeatSyncStatus)
		var syncedAt *time.Time
		if out.SyncStatus == store.ConfigSyncSynced {
			out.SyncedVersion = state.DesiredVersion
			out.LastErrorCode = nil
			out.LastErrorMsg = nil
			out.LastSyncedAt = &now
			syncedAt = &now
		} else if firstErrMsg != nil {
			out.LastErrorCode = firstErrCode
			out.LastErrorMsg = firstErrMsg
		} else {
			// 本轮补发 pending 子项成功但仍有历史 failed 子项，保留原有错误码与诊断说明。
			out.LastErrorCode = state.LastErrorCode
			out.LastErrorMsg = state.LastErrorMsg
		}

		persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer persistCancel()
		updated, uerr := store.UpdateConfigSyncOutcome(persistCtx, db, board, state.DesiredVersion, store.ConfigSyncUpdateRequest{
			LocalSyncStatus:       out.LocalSyncStatus,
			RemovePowerSyncStatus: out.RemovePowerSyncStatus,
			HeartbeatSyncStatus:   out.HeartbeatSyncStatus,
			SyncStatus:            out.SyncStatus,
			SyncedVersion:         out.SyncedVersion,
			LastErrorCode:         out.LastErrorCode,
			LastErrorMsg:          out.LastErrorMsg,
			LastSyncedAt:          syncedAt,
		})
		if uerr != nil {
			return uerr
		}
		if !updated {
			if latest, found, lerr := store.ReadDeviceConfigState(persistCtx, db, board); lerr == nil && found {
				out.DesiredVersion = latest.DesiredVersion
				out.SyncStatus = latest.SyncStatus
				out.LocalSyncStatus = latest.LocalSyncStatus
				out.RemovePowerSyncStatus = latest.RemovePowerSyncStatus
				out.HeartbeatSyncStatus = latest.HeartbeatSyncStatus
				out.SyncedVersion = latest.SyncedVersion
				out.LastErrorCode = latest.LastErrorCode
				out.LastErrorMsg = latest.LastErrorMsg
				out.LastSyncedAt = latest.LastSyncedAt
			}
		}
		return nil
	}

	// 1. 0xC3 本地参数表
	if needLocal && ctx.Err() == nil {
		params, perr := dc589.NewParameters(state.Desired.Local)
		if perr != nil {
			code := uint8(1)
			var rej *dc589.ConfigRejectedError
			if errors.As(perr, &rej) {
				code = rej.Code
			}
			out.LocalSyncStatus = store.ConfigSyncFailed
			setErr(&code, dc589.ConfigRejectionMessage(code))
			progressed = true
		} else {
			sid, err := randomSessionID()
			if err != nil {
				return out, err
			}
			sentAny = true
			ack, serr := reg.SendAndWait(ctx, board, dc589.SetConfigFrame(sid, params), dc589.CmdConfigAck, configCommandTimeout)
			if serr != nil {
				out.LocalSyncStatus = store.ConfigSyncPending
				setErr(nil, serr.Error())
			} else if code, aerr := dc589.ParseConfigAck(ack); aerr != nil {
				out.LocalSyncStatus = store.ConfigSyncPending
				setErr(nil, aerr.Error())
			} else if code != 0 {
				out.LocalSyncStatus = store.ConfigSyncFailed
				setErr(&code, fmt.Sprintf("C3 参数表被设备拒绝：%s", dc589.ConfigRejectionMessage(code)))
			} else {
				out.LocalSyncStatus = store.ConfigSyncSynced
			}
			progressed = true
		}
	}

	// 2. 0xE0 移除检测功率
	if needRemovePower && ctx.Err() == nil && reg.Connected(board) {
		if sentAny {
			if err := waitFrameGap(ctx); err != nil {
				if progressed {
					_ = persistOutcome()
				}
				return out, err
			}
		}
		sid, err := randomSessionID()
		if err != nil {
			if progressed {
				_ = persistOutcome()
			}
			return out, err
		}
		e0Frame, e0Err := dc589.SetRemovePowerFrame(sid, state.Desired.RemovePowerDeciWatts)
		if e0Err != nil {
			out.RemovePowerSyncStatus = store.ConfigSyncFailed
			setErr(nil, e0Err.Error())
			progressed = true
		} else {
			sentAny = true
			e1Frame, serr := reg.SendAndWait(ctx, board, e0Frame, dc589.CmdPowerControlReply, configCommandTimeout)
			if serr != nil {
				out.RemovePowerSyncStatus = store.ConfigSyncPending
				setErr(nil, serr.Error())
			} else if rp, rerr := dc589.ParseRemovePowerReply(e1Frame); rerr != nil {
				out.RemovePowerSyncStatus = store.ConfigSyncPending
				setErr(nil, rerr.Error())
			} else if rp.Failed {
				code := uint8(0xf1)
				out.RemovePowerSyncStatus = store.ConfigSyncFailed
				setErr(&code, "E0 移除检测功率被设备拒绝（0xFFF1）")
			} else {
				out.RemovePowerSyncStatus = store.ConfigSyncSynced
			}
			progressed = true
		}
	}

	// 3. 0xA6 心跳周期融合：先在配置同步期内下发 A6，确认回执接受后再更新会话运行期心跳配置（避免并发心跳直发 A6）。
	if needHeartbeat && ctx.Err() == nil && reg.Connected(board) {
		idle, charging := clampHeartbeatPeriods(state.Desired.IdleHeartbeatSeconds, state.Desired.ChargingHeartbeatSeconds)
		target := idle
		if reg.IsCharging(board) {
			target = charging
		}
		if sentAny {
			if err := waitFrameGap(ctx); err != nil {
				if progressed {
					_ = persistOutcome()
				}
				return out, err
			}
		}
		sid, err := randomSessionID()
		if err != nil {
			if progressed {
				_ = persistOutcome()
			}
			return out, err
		}
		a6Frame, a6Err := dc589.SetHeartbeat(sid, target, true)
		if a6Err != nil {
			out.HeartbeatSyncStatus = store.ConfigSyncFailed
			setErr(nil, a6Err.Error())
			progressed = true
		} else {
			a7Frame, serr := reg.SendAndWait(ctx, board, a6Frame, dc589.CmdHeartbeatSettingReply, configCommandTimeout)
			if serr != nil {
				out.HeartbeatSyncStatus = store.ConfigSyncPending
				setErr(nil, serr.Error())
			} else if accepted, aerr := dc589.HeartbeatSettingAccepted(a7Frame); aerr != nil {
				out.HeartbeatSyncStatus = store.ConfigSyncPending
				setErr(nil, aerr.Error())
			} else if !accepted {
				code := uint8(1)
				out.HeartbeatSyncStatus = store.ConfigSyncFailed
				setErr(&code, "A6 心跳周期设置被设备拒绝")
			} else {
				out.HeartbeatSyncStatus = store.ConfigSyncSynced
				reg.UpdateHeartbeatConfig(board, idle, charging)
			}
			progressed = true
		}
	}

	if err := persistOutcome(); err != nil {
		return out, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return out, ctxErr
	}
	return out, nil
}

// SendRemoteControl 严格核验设备在线且无在充端口后下发 A2 远程复位或版本更新指令。
func SendRemoteControl(
	ctx context.Context,
	db *sql.DB,
	reg *Registry,
	board string,
	cmd dc589.RemoteControlCommand,
) (RemoteControlReply, error) {
	if !reg.Connected(board) {
		return RemoteControlReply{}, ErrDeviceOffline
	}
	release := reg.Operation(board)
	defer release()

	if !reg.Connected(board) {
		return RemoteControlReply{}, ErrDeviceOffline
	}
	if reg.IsCharging(board) {
		return RemoteControlReply{}, ErrDeviceCharging
	}
	charging, err := store.HasChargingPort(ctx, db, board)
	if err != nil {
		return RemoteControlReply{}, err
	}
	if charging {
		return RemoteControlReply{}, ErrDeviceCharging
	}

	sid, err := randomSessionID()
	if err != nil {
		return RemoteControlReply{}, err
	}
	frame, err := dc589.RemoteControlFrame(sid, cmd)
	if err != nil {
		return RemoteControlReply{}, err
	}

	// 按 DC589 协议：复位或升级成功时主板直接执行并断连重连，不向平台上报 A3；因此仅需帧写入成功，并在短窗内观察是否返回拒绝型 A3。
	// 入队前与会话写路径上各校验一次在充状态，防止排队窗口内收到在充 0xA4 帧后仍将已入队的 A2 写出到连接。
	replyFrame, werr := reg.SendAndWaitWithGuard(
		ctx,
		board,
		frame,
		dc589.CmdRemoteControlResult,
		remoteControlWaitWindow,
		func() error {
			if reg.IsCharging(board) {
				return ErrDeviceCharging
			}
			checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			nowCharging, cerr := store.HasChargingPort(checkCtx, db, board)
			if cerr != nil {
				return cerr
			}
			if nowCharging {
				return ErrDeviceCharging
			}
			return nil
		},
	)
	if werr == nil {
		code, perr := dc589.ParseRemoteResult(replyFrame)
		if perr != nil {
			return RemoteControlReply{}, perr
		}
		if code != 0 {
			return RemoteControlReply{}, fmt.Errorf("设备拒绝执行 A2 远程控制（应答码 %d）", code)
		}
		return RemoteControlReply{
			DeviceID:  board,
			Action:    cmd.Action,
			UpgradeID: cmd.UpgradeID,
			Accepted:  true,
			Message:   "设备已收到并确认执行 A2 控制指令",
		}, nil
	}
	if !errors.Is(werr, ErrWaitReplyTimeout) && !errors.Is(werr, ErrDisconnectedAfterSend) {
		return RemoteControlReply{}, werr
	}
	return RemoteControlReply{
		DeviceID:  board,
		Action:    cmd.Action,
		UpgradeID: cmd.UpgradeID,
		Accepted:  true,
		Message:   "A2 远程控制指令已送达设备，设备正在执行复位/升级重连",
	}, nil
}

func combineSyncStatus(localStatus, removePowerStatus, heartbeatStatus string) string {
	statuses := []string{localStatus, removePowerStatus, heartbeatStatus}
	for _, s := range statuses {
		if s == store.ConfigSyncFailed {
			return store.ConfigSyncFailed
		}
	}
	for _, s := range statuses {
		if s == store.ConfigSyncPending {
			return store.ConfigSyncPending
		}
	}
	for _, s := range statuses {
		if s == store.ConfigSyncSynced {
			return store.ConfigSyncSynced
		}
	}
	return store.ConfigSyncUnconfigured
}

func clampHeartbeatPeriods(idle, charging uint16) (uint16, uint16) {
	if idle < 10 || idle > 300 {
		idle = idleHeartbeatSecs
	}
	if charging < 5 || charging > 60 {
		charging = chargingHeartbeatSecs
	}
	return idle, charging
}
