package dc589

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"time"

	"wattharbor/internal/protocol/dc589"
)

const (
	connectTimeout   = 5 * time.Second
	writeTimeout     = 10 * time.Second
	probeTimeout     = 20 * time.Second
	reportAckTimeout = 15 * time.Second
)

// Options 保存 DC589 模拟板运行所需的全部命令行配置（默认值严格对齐原开发设备）。
type Options struct {
	BoardID               string
	HardwareVersion       string
	SoftwareID            string
	SoftwareVersion       uint16
	ModuleID              string
	SIM                   string
	Signal                uint8
	Ports                 uint8
	HeartbeatSeconds      uint16
	Scenario              string
	ReconnectAfterSeconds uint16
	FaultAfterSeconds     uint16
	PowerDeciwatts        uint16
	ControlAddr           string
	TUI                   bool
	StateFile             string
}

type controlEffectKind uint8

const (
	effectNone controlEffectKind = iota
	effectChanged
	effectHeartbeat
	effectStartedLocal
	effectDisconnect
	effectRestart
	effectPersist
	effectSendFrame
)

type controlEffect struct {
	kind     controlEffectKind
	finished bool
	frame    dc589.Frame
	persist  bool
}

type board struct {
	identity        Identity
	registration    dc589.Frame
	heartbeat       dc589.Frame
	heartbeatPeriod time.Duration
	tui             bool
	log             []string
	hasClock        bool
	clockWall       time.Time
	clockMono       time.Time
	reconnectAfter  time.Duration
	faultAfter      time.Duration
	charging        *Charging
	health          Health
	cards           Cards
	settings        Settings
	stateFile       *StateFile
}

func newBoard(args Options, once bool) (*board, error) {
	scenario, err := ParseScenario(args.Scenario)
	if err != nil {
		return nil, err
	}
	if args.Ports < 1 || args.Ports > dc589.MaxPortCount {
		return nil, fmt.Errorf("端口数必须在 1 至 %d 之间: %d", dc589.MaxPortCount, args.Ports)
	}
	if args.HeartbeatSeconds < 1 {
		return nil, errors.New("心跳间隔必须大于等于 1 秒")
	}
	if args.ReconnectAfterSeconds < 1 {
		return nil, errors.New("重连等待时间必须大于等于 1 秒")
	}
	if args.FaultAfterSeconds < 1 {
		return nil, errors.New("故障延迟时间必须大于等于 1 秒")
	}
	if args.PowerDeciwatts < 1 {
		return nil, errors.New("固定充电功率必须大于等于 1 (0.1W)")
	}
	if args.TUI && once {
		return nil, errors.New("--tui 不能与 --once 同时使用")
	}

	identity := Identity{
		BoardID:         args.BoardID,
		HardwareVersion: args.HardwareVersion,
		SoftwareID:      args.SoftwareID,
		SoftwareVersion: args.SoftwareVersion,
		ModuleID:        args.ModuleID,
		SIM:             args.SIM,
		Signal:          args.Signal,
	}
	charging := NewCharging(args.Ports, args.PowerDeciwatts, scenario)
	var sf *StateFile
	if !once && args.StateFile != "" {
		sf, err = OpenStateFile(args.StateFile)
		if err != nil {
			return nil, err
		}
	}

	health := DefaultHealth()
	cards := DefaultCards()
	settings := DefaultSettings()

	if sf != nil {
		saved, err := sf.Load()
		if err != nil {
			_ = sf.Close()
			return nil, err
		}
		if saved != nil {
			identity, health, cards, settings, err = saved.Restore(args.BoardID, charging, time.Now(), time.Now().UTC())
			if err != nil {
				_ = sf.Close()
				return nil, err
			}
		}
	}

	regFrame, err := dc589.Register(identity.Wire())
	if err != nil {
		if sf != nil {
			_ = sf.Close()
		}
		return nil, err
	}
	hbFrame, err := dc589.IdleHeartbeat(identity.Wire(), nil)
	if err != nil {
		if sf != nil {
			_ = sf.Close()
		}
		return nil, err
	}

	return &board{
		identity:        identity,
		registration:    regFrame,
		heartbeat:       hbFrame,
		heartbeatPeriod: time.Duration(args.HeartbeatSeconds) * time.Second,
		tui:             args.TUI,
		reconnectAfter:  time.Duration(args.ReconnectAfterSeconds) * time.Second,
		faultAfter:      time.Duration(args.FaultAfterSeconds) * time.Second,
		charging:        charging,
		health:          health,
		cards:           cards,
		settings:        settings,
		stateFile:       sf,
	}, nil
}

// Run 启动 DC589 模拟器接入、控制服务与可选终端界面，直到完成验证或收到退出信号。
func Run(ctx context.Context, gateway string, once bool, args Options) error {
	b, err := newBoard(args, once)
	if err != nil {
		return err
	}
	if b.stateFile != nil {
		defer func() { _ = b.stateFile.Close() }()
	}

	input := make(chan ControlRequest, 16)
	if once {
		probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		err := b.connect(probeCtx, gateway, true, input)
		if err != nil && errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("等待注册、校时和心跳确认超时: %w", err)
		}
		return err
	}

	var ln net.Listener
	if args.ControlAddr != "" {
		ln, err = BindControl(args.ControlAddr)
		if err != nil {
			return err
		}
		defer func() { _ = ln.Close() }()
	}

	if err := b.checkpoint(); err != nil {
		return err
	}
	if !args.TUI && ln != nil {
		fmt.Printf("DC589 控制接口监听 %s\n", ln.Addr().String())
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, 3)
	go func() {
		errCh <- b.recover(runCtx, gateway, input)
	}()
	if ln != nil {
		go func() {
			errCh <- ServeControl(runCtx, ln, input)
		}()
	}
	if args.TUI {
		go func() {
			errCh <- runTerminal(runCtx, input)
		}()
	}

	err = <-errCh
	cancel()
	return err
}

func (b *board) recover(ctx context.Context, gateway string, input <-chan ControlRequest) error {
	for {
		err := b.connect(ctx, gateway, false, input)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return nil //nolint:nilerr // 上下文取消时主动退出重连循环
		}
		var saveErr *SaveError
		if errors.As(err, &saveErr) {
			return err
		}
		if !b.tui {
			fmt.Fprintf(os.Stderr, "DC589 连接结束，%d 秒后重连：%v\n", int(b.reconnectAfter/time.Second), err)
		} else {
			b.logEvent(fmt.Sprintf("%d 秒后重连 · %v", int(b.reconnectAfter/time.Second), err))
		}

		delay := time.NewTimer(b.reconnectAfter)
		var meterCh <-chan time.Time
		var meter *time.Ticker
		if b.stateFile != nil && b.charging.IsCharging() {
			meter = time.NewTicker(time.Second)
			meterCh = meter.C
		}

	retryWait:
		for {
			select {
			case <-ctx.Done():
				delay.Stop()
				if meter != nil {
					meter.Stop()
				}
				return nil
			case <-delay.C:
				if meter != nil {
					meter.Stop()
				}
				break retryWait
			case req := <-input:
				if _, err := b.control(req, nil, false, b.heartbeatPeriod); err != nil {
					delay.Stop()
					if meter != nil {
						meter.Stop()
					}
					return err
				}
				if b.stateFile != nil && b.charging.IsCharging() && meter == nil {
					meter = time.NewTicker(time.Second)
					meterCh = meter.C
				}
			case <-meterCh:
				if _, err := b.advanceOrders(time.Now()); err != nil {
					delay.Stop()
					meter.Stop()
					return err
				}
				if err := b.checkpoint(); err != nil {
					delay.Stop()
					meter.Stop()
					return err
				}
			}
		}
	}
}

func (b *board) connect(ctx context.Context, gateway string, once bool, input <-chan ControlRequest) error {
	dialer := net.Dialer{Timeout: connectTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", gateway)
	if err != nil {
		return fmt.Errorf("连接网关失败: %w", err)
	}
	defer func() { _ = conn.Close() }()

	// 若外部取消上下文，主动关闭连接唤醒读阻塞
	stopClose := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopClose()

	if err := sendFrame(conn, b.registration); err != nil {
		return err
	}
	if err := conn.SetReadDeadline(time.Now().Add(connectTimeout)); err != nil {
		return err
	}
	reader := bufio.NewReader(conn)
	var readBuf bytes.Buffer
	regResp, err := readNextFrame(reader, &readBuf)
	if err != nil {
		return fmt.Errorf("注册应答失败: %w", err)
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return err
	}
	regReply, err := dc589.ParseRegisterReply(regResp)
	if err != nil {
		return err
	}
	if regReply.Status != 0 {
		return fmt.Errorf("网关拒绝注册，状态码 %d", regReply.Status)
	}
	if regReply.ServerTime == nil {
		return errors.New("在线注册应答缺少平台时间")
	}
	b.hasClock = true
	b.clockWall = *regReply.ServerTime
	b.clockMono = time.Now()
	if !b.tui {
		fmt.Printf("DC589 已注册，平台时间 %s\n", regReply.ServerTime.Format(time.RFC3339))
	} else {
		b.logEvent(fmt.Sprintf("已注册 · 平台时间 %s", regReply.ServerTime.Format(time.RFC3339)))
	}

	if err := sendFrame(conn, dc589.TimeRequest()); err != nil {
		return err
	}

	if !once && b.charging.Scenario == ScenarioSilent {
		for {
			select {
			case <-ctx.Done():
				return nil
			case req := <-input:
				eff, err := b.control(req, nil, true, b.heartbeatPeriod)
				if err != nil {
					return err
				}
				if eff.kind == effectDisconnect || eff.kind == effectRestart {
					return errors.New("主动结束静默会话")
				}
			}
		}
	}

	finished, err := b.advanceOrders(time.Now())
	if err != nil {
		return err
	}
	if finished {
		if err := b.checkpoint(); err != nil {
			return err
		}
	}

	for _, p := range b.charging.Pending {
		p.SentAt = nil
	}
	for _, p := range b.charging.PendingStart {
		p.SentAt = nil
	}
	for _, q := range b.health.Faults.Queues {
		q.SentAt = nil
	}

	if err := b.sendFaultReports(conn); err != nil {
		return err
	}
	if err := b.sendLocalReports(conn, false); err != nil {
		return err
	}
	if err := b.sendEndReports(conn); err != nil {
		return err
	}

	frameCh := make(chan dc589.Frame, 16)
	readErrCh := make(chan error, 1)
	go func() {
		for {
			f, rerr := readNextFrame(reader, &readBuf)
			if rerr != nil {
				readErrCh <- rerr
				return
			}
			select {
			case frameCh <- f:
			case <-ctx.Done():
				return
			}
		}
	}()

	period := b.heartbeatPeriod
	portStatus := false
	forcePortStatus := false
	unacknowledged := 0
	confirmedHeartbeat := false
	synchronizedTime := false

	hbTimer := time.NewTimer(period)
	defer hbTimer.Stop()

	var meterTicker *time.Ticker
	var meterCh <-chan time.Time
	if !once {
		meterTicker = time.NewTicker(time.Second)
		defer meterTicker.Stop()
		meterCh = meterTicker.C
	}

	var reconnectTimer *time.Timer
	var reconnectCh <-chan time.Time
	if !once && b.charging.Scenario == ScenarioReconnect {
		reconnectTimer = time.NewTimer(b.reconnectAfter)
		defer reconnectTimer.Stop()
		reconnectCh = reconnectTimer.C
	}

	for {
		portsChanged := false
		var reqCh <-chan ControlRequest
		if !once {
			reqCh = input
		}

		select {
		case <-ctx.Done():
			return nil
		case <-reconnectCh:
			return errors.New("重连场景主动断开设备连接")
		case rerr := <-readErrCh:
			return rerr
		case frame := <-frameCh:
			switch {
			case !once && dc589.RebootRequested(frame):
				b.logEvent("收到平台复位指令")
				if err := b.charging.Restart(time.Now()); err != nil {
					return err
				}
				if err := b.checkpoint(); err != nil {
					return err
				}
				if err := b.sendEndReports(conn); err != nil {
					return err
				}
				return errors.New("收到 A2 复位，关闭当前连接")

			case !once && frame.Command == dc589.CmdAllPortsQuery:
				states, meters := b.charging.Telemetry(time.Now())
				replies, err := dc589.AllPortsReply(frame, b.health.Sensors.Telemetry(), states, meters)
				if err != nil {
					return err
				}
				for _, reply := range replies {
					if err := sendFrame(conn, reply); err != nil {
						return err
					}
				}

			case !once && frame.Command == dc589.CmdSinglePortQuery:
				if len(frame.Data) == 1 {
					reply, err := b.charging.PortReport(frame.Session, frame.Data[0], time.Now(), b.cards.DebitTenths)
					if err != nil {
						return err
					}
					if err := sendFrame(conn, reply); err != nil {
						return err
					}
				}

			case frame.Command == dc589.CmdHeartbeatSetting:
				setting, err := dc589.ParseHeartbeatSetting(frame)
				if err != nil {
					return err
				}
				if err := sendFrame(conn, dc589.HeartbeatSettingReply(frame.Session, setting)); err != nil {
					return err
				}
				if setting.Seconds != 0 {
					period = time.Duration(setting.Seconds) * time.Second
					portStatus = setting.PortStatus
					hbTimer.Reset(0)
				}

			case frame.Command == dc589.CmdHeartbeatAck:
				if frame.Session != ([6]byte{}) {
					return errors.New("A5 会话号不匹配")
				}
				if err := dc589.ParseHeartbeatAck(frame); err != nil {
					return err
				}
				if unacknowledged > 0 {
					confirmedHeartbeat = true
				}
				unacknowledged = 0

			case frame.Command == dc589.CmdTimeReply:
				if frame.Session != ([6]byte{}) {
					return errors.New("A9 会话号不匹配")
				}
				t, err := dc589.ParseTimeReply(frame)
				if err != nil {
					return err
				}
				b.hasClock = true
				b.clockWall = t
				b.clockMono = time.Now()
				synchronizedTime = true
				b.logEvent("已采用平台校时")

			case !once && frame.Command == dc589.CmdStartCharge:
				now := time.Now()
				at := b.deviceTime(now)
				reply, changed := b.charging.Start(frame, now, at)
				if changed {
					if err := b.checkpoint(); err != nil {
						return err
					}
					b.logEvent(fmt.Sprintf("端口 %d 已启动", reply.Data[1]))
				}
				if err := sendFrame(conn, reply); err != nil {
					return err
				}
				portsChanged = changed

			case !once && frame.Command == dc589.CmdStopCharge:
				reply, changed, err := b.charging.Stop(frame, time.Now())
				if err != nil {
					return err
				}
				if changed {
					if err := b.checkpoint(); err != nil {
						return err
					}
					b.logEvent(fmt.Sprintf("端口 %d 已停机", reply.Data[1]))
				}
				if err := sendFrame(conn, reply); err != nil {
					return err
				}
				portsChanged = changed

			case frame.Command == dc589.CmdChargeEndAck:
				if b.charging.Acknowledge(frame) {
					if err := b.checkpoint(); err != nil {
						return err
					}
				}

			case frame.Command == dc589.CmdLocalStartAck:
				if b.charging.AcknowledgeLocal(frame) {
					if err := b.checkpoint(); err != nil {
						return err
					}
				}

			case frame.Command == dc589.CmdFaultAck:
				if b.health.Faults.Acknowledge(frame) {
					if err := b.checkpoint(); err != nil {
						return err
					}
					if err := b.sendFaultReports(conn); err != nil {
						return err
					}
					forcePortStatus = true
					hbTimer.Reset(0)
				}

			case !once && (frame.Command == dc589.CmdCardDenied || frame.Command == dc589.CmdCardBalanceReply):
				if reply, err := dc589.ParseCardStatusReply(frame); err == nil {
					b.cards.Record(reply)
					if err := b.checkpoint(); err != nil {
						return err
					}
				}

			case !once && frame.Command == dc589.CmdSetConfig:
				var code uint8
				params, err := dc589.DecodeParameters(frame.Data)
				if err != nil {
					var rej *dc589.ConfigRejectedError
					if errors.As(err, &rej) {
						code = rej.Code
					} else {
						code = 1
					}
				} else {
					nextSettings := b.settings
					nextSettings.Parameters = params
					ch, err := b.applySettings(nextSettings, time.Now())
					if err != nil {
						return err
					}
					portsChanged = ch
					if err := b.checkpoint(); err != nil {
						return err
					}
				}
				if err := sendFrame(conn, dc589.ConfigAck(frame.Session, code)); err != nil {
					return err
				}

			case !once && frame.Command == dc589.CmdReadConfig:
				if report, ok := dc589.ConfigReport(frame, b.settings.Parameters); ok {
					if err := sendFrame(conn, report); err != nil {
						return err
					}
				}

			case !once && frame.Command == dc589.CmdPowerControl:
				reply, setting, err := dc589.PowerControlReply(frame, b.settings.RemovePowerDeciwatts)
				if err != nil {
					return err
				}
				if setting != nil {
					nextSettings := b.settings
					nextSettings.RemovePowerDeciwatts = *setting
					ch, err := b.applySettings(nextSettings, time.Now())
					if err != nil {
						return err
					}
					portsChanged = ch
					if err := b.checkpoint(); err != nil {
						return err
					}
				}
				if err := sendFrame(conn, reply); err != nil {
					return err
				}
			}

		case <-hbTimer.C:
			if unacknowledged >= 3 {
				return errors.New("连续三次心跳未确认")
			}
			if portStatus || forcePortStatus {
				states, meters := b.charging.Telemetry(time.Now())
				hbs, err := dc589.PortHeartbeatsWithTelemetry(b.identity.Wire(), b.health.Sensors.Telemetry(), states, meters)
				if err != nil {
					return err
				}
				for _, hb := range hbs {
					if err := sendFrame(conn, hb); err != nil {
						return err
					}
				}
				forcePortStatus = false
			} else {
				if err := sendFrame(conn, b.heartbeat); err != nil {
					return err
				}
			}
			unacknowledged++
			if err := b.sendLocalReports(conn, true); err != nil {
				return err
			}
			hbTimer.Reset(period)

		case <-meterCh:
			now := time.Now()
			for _, p := range b.charging.Pending {
				if p.SentAt != nil && now.Sub(*p.SentAt) >= reportAckTimeout {
					return errors.New("结束上报等待 BC 超时")
				}
			}
			if b.health.Faults.TimedOut(now, reportAckTimeout) {
				return errors.New("故障上报等待 C1 超时")
			}
			ch, err := b.advanceOrders(now)
			if err != nil {
				return err
			}
			portsChanged = ch
			bands, err := b.charging.UpdateBands(now)
			if err != nil {
				return err
			}
			if portsChanged || b.charging.IsCharging() {
				if err := b.checkpoint(); err != nil {
					return err
				}
			}
			if err := b.sendFaultReports(conn); err != nil {
				return err
			}
			for _, bf := range bands {
				if err := sendFrame(conn, bf); err != nil {
					return err
				}
			}

		case req := <-reqCh:
			eff, err := b.control(req, conn, true, period)
			if err != nil {
				return err
			}
			switch eff.kind {
			case effectChanged:
				if err := b.sendFaultReports(conn); err != nil {
					return err
				}
				portsChanged = eff.finished
				forcePortStatus = true
				hbTimer.Reset(0)
			case effectHeartbeat:
				forcePortStatus = true
				hbTimer.Reset(0)
			case effectStartedLocal:
				if err := b.sendLocalReports(conn, false); err != nil {
					return err
				}
				period = 15 * time.Second
				forcePortStatus = true
				hbTimer.Reset(0)
			case effectDisconnect:
				return errors.New("控制端主动断开设备连接")
			case effectRestart:
				if err := b.sendEndReports(conn); err != nil {
					return err
				}
				return errors.New("控制端复位，关闭当前连接")
			}
		}

		if portsChanged {
			if err := b.sendEndReports(conn); err != nil {
				return err
			}
			if b.charging.IsCharging() {
				period = 15 * time.Second
			} else {
				period = 60 * time.Second
			}
			hbTimer.Reset(0)
		}
		if once && confirmedHeartbeat && synchronizedTime {
			fmt.Println("DC589 注册、校时和心跳确认通过")
			return nil
		}
	}
}

func (b *board) control(req ControlRequest, conn net.Conn, online bool, period time.Duration) (controlEffect, error) {
	canSend := conn != nil
	now := time.Now()

	eff, userErr, fatalErr := b.evalControlEvent(req.Event, now, canSend, online)
	if fatalErr != nil {
		return controlEffect{}, fatalErr
	}
	if userErr != "" {
		select {
		case req.Reply <- ControlReply{ErrMsg: userErr}:
		default:
		}
		return controlEffect{kind: effectNone}, nil
	}

	if eff.kind == effectChanged ||
		eff.kind == effectPersist ||
		eff.kind == effectRestart ||
		eff.kind == effectStartedLocal ||
		(eff.kind == effectSendFrame && eff.persist) {
		if err := b.checkpoint(); err != nil {
			return controlEffect{}, err
		}
	}

	if eff.kind == effectSendFrame {
		if conn == nil {
			return controlEffect{}, errors.New("发送设备请求需要已注册连接")
		}
		if err := sendFrame(conn, eff.frame); err != nil {
			select {
			case req.Reply <- ControlReply{ErrMsg: "设备请求发送失败，结果未知"}:
			default:
			}
			return controlEffect{}, err
		}
		eff = controlEffect{kind: effectNone}
	}

	snap := b.charging.Snapshot(
		online && eff.kind != effectDisconnect && eff.kind != effectRestart,
		period,
		now,
		b.health.Sensors,
		&b.cards,
		b.settings,
	)
	if b.tui {
		logCopy := make([]string, len(b.log))
		copy(logCopy, b.log)
		snap.Terminal = TerminalStatus{
			BoardID: b.identity.BoardID,
			Starts:  len(b.charging.PendingStart),
			Ends:    len(b.charging.Pending),
			Faults:  b.health.Faults.TotalFrames(),
			Log:     logCopy,
		}
	}
	select {
	case req.Reply <- ControlReply{Snapshot: &snap}:
	default:
	}
	return eff, nil
}

func (b *board) evalControlEvent(ev ControlEvent, now time.Time, canSend, online bool) (controlEffect, string, error) {
	switch ev.Type {
	case "state":
		return controlEffect{kind: effectNone}, "", nil
	case "local-start":
		at := b.deviceTime(now)
		err := b.charging.StartLocal(LocalStart{
			Port:     ev.Port,
			Consumer: ev.Consumer,
			Card:     ev.Card,
			Quantity: ev.Quantity,
		}, now, at, b.settings)
		if err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		return controlEffect{kind: effectStartedLocal}, "", nil
	case "heartbeat":
		if !canSend {
			return controlEffect{}, "设备当前无法执行该操作", nil
		}
		return controlEffect{kind: effectHeartbeat}, "", nil
	case "request-time":
		if !canSend {
			return controlEffect{}, "设备当前无法执行该操作", nil
		}
		return controlEffect{kind: effectSendFrame, frame: dc589.TimeRequest()}, "", nil
	case "disconnect":
		if !online {
			return controlEffect{}, "设备当前无法执行该操作", nil
		}
		return controlEffect{kind: effectDisconnect}, "", nil
	case "restart":
		if !online {
			return controlEffect{}, "设备当前无法执行该操作", nil
		}
		if err := b.charging.Restart(now); err != nil {
			return controlEffect{}, "", err
		}
		return controlEffect{kind: effectRestart}, "", nil
	case "power":
		finished, err := b.charging.UpdatePort(ev.Port, now, func(p *PortReply) {
			p.PowerDeciwatts = ev.PowerDeciwatts
		})
		if err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		return controlEffect{kind: effectChanged, finished: finished}, "", nil
	case "plug", "unplug":
		connected := ev.Type == "plug"
		finished, err := b.charging.UpdatePort(ev.Port, now, func(p *PortReply) {
			p.Connected = connected
		})
		if err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		return controlEffect{kind: effectChanged, finished: finished}, "", nil
	case "fault":
		if ev.Code != 0 && ev.Code != 3 && ev.Code != 4 {
			return controlEffect{}, "端口故障码必须为 0、3 或 4", nil
		}
		finished, err := b.charging.UpdatePort(ev.Port, now, func(p *PortReply) {
			p.Fault = ev.Code
		})
		if err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		if err := b.queueFault(ev.Port, ev.Code); err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		return controlEffect{kind: effectChanged, finished: finished}, "", nil
	case "temperature":
		if ev.TemperatureC < -50 || ev.TemperatureC > 205 {
			return controlEffect{}, "温度必须为 -50 至 205 °C", nil
		}
		b.health.Sensors.TemperatureC = ev.TemperatureC
		code := b.health.Sensors.TemperatureFaultCode()
		if err := b.queueFault(0xff, code); err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		return controlEffect{kind: effectChanged, finished: false}, "", nil
	case "voltage":
		b.health.Sensors.VoltageV = ev.VoltageV
		return controlEffect{kind: effectChanged, finished: false}, "", nil
	case "smoke":
		b.health.Sensors.Smoke = ev.Code != 0
		var code uint8
		if ev.Code != 0 {
			code = 0xbb
		}
		if err := b.queueFault(0xff, code); err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		return controlEffect{kind: effectChanged, finished: false}, "", nil
	case "card":
		return b.placeCard(ev.Port, ev.Card, canSend)
	case "remove-card":
		ref, err := b.charging.PresentCardRef(ev.Port)
		if err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		if *ref == 0 {
			return controlEffect{kind: effectNone}, "", nil
		}
		*ref = 0
		return controlEffect{kind: effectPersist}, "", nil
	case "balance":
		if !canSend {
			return controlEffect{}, "设备尚未连接", nil
		}
		f, err := dc589.CardBalanceQuery(ev.Card)
		if err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		return controlEffect{kind: effectSendFrame, frame: f}, "", nil
	case "config":
		if ev.Config == nil {
			return controlEffect{}, "缺少 config 字段", nil
		}
		params, err := dc589.ParametersFromTable(*ev.Config)
		if err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		nextSettings := b.settings
		nextSettings.Parameters = params
		finished, err := b.applySettings(nextSettings, now)
		if err != nil {
			return controlEffect{}, "", err
		}
		if finished {
			return controlEffect{kind: effectChanged, finished: true}, "", nil
		}
		return controlEffect{kind: effectPersist}, "", nil
	case "request-config":
		if !canSend {
			return controlEffect{}, "设备尚未连接", nil
		}
		return controlEffect{kind: effectSendFrame, frame: dc589.ConfigRequest()}, "", nil
	default:
		return controlEffect{}, fmt.Sprintf("未知控制事件 %q", ev.Type), nil
	}
}

func (b *board) logEvent(msg string) {
	if !b.tui {
		return
	}
	if len(b.log) >= 200 {
		b.log = append([]string(nil), b.log[1:]...)
	}
	b.log = append(b.log, msg)
}

func (b *board) deviceTime(now time.Time) time.Time {
	if b.hasClock {
		delta := now.Sub(b.clockMono)
		if delta < 0 {
			delta = 0
		}
		secs := int64(delta / time.Second)
		return b.clockWall.Add(time.Duration(secs) * time.Second)
	}
	return time.Now().UTC().Truncate(time.Second)
}

func (b *board) advanceOrders(now time.Time) (bool, error) {
	finished, err := b.charging.CompleteDue(now)
	if err != nil {
		return false, err
	}
	if b.charging.Scenario == ScenarioFault {
		ports, err := b.charging.InjectFaults(now, b.faultAfter)
		if err != nil {
			return false, err
		}
		if len(ports) > 0 {
			finished = true
		}
		for _, port := range ports {
			if err := b.queueFault(port, 0x35); err != nil {
				return false, errors.New(err.Error())
			}
		}
	}
	return finished, nil
}

func (b *board) applySettings(next Settings, now time.Time) (bool, error) {
	finished, err := b.charging.Configure(next, now)
	if err != nil {
		return false, err
	}
	b.settings = next
	b.settings.Apply(&b.health.Sensors, &b.cards)
	return finished, nil
}

func (b *board) placeCard(port uint8, card uint32, online bool) (controlEffect, string, error) {
	frame, err := dc589.CardSwipe(port, card, b.cards.DebitTenths)
	if err != nil {
		return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
	}
	present, err := b.charging.PresentCardRef(port)
	if err != nil {
		return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
	}
	if *present == card {
		return controlEffect{kind: effectNone}, "", nil
	}
	if *present != 0 {
		return controlEffect{}, "请先移走当前卡片", nil
	}
	if !online {
		return controlEffect{}, "设备尚未连接", nil
	}
	*present = card
	return controlEffect{kind: effectSendFrame, frame: frame, persist: true}, "", nil
}

func (b *board) queueFault(port, code uint8) error {
	if code == 0 {
		return nil
	}
	s := b.health.Sensors
	frame, err := dc589.FaultReport(port, code, s.TemperatureC, s.VoltageV)
	if err != nil {
		return err
	}
	return b.health.Faults.Push(frame)
}

func (b *board) checkpoint() error {
	if b.stateFile == nil {
		return nil
	}
	snap, err := CaptureBoard(b.identity, b.charging, &b.health, &b.cards, b.settings, time.Now(), time.Now().UTC())
	if err != nil {
		return err
	}
	return b.stateFile.Save(snap)
}

func (b *board) sendEndReports(conn net.Conn) error {
	for _, port := range b.charging.sortedPendingPorts() {
		report := b.charging.Pending[port]
		if report.SentAt == nil {
			if err := sendFrame(conn, report.Frame); err != nil {
				return err
			}
			now := time.Now()
			report.SentAt = &now
		}
	}
	return nil
}

func (b *board) sendLocalReports(conn net.Conn, retry bool) error {
	for _, port := range b.charging.sortedPendingStartPorts() {
		report := b.charging.PendingStart[port]
		if report.SentAt == nil || (retry && time.Since(*report.SentAt) >= reportAckTimeout) {
			if err := sendFrame(conn, report.Frame); err != nil {
				return err
			}
			now := time.Now()
			report.SentAt = &now
		}
	}
	return nil
}

func (b *board) sendFaultReports(conn net.Conn) error {
	ports := make([]uint8, 0, len(b.health.Faults.Queues))
	for p := range b.health.Faults.Queues {
		ports = append(ports, p)
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i] < ports[j] })
	for _, port := range ports {
		q := b.health.Faults.Queues[port]
		if q.SentAt == nil && len(q.Frames) > 0 {
			if err := sendFrame(conn, q.Frames[0]); err != nil {
				return err
			}
			now := time.Now()
			q.SentAt = &now
		}
	}
	return nil
}

func readNextFrame(r *bufio.Reader, buf *bytes.Buffer) (dc589.Frame, error) {
	chunk := make([]byte, 1024)
	for {
		if frame, ok, err := dc589.DecodeNextFrame(buf); err != nil {
			return dc589.Frame{}, fmt.Errorf("读取 DC589 帧失败: %w", err)
		} else if ok {
			return frame, nil
		}
		n, err := r.Read(chunk)
		if n > 0 {
			buf.Write(chunk[:n])
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return dc589.Frame{}, errors.New("网关已断开")
			}
			return dc589.Frame{}, fmt.Errorf("读取 DC589 帧失败: %w", err)
		}
	}
}

func sendFrame(conn net.Conn, frame dc589.Frame) error {
	raw, err := dc589.Encode(frame)
	if err != nil {
		return err
	}
	if err := conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return err
	}
	for len(raw) > 0 {
		n, err := conn.Write(raw)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return fmt.Errorf("发送 DC589 帧超时: %w", err)
			}
			return fmt.Errorf("发送 DC589 帧失败: %w", err)
		}
		raw = raw[n:]
	}
	return conn.SetWriteDeadline(time.Time{})
}
