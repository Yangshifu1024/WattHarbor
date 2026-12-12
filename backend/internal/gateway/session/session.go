package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"

	"wattharbor/internal/gateway/eventout"
	"wattharbor/internal/gateway/store"
	"wattharbor/internal/gateway/tcp"
	"wattharbor/internal/protocol/dc589"
)

const (
	idleHeartbeatSecs     uint16 = 60
	chargingHeartbeatSecs uint16 = 15
	heartbeatMissLimit           = 2
	heartbeatGrace               = 15 * time.Second
	registerTimeout              = 30 * time.Second
	auditTimeout                 = 5 * time.Second
)

// Runtime 持有设备 TCP 会话运行所需全部共享依赖。
type Runtime struct {
	DB       *sql.DB
	Outbox   eventout.Table
	Latest   *store.LatestSamples
	Registry *Registry
}

// NewSessionHandler 返回挂载于 gnet SessionServer 的每连接 DC589 会话处理入口。
func NewSessionHandler(rt Runtime) tcp.SessionHandler {
	return func(ctx context.Context, conn tcp.SessionConn, incoming <-chan []byte) {
		serveDevice(ctx, conn, incoming, rt)
	}
}

func serveDevice(ctx context.Context, conn tcp.SessionConn, incoming <-chan []byte, rt Runtime) {
	var buf bytes.Buffer
	board, charging, err := authorizeConnection(ctx, &buf, incoming, rt.DB)
	if err != nil {
		if ctx.Err() == nil {
			slog.Debug("设备连接授权阶段结束", "remote", conn.RemoteAddr(), "error", err)
		}
		return
	}

	var id [6]byte
	if _, err := rand.Read(id[:]); err != nil {
		slog.Warn("生成设备会话号失败", "error", err)
		return
	}

	sessCtx, writes := rt.Registry.Attach(ctx, board, id)
	now := time.Now().UTC()
	audit := store.SessionAudit{
		ID:         id,
		Remote:     conn.RemoteAddr(),
		Started:    now,
		LastActive: now,
	}

	reason := exchangeLoop(ctx, sessCtx, conn, &buf, incoming, writes, rt, board, &audit, charging)
	rt.Registry.Detach(board, id)

	auditCtx, cancel := context.WithTimeout(context.Background(), auditTimeout)
	defer cancel()
	if err := store.RecordSession(auditCtx, rt.DB, board, audit, reason); err != nil {
		slog.Warn("保存设备会话审计失败", "device", board, "error", err)
	}
}

func authorizeConnection(ctx context.Context, buf *bytes.Buffer, incoming <-chan []byte, db *sql.DB) (string, bool, error) {
	timer := time.NewTimer(registerTimeout)
	defer timer.Stop()

	first, err := readNextFrameWithDeadline(ctx, timer.C, buf, incoming)
	if err != nil {
		return "", false, fmt.Errorf("设备未发送有效注册帧: %w", err)
	}
	reg, err := dc589.ParseRegistration(first)
	if err != nil {
		return "", false, err
	}
	charging, ok, err := store.Register(ctx, db, reg)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, errors.New("设备或厂商未启用 DC589")
	}
	return reg.BoardID, charging, nil
}

func exchangeLoop(
	parentCtx context.Context,
	sessCtx context.Context,
	conn tcp.SessionConn,
	buf *bytes.Buffer,
	incoming <-chan []byte,
	writes <-chan Transmission,
	rt Runtime,
	board string,
	audit *store.SessionAudit,
	charging bool,
) string {
	var (
		needAutoSync   bool
		deferInitialA6 bool
	)
	if rt.DB != nil {
		cfgState, cfgFound, err := store.ReadDeviceConfigState(sessCtx, rt.DB, board)
		if err != nil {
			slog.Warn("读取设备期望参数配置失败，沿用默认心跳周期", "device", board, "error", err)
		} else if cfgFound && cfgState.Desired != nil {
			idle, chg := clampHeartbeatPeriods(cfgState.Desired.IdleHeartbeatSeconds, cfgState.Desired.ChargingHeartbeatSeconds)
			rt.Registry.UpdateHeartbeatConfig(board, idle, chg)
			needAutoSync = cfgState.LocalSyncStatus == store.ConfigSyncPending ||
				cfgState.RemovePowerSyncStatus == store.ConfigSyncPending ||
				cfgState.HeartbeatSyncStatus == store.ConfigSyncPending
			// 心跳配置处于待同步时由随后的 SyncDeviceConfig 统一下发 A6，避免紧邻重复发送两条 A6。
			deferInitialA6 = cfgState.HeartbeatSyncStatus == store.ConfigSyncPending
		}
	}
	rt.Registry.SetCharging(board, charging)
	idlePeriod, chargingPeriod := rt.Registry.HeartbeatPeriods(board)
	heartbeat := heartbeatSettings{readPeriod: idlePeriod}
	regReply, err := dc589.RegistrationReply(audit.ID, time.Now().UTC())
	if err != nil {
		slog.Debug("编码 A1 失败", "error", err)
		return "protocol_error"
	}
	if err := sendSessionFrame(sessCtx, conn, audit, regReply); err != nil {
		return closeReasonFromCtx(parentCtx, sessCtx, "protocol_error")
	}
	if !deferInitialA6 {
		if err := waitFrameGap(sessCtx); err != nil {
			return closeReasonFromCtx(parentCtx, sessCtx, "context_ended")
		}
		initPeriod := idlePeriod
		if charging {
			initPeriod = chargingPeriod
		}
		if err := heartbeat.request(sessCtx, conn, audit, initPeriod, time.Now()); err != nil {
			slog.Debug("下发 A6 失败", "error", err)
			return closeReasonFromCtx(parentCtx, sessCtx, "protocol_error")
		}
	}
	if rt.DB != nil && needAutoSync {
		if _, spawned := rt.Registry.SpawnTask(func() any {
			taskCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := waitFrameGap(taskCtx); err != nil {
				return nil
			}
			_, _ = SyncDeviceConfig(taskCtx, rt.DB, rt.Registry, board, false)
			return nil
		}); !spawned {
			slog.Debug("网关正在停机，跳过上线参数自动补发", "device", board)
		}
	}

	readTimer := time.NewTimer(sessionReadTimeout(heartbeat.readPeriod))
	defer readTimer.Stop()

	for {
		frame, closedReason, ok := nextInboundOrDispatchWrite(parentCtx, sessCtx, readTimer, conn, buf, incoming, writes, audit, &heartbeat)
		if !ok {
			return closedReason
		}

		now := time.Now().UTC()
		audit.FramesIn++
		audit.BytesIn += uint64(len(frame.Data))
		audit.LastActive = now

		if err := handleInboundFrame(sessCtx, conn, rt, board, audit, frame, &heartbeat, now); err != nil {
			slog.Debug("处理设备报文失败", "device", board, "cmd", fmt.Sprintf("0x%02x", frame.Command), "error", err)
			return closeReasonFromCtx(parentCtx, sessCtx, "protocol_error")
		}
		readTimer.Reset(sessionReadTimeout(heartbeat.readPeriod))
	}
}

var errChannelClosed = errors.New("device_closed")

func readNextFrameWithDeadline(ctx context.Context, deadline <-chan time.Time, buf *bytes.Buffer, incoming <-chan []byte) (dc589.Frame, error) {
	for {
		if f, ok, err := dc589.DecodeNextFrame(buf); err != nil {
			return dc589.Frame{}, err
		} else if ok {
			return f, nil
		}
		select {
		case <-ctx.Done():
			return dc589.Frame{}, ctx.Err()
		case <-deadline:
			return dc589.Frame{}, errors.New("read_timeout")
		case chunk, ok := <-incoming:
			if !ok {
				return dc589.Frame{}, errChannelClosed
			}
			buf.Write(chunk)
		}
	}
}

func nextInboundOrDispatchWrite(
	parentCtx context.Context,
	sessCtx context.Context,
	readTimer *time.Timer,
	conn tcp.SessionConn,
	buf *bytes.Buffer,
	incoming <-chan []byte,
	writes <-chan Transmission,
	audit *store.SessionAudit,
	heartbeat *heartbeatSettings,
) (dc589.Frame, string, bool) {
	deadline := readTimer.C
	for {
		if f, ok, err := dc589.DecodeNextFrame(buf); err != nil {
			return dc589.Frame{}, "protocol_error", false
		} else if ok {
			return f, "", true
		}

		// 先优先级处理上下文关闭或下行待发送命令，再从入站字节读取
		select {
		case <-parentCtx.Done():
			return dc589.Frame{}, "context_ended", false
		case <-sessCtx.Done():
			return dc589.Frame{}, "replaced", false
		default:
		}

		select {
		case <-parentCtx.Done():
			return dc589.Frame{}, "context_ended", false
		case <-sessCtx.Done():
			return dc589.Frame{}, "replaced", false
		case <-deadline:
			return dc589.Frame{}, "read_timeout", false
		case out := <-writes:
			if out.BeforeSend != nil {
				if preErr := out.BeforeSend(); preErr != nil {
					select {
					case out.Done <- preErr:
					default:
					}
					continue
				}
			}
			err := sendSessionFrame(sessCtx, conn, audit, out.Frame)
			if err == nil && out.Frame.Command == dc589.CmdHeartbeatSetting && heartbeat != nil {
				if hbSetting, herr := dc589.ParseHeartbeatSetting(out.Frame); herr == nil && hbSetting.Seconds > 0 {
					heartbeat.requestSession = out.Frame.Session
					heartbeat.requestedPeriod = hbSetting.Seconds
					heartbeat.awaitingReply = true
					heartbeat.retryAt = time.Time{}
					heartbeat.readPeriod = max(heartbeat.readPeriod, hbSetting.Seconds)
					readTimer.Reset(sessionReadTimeout(heartbeat.readPeriod))
				}
			}
			select {
			case out.Done <- err:
			default:
			}
			if err != nil {
				return dc589.Frame{}, closeReasonFromCtx(parentCtx, sessCtx, "protocol_error"), false
			}
		case chunk, ok := <-incoming:
			if !ok {
				return dc589.Frame{}, closeReasonFromCtx(parentCtx, sessCtx, "device_closed"), false
			}
			buf.Write(chunk)
		}
	}
}

func handleInboundFrame(
	ctx context.Context,
	conn tcp.SessionConn,
	rt Runtime,
	board string,
	audit *store.SessionAudit,
	frame dc589.Frame,
	heartbeat *heartbeatSettings,
	now time.Time,
) error {
	switch frame.Command {
	case dc589.CmdHeartbeat:
		hb, err := dc589.ParseHeartbeat(frame)
		if err != nil {
			return err
		}
		if hb.BoardID != board {
			return errors.New("A4 板号与注册会话不一致")
		}
		samples, err := store.RecordEvent(ctx, rt.DB, rt.Outbox, board, frame, store.Event{
			Kind:      store.EventHeartbeat,
			Heartbeat: &hb,
		}, now)
		if err != nil {
			return err
		}
		if rt.Latest != nil {
			rt.Latest.Record(samples, time.Now().UTC())
		}
		if err := sendSessionFrame(ctx, conn, audit, dc589.HeartbeatReply(frame.Session)); err != nil {
			return err
		}
		if hb.Telemetry != nil {
			isCh := len(hb.Telemetry.Meters) > 0 || slices.Contains(hb.Telemetry.PortStates, 1)
			rt.Registry.SetCharging(board, isCh)
			if !rt.Registry.IsConfigSyncActive(board) {
				idlePeriod, chargingPeriod := rt.Registry.HeartbeatPeriods(board)
				target := idlePeriod
				if isCh {
					target = chargingPeriod
				}
				if err := heartbeat.request(ctx, conn, audit, target, now); err != nil {
					return err
				}
			}
		}

	case dc589.CmdTimeRequest:
		if len(frame.Data) != 6 {
			return errors.New("A8 校时载荷必须为六字节")
		}
		if _, err := store.RecordEvent(ctx, rt.DB, rt.Outbox, board, frame, store.Event{Kind: store.EventClock}, now); err != nil {
			return err
		}
		clk, err := dc589.ClockReply(frame.Session, time.Now().UTC())
		if err != nil {
			return err
		}
		if err := sendSessionFrame(ctx, conn, audit, clk); err != nil {
			return err
		}

	case dc589.CmdFault:
		rep, err := dc589.ParseFault(frame)
		if err != nil {
			return err
		}
		if _, err := store.RecordEvent(ctx, rt.DB, rt.Outbox, board, frame, store.Event{
			Kind: store.EventFault,
			Port: rep.Port,
			Code: rep.Code,
		}, now); err != nil {
			return err
		}
		if err := sendSessionFrame(ctx, conn, audit, dc589.FaultReply(frame.Session, rep.Port)); err != nil {
			return err
		}

	case dc589.CmdStartReceipt, dc589.CmdStopReceipt:
		rep, err := dc589.ParseCommandReceipt(frame)
		if err != nil {
			return err
		}
		kind := store.EventStop
		if frame.Command == dc589.CmdStartReceipt {
			kind = store.EventStart
		}
		if _, err := store.RecordEvent(ctx, rt.DB, rt.Outbox, board, frame, store.Event{
			Kind: kind,
			Port: rep.Port,
			Code: rep.Code,
		}, now); err != nil {
			return err
		}

	case dc589.CmdChargeEnded:
		rep, err := dc589.ParseEndReport(frame)
		if err != nil {
			return err
		}
		if _, err := store.RecordEvent(ctx, rt.DB, rt.Outbox, board, frame, store.Event{
			Kind: store.EventEnd,
			End:  &rep,
		}, now); err != nil {
			return err
		}
		if err := sendSessionFrame(ctx, conn, audit, dc589.EndReportReply(frame.Session, rep.Port)); err != nil {
			return err
		}

	case dc589.CmdCardSwipe, dc589.CmdCardBalanceRequest:
		var num uint32
		var portPtr *uint8
		if frame.Command == dc589.CmdCardSwipe {
			swipe, err := dc589.ParseCardSwipe(frame)
			if err != nil {
				return err
			}
			num = swipe.Number
			p := swipe.Port
			portPtr = &p
		} else {
			n, err := dc589.ParseCardBalance(frame)
			if err != nil {
				return err
			}
			num = n
		}
		// 每帧分配独立 EventUUID 供下游投递重试幂等重放；服务端不按卡号或载荷去重，以保留移开重刷加时能力。
		if _, err := store.RecordEvent(ctx, rt.DB, rt.Outbox, board, frame, store.Event{
			Kind:      store.EventCard,
			EventUUID: uuid.NewString(),
			CardNo:    num,
			CardPort:  portPtr,
		}, now); err != nil {
			return err
		}

	case dc589.CmdRemoteControlResult:
		rt.Registry.DeliverReply(board, frame)
		code, err := dc589.ParseRemoteResult(frame)
		if err != nil {
			return err
		}
		if _, err := store.RecordEvent(ctx, rt.DB, rt.Outbox, board, frame, store.Event{
			Kind: store.EventRemote,
			Code: code,
		}, now); err != nil {
			return err
		}

	case dc589.CmdBandReport:
		meter, err := dc589.ParseBandMeter(frame)
		if err != nil {
			return err
		}
		if _, err := store.RecordEvent(ctx, rt.DB, rt.Outbox, board, frame, store.Event{
			Kind:      store.EventBand,
			EventUUID: uuid.NewString(),
			Meter:     &meter,
		}, now); err != nil {
			return err
		}

	default:
		if dc589.IsConfigRequest(frame) {
			if _, err := store.RecordEvent(ctx, rt.DB, rt.Outbox, board, frame, store.Event{
				Kind: store.EventConfiguration,
				Code: 0,
			}, now); err != nil {
				return err
			}
			if rt.DB != nil {
				if releaseC7, acquired := rt.Registry.TryAcquireC7Sync(board); !acquired {
					slog.Debug("设备已有进行中或防抖期内的配置同步，合并 0xC7 请求", "device", board)
				} else if _, spawned := rt.Registry.SpawnTask(func() any {
					defer releaseC7()
					taskCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
					defer cancel()
					if err := waitFrameGap(taskCtx); err != nil {
						return nil
					}
					_, _ = SyncDeviceConfig(taskCtx, rt.DB, rt.Registry, board, true)
					return nil
				}); !spawned {
					releaseC7()
					slog.Debug("网关正在停机，忽略 0xC7 参数请求", "device", board)
				}
			}
		} else if code, ok := dc589.ConfigResult(frame); ok {
			rt.Registry.DeliverReply(board, frame)
			if _, err := store.RecordEvent(ctx, rt.DB, rt.Outbox, board, frame, store.Event{
				Kind: store.EventConfiguration,
				Code: code,
			}, now); err != nil {
				return err
			}
			heartbeat.accept(frame, code, now)
		} else {
			slog.Debug("设备指令暂未接入", "command", fmt.Sprintf("0x%02x", frame.Command))
		}
	}
	return nil
}

func sendSessionFrame(ctx context.Context, conn tcp.SessionConn, audit *store.SessionAudit, frame dc589.Frame) error {
	raw, err := dc589.Encode(frame)
	if err != nil {
		return err
	}
	if err := conn.AsyncWrite(ctx, raw); err != nil {
		return err
	}
	audit.FramesOut++
	audit.BytesOut += uint64(len(frame.Data))
	audit.LastActive = time.Now().UTC()
	return nil
}

// sessionReadTimeout 计算设备会话的读超时：容忍连续丢失 heartbeatMissLimit 个心跳周期，外加 heartbeatGrace 缓冲。
func sessionReadTimeout(period uint16) time.Duration {
	return time.Duration(period)*heartbeatMissLimit*time.Second + heartbeatGrace
}

func closeReasonFromCtx(parentCtx, sessCtx context.Context, fallback string) string {
	if parentCtx.Err() != nil {
		return "context_ended"
	}
	if sessCtx.Err() != nil {
		return "replaced"
	}
	return fallback
}
