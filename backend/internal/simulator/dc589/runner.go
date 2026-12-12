package dc589

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"wattharbor/internal/protocol/dc589"
)

const (
	connectTimeout   = 5 * time.Second
	writeTimeout     = 10 * time.Second
	reportAckTimeout = 15 * time.Second
	maxLogEntries    = 300
)

// Options 保存单台 DC589 模拟器的全部配置参数。
type Options struct {
	Gateway               string `json:"gateway"`
	BoardID               string `json:"board_id"`
	HardwareVersion       string `json:"hardware_version"`
	SoftwareID            string `json:"software_id"`
	SoftwareVersion       uint16 `json:"software_version"`
	ModuleID              string `json:"module_id"`
	SIM                   string `json:"sim"`
	Signal                uint8  `json:"signal"`
	Ports                 uint8  `json:"ports"`
	HeartbeatSeconds      uint16 `json:"heartbeat_seconds"`
	Scenario              string `json:"scenario"`
	ReconnectAfterSeconds uint16 `json:"reconnect_after_seconds"`
	FaultAfterSeconds     uint16 `json:"fault_after_seconds"`
	PowerDeciwatts        uint16 `json:"power_deciwatts"`
}

// DefaultOptions 返回与原开发设备一致的 DC589 默认配置。
func DefaultOptions() Options {
	return Options{
		Gateway:               "127.0.0.1:9100",
		BoardID:               "5348240514082652",
		HardwareVersion:       "SH10HP01",
		SoftwareID:            "DC589SW1",
		SoftwareVersion:       107,
		ModuleID:              "1234567812345678",
		SIM:                   "89860000000000000001",
		Signal:                4,
		Ports:                 2,
		HeartbeatSeconds:      60,
		Scenario:              string(ScenarioByEnergy),
		ReconnectAfterSeconds: 3,
		FaultAfterSeconds:     5,
		PowerDeciwatts:        1500,
	}
}

// Validate 校验单台 DC589 模拟器配置合法性，并按协议规则验证身份字段编码。
func (o Options) Validate() error {
	if strings.TrimSpace(o.Gateway) == "" {
		return errors.New("Gateway 地址不能为空")
	}
	if _, err := ParseScenario(o.Scenario); err != nil {
		return err
	}
	if o.Ports < 1 || o.Ports > dc589.MaxPortCount {
		return fmt.Errorf("端口数必须在 1 至 %d 之间: %d", dc589.MaxPortCount, o.Ports)
	}
	if o.HeartbeatSeconds < 1 {
		return errors.New("心跳间隔必须大于等于 1 秒")
	}
	if o.ReconnectAfterSeconds < 1 {
		return errors.New("重连等待时间必须大于等于 1 秒")
	}
	if o.FaultAfterSeconds < 1 {
		return errors.New("故障延迟时间必须大于等于 1 秒")
	}
	if o.PowerDeciwatts < 1 {
		return errors.New("默认充电功率必须大于等于 1 (0.1W)")
	}
	id := Identity{
		BoardID:         o.BoardID,
		HardwareVersion: o.HardwareVersion,
		SoftwareID:      o.SoftwareID,
		SoftwareVersion: o.SoftwareVersion,
		ModuleID:        o.ModuleID,
		SIM:             o.SIM,
		Signal:          o.Signal,
	}
	if _, err := dc589.Register(id.Wire()); err != nil {
		return err
	}
	if _, err := dc589.IdleHeartbeat(id.Wire(), nil); err != nil {
		return err
	}
	return nil
}

// LogEntry 表示单条模拟器运行事件或原始 DC589 收发帧日志。
type LogEntry struct {
	Seq     uint64 `json:"seq"`
	Time    string `json:"time"`
	Kind    string `json:"kind"` // event | tx | rx
	Command string `json:"command,omitempty"`
	Summary string `json:"summary"`
	Hex     string `json:"hex,omitempty"`
}

// Instance 管理单台 DC589 模拟器的内存状态、TCP 连接生命周期、日志环形缓冲及实时快照。
type Instance struct {
	mu       sync.Mutex
	opts     Options
	board    *board
	running  bool
	cancel   context.CancelFunc
	doneCh   chan struct{}
	input    chan ControlRequest
	onChange func()

	snapMu sync.RWMutex
	snap   Snapshot

	logMu   sync.Mutex
	logs    []LogEntry
	nextSeq uint64
}

// NewInstance 根据配置创建处于未启动状态的 DC589 模拟器实例。
func NewInstance(opts Options, onChange func()) (*Instance, error) {
	opts.Gateway = strings.TrimSpace(opts.Gateway)
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	inst := &Instance{
		opts:     opts,
		onChange: onChange,
	}
	b, err := newBoard(opts, inst.recordEvent, inst.recordFrame)
	if err != nil {
		return nil, err
	}
	inst.board = b
	inst.setSnapshot(b.snapshot(false, b.heartbeatPeriod, time.Now()))
	inst.recordEvent("模拟器已创建（待启动）")
	return inst, nil
}

// Start 在独立后台协程启动模拟器连接与主循环（若已在运行则幂等返回）。
func (inst *Instance) Start(parent context.Context) error {
	inst.mu.Lock()
	if inst.running {
		inst.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(parent)
	doneCh := make(chan struct{})
	input := make(chan ControlRequest, 32)
	inst.running = true
	inst.cancel = cancel
	inst.doneCh = doneCh
	inst.input = input
	inst.board.online = false
	inst.board.registered = false
	inst.board.timeSynced = false
	inst.board.heartbeatConfirmed = false
	inst.board.lastError = ""
	gateway := inst.opts.Gateway
	b := inst.board
	inst.setSnapshot(b.snapshot(false, b.heartbeatPeriod, time.Now()))
	inst.mu.Unlock()

	inst.recordEvent(fmt.Sprintf("正在连接网关 %s", gateway))
	inst.notify()

	go func() {
		defer func() {
			b.online = false
			b.registered = false
			b.timeSynced = false
			b.heartbeatConfirmed = false
			if b.lastError == "" {
				b.lastError = "已手动停止"
			}
			inst.setSnapshot(b.snapshot(false, b.heartbeatPeriod, time.Now()))

			inst.mu.Lock()
			inst.running = false
			inst.cancel = nil
			inst.input = nil
			close(doneCh)
			inst.mu.Unlock()

			inst.recordEvent("模拟器已停止")
			inst.notify()
		}()

		err := inst.runRecover(runCtx, b, gateway, input)
		if err != nil && runCtx.Err() == nil {
			b.lastError = err.Error()
			inst.recordEvent("运行异常退出：" + err.Error())
		}
	}()
	return nil
}

// Stop 取消运行上下文并等待内部连接协程完全退出。
func (inst *Instance) Stop() {
	inst.mu.Lock()
	if !inst.running {
		inst.mu.Unlock()
		return
	}
	cancel := inst.cancel
	done := inst.doneCh
	inst.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// Running 返回模拟器当前是否处于运行状态。
func (inst *Instance) Running() bool {
	inst.mu.Lock()
	defer inst.mu.Unlock()
	return inst.running
}

// Options 返回当前实例生效的配置副本。
func (inst *Instance) Options() Options {
	inst.mu.Lock()
	defer inst.mu.Unlock()
	return inst.opts
}

// Snapshot 并发安全地返回当前最新状态快照。
func (inst *Instance) Snapshot() Snapshot {
	inst.snapMu.RLock()
	snap := inst.snap
	inst.snapMu.RUnlock()
	return snap
}

// Logs 返回当前环形日志副本；includeFrames 为 false 时过滤原始 TX/RX 帧。
func (inst *Instance) Logs(includeFrames bool) []LogEntry {
	inst.logMu.Lock()
	defer inst.logMu.Unlock()
	out := make([]LogEntry, 0, len(inst.logs))
	for _, item := range inst.logs {
		if !includeFrames && (item.Kind == "tx" || item.Kind == "rx") {
			continue
		}
		out = append(out, item)
	}
	return out
}

// ClearLogs 清空当前实例的环形日志缓存。
func (inst *Instance) ClearLogs() {
	inst.logMu.Lock()
	inst.logs = nil
	inst.logMu.Unlock()
	inst.notify()
}

// Control 向模拟器投递控制事件（运行中走事件队列串行执行，停止态直接本地安全处理）。
func (inst *Instance) Control(ctx context.Context, ev ControlEvent) (*Snapshot, string, bool) {
	inst.mu.Lock()
	if inst.running {
		input := inst.input
		done := inst.doneCh
		inst.mu.Unlock()
		return ExecuteControl(ctx, input, done, ev)
	}

	replyCh := make(chan ControlReply, 1)
	_, err := inst.board.control(ControlRequest{Event: ev, Reply: replyCh}, nil, false, inst.board.heartbeatPeriod, inst.onBoardSnapshot)
	inst.mu.Unlock()
	if err != nil {
		return nil, err.Error(), true
	}
	res := <-replyCh
	if res.Snapshot != nil {
		inst.setSnapshot(*res.Snapshot)
		inst.notify()
	}
	return res.Snapshot, res.ErrMsg, true
}

// ApplyRuntimeUpdate 在不中断 TCP 连接的前提下热更新运行期参数（场景、心跳、重连延迟、故障延迟、默认功率）。
func (inst *Instance) ApplyRuntimeUpdate(ctx context.Context, next Options, applyPowerToPorts bool) error {
	if err := next.Validate(); err != nil {
		return err
	}
	ev := ControlEvent{
		Type:                  "runtime-tuning",
		Scenario:              &next.Scenario,
		HeartbeatSeconds:      &next.HeartbeatSeconds,
		ReconnectAfterSeconds: &next.ReconnectAfterSeconds,
		FaultAfterSeconds:     &next.FaultAfterSeconds,
		DefaultPowerDeciwatts: &next.PowerDeciwatts,
		ApplyPowerToPorts:     applyPowerToPorts,
	}
	_, errMsg, ok := inst.Control(ctx, ev)
	if !ok {
		return errors.New("模拟器控制通道暂不可用")
	}
	if errMsg != "" {
		return errors.New(errMsg)
	}

	inst.mu.Lock()
	inst.opts.Scenario = next.Scenario
	inst.opts.HeartbeatSeconds = next.HeartbeatSeconds
	inst.opts.ReconnectAfterSeconds = next.ReconnectAfterSeconds
	inst.opts.FaultAfterSeconds = next.FaultAfterSeconds
	inst.opts.PowerDeciwatts = next.PowerDeciwatts
	inst.mu.Unlock()
	return nil
}

func (inst *Instance) setSnapshot(s Snapshot) {
	inst.snapMu.Lock()
	inst.snap = s
	inst.snapMu.Unlock()
}

func (inst *Instance) onBoardSnapshot(s Snapshot) {
	inst.setSnapshot(s)
	inst.notify()
}

func (inst *Instance) notify() {
	if inst.onChange != nil {
		inst.onChange()
	}
}

func (inst *Instance) recordEvent(msg string) {
	inst.appendLog(LogEntry{
		Kind:    "event",
		Summary: msg,
	})
}

func (inst *Instance) recordFrame(kind string, frame dc589.Frame, raw []byte, summary string) {
	inst.appendLog(LogEntry{
		Kind:    kind,
		Command: commandLabel(frame.Command),
		Summary: summary,
		Hex:     formatHex(raw),
	})
}

func (inst *Instance) appendLog(entry LogEntry) {
	inst.logMu.Lock()
	inst.nextSeq++
	entry.Seq = inst.nextSeq
	entry.Time = time.Now().Format("15:04:05.000")
	if len(inst.logs) >= maxLogEntries {
		copy(inst.logs, inst.logs[1:])
		inst.logs[len(inst.logs)-1] = entry
	} else {
		inst.logs = append(inst.logs, entry)
	}
	inst.logMu.Unlock()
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
	effectTuning
)

type controlEffect struct {
	kind     controlEffectKind
	finished bool
	frame    dc589.Frame
}

type board struct {
	identity           Identity
	registration       dc589.Frame
	heartbeat          dc589.Frame
	heartbeatPeriod    time.Duration
	reconnectAfter     time.Duration
	faultAfter         time.Duration
	defaultPower       uint16
	hasClock           bool
	clockWall          time.Time
	clockMono          time.Time
	online             bool
	registered         bool
	timeSynced         bool
	heartbeatConfirmed bool
	lastError          string
	charging           *Charging
	health             Health
	cards              Cards
	settings           Settings
	logEvent           func(string)
	logFrame           func(kind string, frame dc589.Frame, raw []byte, summary string)
}

func newBoard(
	args Options,
	logEvent func(string),
	logFrame func(string, dc589.Frame, []byte, string),
) (*board, error) {
	scenario, err := ParseScenario(args.Scenario)
	if err != nil {
		return nil, err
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
	regFrame, err := dc589.Register(identity.Wire())
	if err != nil {
		return nil, err
	}
	hbFrame, err := dc589.IdleHeartbeat(identity.Wire(), nil)
	if err != nil {
		return nil, err
	}

	return &board{
		identity:        identity,
		registration:    regFrame,
		heartbeat:       hbFrame,
		heartbeatPeriod: time.Duration(args.HeartbeatSeconds) * time.Second,
		reconnectAfter:  time.Duration(args.ReconnectAfterSeconds) * time.Second,
		faultAfter:      time.Duration(args.FaultAfterSeconds) * time.Second,
		defaultPower:    args.PowerDeciwatts,
		charging:        charging,
		health:          DefaultHealth(),
		cards:           DefaultCards(),
		settings:        DefaultSettings(),
		logEvent:        logEvent,
		logFrame:        logFrame,
	}, nil
}

func (b *board) snapshot(online bool, period time.Duration, now time.Time) Snapshot {
	snap := b.charging.Snapshot(online, period, now, b.health.Sensors, &b.cards, b.settings)
	snap.Registered = b.registered
	snap.TimeSynced = b.timeSynced
	snap.HeartbeatConfirmed = b.heartbeatConfirmed
	snap.LastError = b.lastError
	snap.ReconnectAfterSeconds = uint16(b.reconnectAfter / time.Second)
	snap.FaultAfterSeconds = uint16(b.faultAfter / time.Second)
	snap.DefaultPowerDeciwatts = b.defaultPower
	snap.PendingFaults = b.health.Faults.TotalFrames()
	return snap
}

func (inst *Instance) runRecover(ctx context.Context, b *board, gateway string, input <-chan ControlRequest) error {
	for {
		err := inst.connect(ctx, b, gateway, input)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return nil //nolint:nilerr // 上下文取消时主动退出重连循环
		}

		b.online = false
		b.registered = false
		b.timeSynced = false
		b.heartbeatConfirmed = false
		b.lastError = err.Error()
		inst.onBoardSnapshot(b.snapshot(false, b.heartbeatPeriod, time.Now()))
		inst.recordEvent(fmt.Sprintf("%d 秒后重连 · %v", int(b.reconnectAfter/time.Second), err))

		delay := time.NewTimer(b.reconnectAfter)
		var meter *time.Ticker
		var meterCh <-chan time.Time
		if b.charging.IsCharging() {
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
				eff, cerr := b.control(req, nil, false, b.heartbeatPeriod, inst.onBoardSnapshot)
				if cerr != nil {
					delay.Stop()
					if meter != nil {
						meter.Stop()
					}
					return cerr
				}
				if eff.kind == effectTuning {
					delay.Reset(b.reconnectAfter)
				}
				if b.charging.IsCharging() && meter == nil {
					meter = time.NewTicker(time.Second)
					meterCh = meter.C
				}
			case <-meterCh:
				if _, aerr := b.advanceOrders(time.Now()); aerr != nil {
					delay.Stop()
					meter.Stop()
					return aerr
				}
				inst.onBoardSnapshot(b.snapshot(false, b.heartbeatPeriod, time.Now()))
			}
		}
	}
}

func (inst *Instance) connect(ctx context.Context, b *board, gateway string, input <-chan ControlRequest) error {
	dialer := net.Dialer{Timeout: connectTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", gateway)
	if err != nil {
		return fmt.Errorf("连接网关失败: %w", err)
	}
	defer func() { _ = conn.Close() }()

	stopClose := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopClose()

	if err := b.sendFrame(conn, b.registration, fmt.Sprintf("board=%s ports=%d", b.identity.BoardID, len(b.charging.Ports))); err != nil {
		return err
	}
	if err := conn.SetReadDeadline(time.Now().Add(connectTimeout)); err != nil {
		return err
	}
	reader := bufio.NewReader(conn)
	var readBuf bytes.Buffer
	regResp, rawReg, err := readNextFrameRaw(reader, &readBuf)
	if err != nil {
		return fmt.Errorf("注册应答失败: %w", err)
	}
	b.recordRx(regResp, rawReg, "注册应答")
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
	b.online = true
	b.registered = true
	b.timeSynced = false
	b.heartbeatConfirmed = false
	b.lastError = ""
	inst.recordEvent(fmt.Sprintf("已注册 · 平台时间 %s", regReply.ServerTime.Format(time.RFC3339)))
	inst.onBoardSnapshot(b.snapshot(true, b.heartbeatPeriod, time.Now()))

	if err := b.sendFrame(conn, dc589.TimeRequest(), "请求平台校时"); err != nil {
		return err
	}

	if b.charging.Scenario == ScenarioSilent {
		for {
			select {
			case <-ctx.Done():
				return nil
			case req := <-input:
				eff, cerr := b.control(req, nil, true, b.heartbeatPeriod, inst.onBoardSnapshot)
				if cerr != nil {
					return cerr
				}
				if eff.kind == effectDisconnect || eff.kind == effectRestart {
					return errors.New("主动结束静默会话")
				}
				if eff.kind == effectTuning && b.charging.Scenario != ScenarioSilent {
					return errors.New("退出静默场景并重新建立会话")
				}
			}
		}
	}

	if _, err := b.advanceOrders(time.Now()); err != nil {
		return err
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

	type incomingFrame struct {
		frame dc589.Frame
		raw   []byte
	}
	frameCh := make(chan incomingFrame, 16)
	readErrCh := make(chan error, 1)
	go func() {
		for {
			f, raw, rerr := readNextFrameRaw(reader, &readBuf)
			if rerr != nil {
				readErrCh <- rerr
				return
			}
			select {
			case frameCh <- incomingFrame{frame: f, raw: raw}:
			case <-ctx.Done():
				return
			}
		}
	}()

	period := b.heartbeatPeriod
	portStatus := false
	forcePortStatus := false
	unacknowledged := 0

	hbTimer := time.NewTimer(period)
	defer hbTimer.Stop()

	meterTicker := time.NewTicker(time.Second)
	defer meterTicker.Stop()

	var reconnectTimer *time.Timer
	var reconnectCh <-chan time.Time
	if b.charging.Scenario == ScenarioReconnect {
		reconnectTimer = time.NewTimer(b.reconnectAfter)
		reconnectCh = reconnectTimer.C
	}
	defer func() {
		if reconnectTimer != nil {
			reconnectTimer.Stop()
		}
	}()

	for {
		portsChanged := false
		stateChanged := false

		select {
		case <-ctx.Done():
			return nil
		case <-reconnectCh:
			return errors.New("重连场景主动断开设备连接")
		case rerr := <-readErrCh:
			return rerr
		case pkt := <-frameCh:
			frame := pkt.frame
			b.recordRx(frame, pkt.raw, describeRxFrame(frame))
			switch {
			case frame.Command == dc589.CmdRemoteControl:
				cmd, err := dc589.ParseRemoteControl(frame)
				if err != nil {
					b.logEvent(fmt.Sprintf("忽略无效 A2 远程控制报文: %v", err))
					continue
				}
				switch cmd.Action {
				case dc589.RemoteControlReset:
					b.logEvent("收到平台 A2 复位指令")
				case dc589.RemoteControlUpgradeMode1, dc589.RemoteControlUpgradeMode2:
					mode := 1
					if cmd.Action == dc589.RemoteControlUpgradeMode2 {
						mode = 2
					}
					if cmd.UseNewUpgradeID {
						b.logEvent(fmt.Sprintf("收到平台 A2 版本更新模式 %d（升级 ID=%s）", mode, cmd.UpgradeID))
					} else {
						b.logEvent(fmt.Sprintf("收到平台 A2 版本更新模式 %d", mode))
					}
				}
				if err := b.charging.Restart(time.Now()); err != nil {
					return err
				}
				if err := b.sendEndReports(conn); err != nil {
					return err
				}
				return fmt.Errorf("收到 A2 远程控制（action=0x%02x），关闭当前连接", cmd.Action)

			case frame.Command == dc589.CmdAllPortsQuery:
				states, meters := b.charging.Telemetry(time.Now())
				replies, err := dc589.AllPortsReply(frame, b.health.Sensors.Telemetry(), states, meters)
				if err != nil {
					return err
				}
				for _, reply := range replies {
					if err := b.sendFrame(conn, reply, "全端口状态应答"); err != nil {
						return err
					}
				}

			case frame.Command == dc589.CmdSinglePortQuery:
				if len(frame.Data) == 1 {
					reply, err := b.charging.PortReport(frame.Session, frame.Data[0], time.Now(), b.cards.DebitTenths)
					if err != nil {
						return err
					}
					if err := b.sendFrame(conn, reply, fmt.Sprintf("端口 %d 状态应答", frame.Data[0])); err != nil {
						return err
					}
				}

			case frame.Command == dc589.CmdHeartbeatSetting:
				setting, err := dc589.ParseHeartbeatSetting(frame)
				if err != nil {
					return err
				}
				if err := b.sendFrame(conn, dc589.HeartbeatSettingReply(frame.Session, setting), fmt.Sprintf("周期=%ds", setting.Seconds)); err != nil {
					return err
				}
				if setting.Seconds != 0 {
					period = time.Duration(setting.Seconds) * time.Second
					portStatus = setting.PortStatus
					hbTimer.Reset(0)
					stateChanged = true
				}

			case frame.Command == dc589.CmdHeartbeatAck:
				if frame.Session != ([6]byte{}) {
					return errors.New("A5 会话号不匹配")
				}
				if err := dc589.ParseHeartbeatAck(frame); err != nil {
					return err
				}
				if unacknowledged > 0 && !b.heartbeatConfirmed {
					b.heartbeatConfirmed = true
					stateChanged = true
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
				b.timeSynced = true
				b.logEvent("已采用平台校时")
				stateChanged = true

			case frame.Command == dc589.CmdStartCharge:
				now := time.Now()
				at := b.deviceTime(now)
				reply, changed := b.charging.Start(frame, now, at)
				if changed {
					b.logEvent(fmt.Sprintf("端口 %d 已启动充电", reply.Data[1]))
					inst.setSnapshot(b.snapshot(true, period, now))
				}
				if err := b.sendFrame(conn, reply, fmt.Sprintf("port=%d code=%d", reply.Data[1], reply.Data[0])); err != nil {
					return err
				}
				portsChanged = changed
				stateChanged = true

			case frame.Command == dc589.CmdStopCharge:
				now := time.Now()
				reply, changed, err := b.charging.Stop(frame, now)
				if err != nil {
					return err
				}
				if changed {
					b.logEvent(fmt.Sprintf("端口 %d 已停机", reply.Data[1]))
					inst.setSnapshot(b.snapshot(true, period, now))
				}
				if err := b.sendFrame(conn, reply, fmt.Sprintf("port=%d code=%d", reply.Data[1], reply.Data[0])); err != nil {
					return err
				}
				portsChanged = changed
				stateChanged = true

			case frame.Command == dc589.CmdChargeEndAck:
				if b.charging.Acknowledge(frame) {
					stateChanged = true
				}

			case frame.Command == dc589.CmdLocalStartAck:
				if b.charging.AcknowledgeLocal(frame) {
					stateChanged = true
				}

			case frame.Command == dc589.CmdFaultAck:
				if b.health.Faults.Acknowledge(frame) {
					if err := b.sendFaultReports(conn); err != nil {
						return err
					}
					forcePortStatus = true
					hbTimer.Reset(0)
					stateChanged = true
				}

			case frame.Command == dc589.CmdCardDenied || frame.Command == dc589.CmdCardBalanceReply:
				if reply, err := dc589.ParseCardStatusReply(frame); err == nil {
					b.cards.Record(reply)
					stateChanged = true
				}

			case frame.Command == dc589.CmdSetConfig:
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
					stateChanged = true
					b.logEvent("已应用平台下发 C3 主板参数表")
				}
				if err := b.sendFrame(conn, dc589.ConfigAck(frame.Session, code), fmt.Sprintf("code=%d", code)); err != nil {
					return err
				}

			case frame.Command == dc589.CmdReadConfig:
				if report, ok := dc589.ConfigReport(frame, b.settings.Parameters); ok {
					if err := b.sendFrame(conn, report, "上报主板参数表"); err != nil {
						return err
					}
				}

			case frame.Command == dc589.CmdPowerControl:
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
					stateChanged = true
					b.logEvent(fmt.Sprintf("平台调整 E0 移除检测功率为 %.1f W", float64(*setting)/10.0))
				}
				if err := b.sendFrame(conn, reply, "E0 功率控制应答"); err != nil {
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
					if err := b.sendFrame(conn, hb, fmt.Sprintf("扩展心跳 %dV %d°C 充电口=%d", b.health.Sensors.VoltageV, b.health.Sensors.TemperatureC, len(meters))); err != nil {
						return err
					}
				}
				forcePortStatus = false
			} else {
				if err := b.sendFrame(conn, b.heartbeat, "短心跳"); err != nil {
					return err
				}
			}
			unacknowledged++
			if err := b.sendLocalReports(conn, true); err != nil {
				return err
			}
			hbTimer.Reset(period)

		case <-meterTicker.C:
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
			if ch {
				inst.setSnapshot(b.snapshot(true, period, now))
			}
			bands, err := b.charging.UpdateBands(now)
			if err != nil {
				return err
			}
			if err := b.sendFaultReports(conn); err != nil {
				return err
			}
			for _, bf := range bands {
				if err := b.sendFrame(conn, bf, "功率档位变化上报"); err != nil {
					return err
				}
			}
			if portsChanged || b.charging.IsCharging() || len(bands) > 0 {
				stateChanged = true
			}

		case req := <-input:
			eff, err := b.control(req, conn, true, period, inst.onBoardSnapshot)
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
			case effectTuning:
				period = b.heartbeatPeriod
				if b.charging.Scenario == ScenarioSilent {
					return errors.New("切换为静默场景，重建会话")
				}
				if b.charging.Scenario == ScenarioReconnect {
					if reconnectTimer != nil {
						reconnectTimer.Stop()
					}
					reconnectTimer = time.NewTimer(b.reconnectAfter)
					reconnectCh = reconnectTimer.C
				} else if reconnectTimer != nil {
					reconnectTimer.Stop()
					reconnectTimer = nil
					reconnectCh = nil
				}
				portsChanged = eff.finished
				forcePortStatus = true
				hbTimer.Reset(0)
				stateChanged = true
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
				period = b.heartbeatPeriod
			}
			hbTimer.Reset(0)
			stateChanged = true
		}

		if stateChanged {
			inst.onBoardSnapshot(b.snapshot(true, period, time.Now()))
		}
	}
}

func (b *board) control(
	req ControlRequest,
	conn net.Conn,
	online bool,
	period time.Duration,
	onSnap func(Snapshot),
) (controlEffect, error) {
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

	if eff.kind == effectSendFrame {
		if conn == nil {
			return controlEffect{}, errors.New("发送设备请求需要已注册连接")
		}
		if err := b.sendFrame(conn, eff.frame, "控制端触发设备请求"); err != nil {
			select {
			case req.Reply <- ControlReply{ErrMsg: "设备请求发送失败，结果未知"}:
			default:
			}
			return controlEffect{}, err
		}
		eff = controlEffect{kind: effectNone}
	}

	snap := b.snapshot(online && eff.kind != effectDisconnect && eff.kind != effectRestart, period, now)
	if onSnap != nil {
		onSnap(snap)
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
		b.logEvent(fmt.Sprintf("端口 %d 触发本地启动 (consumer=%d)", ev.Port, ev.Consumer))
		return controlEffect{kind: effectStartedLocal}, "", nil
	case "heartbeat":
		if !canSend {
			return controlEffect{}, "设备当前未在线，无法发送心跳", nil
		}
		b.logEvent("手动触发立即心跳上报")
		return controlEffect{kind: effectHeartbeat}, "", nil
	case "request-time":
		if !canSend {
			return controlEffect{}, "设备当前未在线，无法请求校时", nil
		}
		return controlEffect{kind: effectSendFrame, frame: dc589.TimeRequest()}, "", nil
	case "disconnect":
		if !online {
			return controlEffect{}, "设备当前未在线，无法断开连接", nil
		}
		b.logEvent("控制端主动断开当前连接")
		return controlEffect{kind: effectDisconnect}, "", nil
	case "restart":
		if !online {
			return controlEffect{}, "设备当前未在线，无法复位重连", nil
		}
		if err := b.charging.Restart(now); err != nil {
			return controlEffect{}, "", err
		}
		b.logEvent("控制端触发设备复位")
		return controlEffect{kind: effectRestart}, "", nil
	case "power":
		finished, err := b.charging.UpdatePort(ev.Port, now, func(p *PortReply) {
			p.PowerDeciwatts = ev.PowerDeciwatts
		})
		if err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		b.logEvent(fmt.Sprintf("端口 %d 功率设为 %.1f W", ev.Port, float64(ev.PowerDeciwatts)/10.0))
		return controlEffect{kind: effectChanged, finished: finished}, "", nil
	case "plug", "unplug":
		connected := ev.Type == "plug"
		finished, err := b.charging.UpdatePort(ev.Port, now, func(p *PortReply) {
			p.Connected = connected
		})
		if err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		if connected {
			b.logEvent(fmt.Sprintf("端口 %d 已插入", ev.Port))
		} else {
			b.logEvent(fmt.Sprintf("端口 %d 已拔出", ev.Port))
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
		b.logEvent(fmt.Sprintf("端口 %d 故障码设为 %d", ev.Port, ev.Code))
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
		b.logEvent(fmt.Sprintf("温度调整为 %d °C", ev.TemperatureC))
		return controlEffect{kind: effectChanged, finished: false}, "", nil
	case "voltage":
		b.health.Sensors.VoltageV = ev.VoltageV
		b.logEvent(fmt.Sprintf("电压调整为 %d V", ev.VoltageV))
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
		if ev.Code != 0 {
			b.logEvent("触发烟感报警 (0xBB)")
		} else {
			b.logEvent("解除烟感报警")
		}
		return controlEffect{kind: effectChanged, finished: false}, "", nil
	case "card":
		eff, msg, err := b.placeCard(ev.Port, ev.Card, canSend)
		if msg == "" && err == nil && eff.kind == effectSendFrame {
			b.logEvent(fmt.Sprintf("端口 %d 刷卡 #%d", ev.Port, ev.Card))
		}
		return eff, msg, err
	case "remove-card":
		ref, err := b.charging.PresentCardRef(ev.Port)
		if err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		if *ref == 0 {
			return controlEffect{kind: effectNone}, "", nil
		}
		*ref = 0
		b.logEvent(fmt.Sprintf("端口 %d 已移卡", ev.Port))
		return controlEffect{kind: effectPersist}, "", nil
	case "balance":
		if !canSend {
			return controlEffect{}, "设备尚未连接，无法查询卡余额", nil
		}
		f, err := dc589.CardBalanceQuery(ev.Card)
		if err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		b.logEvent(fmt.Sprintf("查询卡 #%d 余额 (D0)", ev.Card))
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
		b.logEvent("已更新主板五档参数表")
		if finished {
			return controlEffect{kind: effectChanged, finished: true}, "", nil
		}
		return controlEffect{kind: effectPersist}, "", nil
	case "remove-power":
		if ev.RemovePowerDeciwatts == dc589.PowerControlFailure {
			return controlEffect{}, "移除检测功率不能使用失败标记", nil
		}
		nextSettings := b.settings
		nextSettings.RemovePowerDeciwatts = ev.RemovePowerDeciwatts
		finished, err := b.applySettings(nextSettings, now)
		if err != nil {
			return controlEffect{}, "", err
		}
		b.logEvent(fmt.Sprintf("E0 移除检测功率设为 %.1f W", float64(ev.RemovePowerDeciwatts)/10.0))
		if finished {
			return controlEffect{kind: effectChanged, finished: true}, "", nil
		}
		return controlEffect{kind: effectPersist}, "", nil
	case "runtime-tuning":
		if err := validateRuntimeTuning(ev); err != nil {
			return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
		}
		if ev.Scenario != nil {
			sc, _ := ParseScenario(*ev.Scenario)
			b.charging.Scenario = sc
		}
		if ev.HeartbeatSeconds != nil {
			b.heartbeatPeriod = time.Duration(*ev.HeartbeatSeconds) * time.Second
		}
		if ev.ReconnectAfterSeconds != nil {
			b.reconnectAfter = time.Duration(*ev.ReconnectAfterSeconds) * time.Second
		}
		if ev.FaultAfterSeconds != nil {
			b.faultAfter = time.Duration(*ev.FaultAfterSeconds) * time.Second
		}
		if ev.DefaultPowerDeciwatts != nil {
			b.defaultPower = *ev.DefaultPowerDeciwatts
		}
		finished := false
		if ev.ApplyPowerToPorts && ev.DefaultPowerDeciwatts != nil {
			for i := range b.charging.Ports {
				port := uint8(i + 1)
				ch, err := b.charging.UpdatePort(port, now, func(p *PortReply) {
					p.PowerDeciwatts = *ev.DefaultPowerDeciwatts
				})
				if err != nil {
					return controlEffect{}, err.Error(), nil //nolint:nilerr // 控制请求错误通过响应体返回，不中断连接主循环
				}
				if ch {
					finished = true
				}
			}
		}
		b.logEvent(fmt.Sprintf("运行期参数已热更新 (scenario=%s hb=%ds)", b.charging.Scenario, int(b.heartbeatPeriod/time.Second)))
		return controlEffect{kind: effectTuning, finished: finished}, "", nil
	case "request-config":
		if !canSend {
			return controlEffect{}, "设备尚未连接，无法请求同步参数", nil
		}
		b.logEvent("发送 C7 请求平台同步参数表")
		return controlEffect{kind: effectSendFrame, frame: dc589.ConfigRequest()}, "", nil
	default:
		return controlEffect{}, fmt.Sprintf("未知控制事件 %q", ev.Type), nil
	}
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
	return controlEffect{kind: effectSendFrame, frame: frame}, "", nil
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

func (b *board) sendEndReports(conn net.Conn) error {
	for _, port := range b.charging.sortedPendingPorts() {
		report := b.charging.Pending[port]
		if report.SentAt == nil {
			if err := b.sendFrame(conn, report.Frame, fmt.Sprintf("端口 %d 充电结束上报", port)); err != nil {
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
			if err := b.sendFrame(conn, report.Frame, fmt.Sprintf("端口 %d 本地启动上报", port)); err != nil {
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
			if err := b.sendFrame(conn, q.Frames[0], fmt.Sprintf("端口 %d 故障上报", port)); err != nil {
				return err
			}
			now := time.Now()
			q.SentAt = &now
		}
	}
	return nil
}

func (b *board) sendFrame(conn net.Conn, frame dc589.Frame, summary string) error {
	raw, err := dc589.Encode(frame)
	if err != nil {
		return err
	}
	if err := writeRawFrame(conn, raw); err != nil {
		return err
	}
	if b.logFrame != nil {
		b.logFrame("tx", frame, raw, summary)
	}
	return nil
}

func (b *board) recordRx(frame dc589.Frame, raw []byte, summary string) {
	if b.logFrame != nil {
		b.logFrame("rx", frame, raw, summary)
	}
}

func readNextFrame(r *bufio.Reader, buf *bytes.Buffer) (dc589.Frame, error) {
	f, _, err := readNextFrameRaw(r, buf)
	return f, err
}

func readNextFrameRaw(r *bufio.Reader, buf *bytes.Buffer) (dc589.Frame, []byte, error) {
	chunk := make([]byte, 1024)
	for {
		if totalLen, ok, err := dc589.FramedLength(buf.Bytes()); err != nil {
			return dc589.Frame{}, nil, fmt.Errorf("读取 DC589 帧失败: %w", err)
		} else if ok && buf.Len() >= totalLen {
			rawCopy := append([]byte(nil), buf.Bytes()[:totalLen]...)
			frame, ok2, err2 := dc589.DecodeNextFrame(buf)
			if err2 != nil {
				return dc589.Frame{}, nil, fmt.Errorf("读取 DC589 帧失败: %w", err2)
			}
			if ok2 {
				return frame, rawCopy, nil
			}
		}
		n, err := r.Read(chunk)
		if n > 0 {
			buf.Write(chunk[:n])
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return dc589.Frame{}, nil, errors.New("网关已断开")
			}
			return dc589.Frame{}, nil, fmt.Errorf("读取 DC589 帧失败: %w", err)
		}
	}
}

func sendFrame(conn net.Conn, frame dc589.Frame) error {
	raw, err := dc589.Encode(frame)
	if err != nil {
		return err
	}
	return writeRawFrame(conn, raw)
}

func writeRawFrame(conn net.Conn, raw []byte) error {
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

func formatHex(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	s := strings.ToUpper(hex.EncodeToString(raw))
	var b strings.Builder
	b.Grow(len(s) + len(raw))
	for i := 0; i < len(s); i += 2 {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(s[i : i+2])
	}
	return b.String()
}

func describeRxFrame(frame dc589.Frame) string {
	switch frame.Command {
	case dc589.CmdStartCharge:
		if len(frame.Data) >= 13 {
			return fmt.Sprintf("端口 %d 远程启动", frame.Data[0])
		}
	case dc589.CmdStopCharge:
		if len(frame.Data) >= 1 {
			return fmt.Sprintf("端口 %d 远程停机", frame.Data[0])
		}
	case dc589.CmdHeartbeatSetting:
		return "心跳周期设置"
	case dc589.CmdHeartbeatAck:
		return "心跳已确认"
	case dc589.CmdTimeReply:
		return "平台校时下发"
	case dc589.CmdChargeEndAck:
		if len(frame.Data) >= 2 {
			return fmt.Sprintf("端口 %d 结束确认", frame.Data[1])
		}
	case dc589.CmdLocalStartAck:
		if len(frame.Data) >= 2 {
			return fmt.Sprintf("端口 %d 本地启动确认", frame.Data[1])
		}
	case dc589.CmdFaultAck:
		if len(frame.Data) >= 2 {
			return fmt.Sprintf("端口 %d 故障确认", frame.Data[1])
		}
	case dc589.CmdSetConfig:
		return "下发五档参数表"
	case dc589.CmdReadConfig:
		return "读取主板参数表"
	case dc589.CmdPowerControl:
		return "E0 移除功率控制"
	case dc589.CmdCardDenied, dc589.CmdCardBalanceReply:
		return "平台卡状态应答"
	}
	return fmt.Sprintf("载荷 %d 字节", len(frame.Data))
}

func commandLabel(cmd uint8) string {
	switch cmd {
	case 0xa0:
		return "A0 设备注册"
	case 0xa1:
		return "A1 注册应答"
	case 0xa2:
		return "A2 远程控制"
	case 0xa4:
		return "A4 设备心跳"
	case 0xa5:
		return "A5 心跳确认"
	case 0xa6:
		return "A6 心跳设置"
	case 0xa7:
		return "A7 心跳设置应答"
	case 0xa8:
		return "A8 请求校时"
	case 0xa9:
		return "A9 校时应答"
	case 0xb0:
		return "B0 全端口查询"
	case 0xb1:
		return "B1 全端口应答"
	case 0xb2:
		return "B2 单端口查询"
	case 0xb3:
		return "B3 单端口应答"
	case 0xb4:
		return "B4 本地启动"
	case 0xb5:
		return "B5 本地启动确认"
	case 0xb6:
		return "B6 刷卡请求"
	case 0xb7:
		return "B7 远程启动"
	case 0xb8:
		return "B8 启动应答"
	case 0xb9:
		return "B9 远程停机"
	case 0xba:
		return "BA 停机应答"
	case 0xbb:
		return "BB 充电结束"
	case 0xbc:
		return "BC 结束确认"
	case 0xbd:
		return "BD 刷卡拒绝"
	case 0xc0:
		return "C0 故障上报"
	case 0xc1:
		return "C1 故障确认"
	case 0xc2:
		return "C2 档位上报"
	case 0xc3:
		return "C3 下发参数表"
	case 0xc4:
		return "C4 参数表应答"
	case 0xc5:
		return "C5 读取参数表"
	case 0xc6:
		return "C6 参数表上报"
	case 0xc7:
		return "C7 请求参数同步"
	case 0xd0:
		return "D0 查询卡余额"
	case 0xd1:
		return "D1 余额应答"
	case 0xe0:
		return "E0 移除功率控制"
	case 0xe1:
		return "E1 移除功率应答"
	default:
		return fmt.Sprintf("%02X 协议指令", cmd)
	}
}
