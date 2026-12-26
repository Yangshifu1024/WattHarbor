// Package session 实现 DC589 设备 TCP 会话管理、连接替换、每板串行互斥锁与有界下行队列。
package session

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"wattharbor/internal/protocol/dc589"
)

const (
	writeQueueSize       = 16
	sendDeadline         = 5 * time.Second
	maxOpEntries         = 8192
	disconnectedKeepSpan = 24 * time.Hour
	c7DebounceWindow     = 3 * time.Second
)

var (
	// ErrDeviceOffline 表示目标设备当前未连接或会话已断开。
	ErrDeviceOffline = errors.New("设备当前不在线")
	// ErrDisconnectedAfterSend 表示下行帧已写入连接后设备断开，可由 errors.Is(..., ErrDeviceOffline) 匹配。
	ErrDisconnectedAfterSend = disconnectedAfterSendError{}
	// ErrWaitReplyTimeout 表示协议帧已发出但在超时窗口内未收到设备匹配的命令回执。
	ErrWaitReplyTimeout = errors.New("等待设备应答超时")
)

type disconnectedAfterSendError struct{}

func (disconnectedAfterSendError) Error() string { return ErrDeviceOffline.Error() }
func (disconnectedAfterSendError) Unwrap() error { return ErrDeviceOffline }

type waiterKey struct {
	board   string
	session [6]byte
	command uint8
}

// Transmission 封装一条待发往设备 TCP 连接的协议帧、写前守卫及写入完成回执通道。
type Transmission struct {
	Frame      dc589.Frame
	Done       chan error
	BeforeSend func() error
}

type activeSession struct {
	id                    [6]byte
	ctx                   context.Context
	cancel                context.CancelFunc
	send                  chan Transmission
	idleHeartbeatSecs     uint16
	chargingHeartbeatSecs uint16
	charging              bool
	configSyncActive      bool
	c7SyncPending         bool
	lastC7SyncAt          time.Time
}

type opEntry struct {
	mu   sync.Mutex
	refs atomic.Int64
}

// Registry 管理当前在线设备会话映射、每块设备的串行操作锁、命令应答等待器以及待收敛的内部命令任务。
type Registry struct {
	sessMu       sync.Mutex
	sessions     map[string]*activeSession
	disconnected map[string]time.Time
	startedAt    time.Time
	now          func() time.Time

	waitMu  sync.Mutex
	waiters map[waiterKey]chan dc589.Frame

	opMu       sync.Mutex
	operations map[string]*opEntry

	tasksMu     sync.Mutex
	tasksClosed bool
	tasksWG     sync.WaitGroup
}

// NewRegistry 创建空设备会话与操作注册表。
func NewRegistry() *Registry {
	return NewRegistryWithClock(nil)
}

// NewRegistryWithClock 使用指定时钟创建设备会话与操作注册表（clock 为 nil 时回退 time.Now）。
func NewRegistryWithClock(now func() time.Time) *Registry {
	if now == nil {
		now = time.Now
	}
	return &Registry{
		sessions:     make(map[string]*activeSession),
		disconnected: make(map[string]time.Time),
		startedAt:    now().UTC(),
		now:          now,
		waiters:      make(map[waiterKey]chan dc589.Frame),
		operations:   make(map[string]*opEntry),
	}
}

func (r *Registry) nowUTC() time.Time {
	if r.now != nil {
		return r.now().UTC()
	}
	return time.Now().UTC()
}

// Attach 登记或替换指定板号的活动会话，被替换的旧连接上下文会被立即取消。
func (r *Registry) Attach(parent context.Context, board string, id [6]byte) (context.Context, <-chan Transmission) {
	ctx, cancel := context.WithCancel(parent)
	ch := make(chan Transmission, writeQueueSize)

	r.sessMu.Lock()
	if r.sessions == nil {
		r.sessions = make(map[string]*activeSession)
	}
	old := r.sessions[board]
	r.sessions[board] = &activeSession{
		id:                    id,
		ctx:                   ctx,
		cancel:                cancel,
		send:                  ch,
		idleHeartbeatSecs:     idleHeartbeatSecs,
		chargingHeartbeatSecs: chargingHeartbeatSecs,
	}
	delete(r.disconnected, board)
	r.sessMu.Unlock()

	if old != nil {
		old.cancel()
	}
	return ctx, ch
}

// Detach 仅当注册表当前仍指向指定会话号 id 时移除连接、取消会话上下文并记录断连时刻，避免误删或误记已接入的新会话。
func (r *Registry) Detach(board string, id [6]byte) {
	r.sessMu.Lock()
	cur, ok := r.sessions[board]
	var cancel context.CancelFunc
	if ok && cur.id == id {
		cancel = cur.cancel
		delete(r.sessions, board)
		if r.disconnected == nil {
			r.disconnected = make(map[string]time.Time)
		}
		now := r.nowUTC()
		if len(r.disconnected) >= maxOpEntries {
			cutoff := now.Add(-disconnectedKeepSpan)
			for k, ts := range r.disconnected {
				if ts.Before(cutoff) {
					delete(r.disconnected, k)
				}
			}
		}
		r.disconnected[board] = now
	}
	r.sessMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Operation 获取同一板号对应的异步串行锁，确保启动、停机、补偿和释放操作按设备串行执行。
// 等待或持锁期间不占用全局表锁。
func (r *Registry) Operation(board string) func() {
	r.opMu.Lock()
	if r.operations == nil {
		r.operations = make(map[string]*opEntry)
	}
	if len(r.operations) >= maxOpEntries {
		for k, v := range r.operations {
			if v.refs.Load() == 0 {
				delete(r.operations, k)
			}
		}
	}
	entry, ok := r.operations[board]
	if !ok {
		entry = &opEntry{}
		r.operations[board] = entry
	}
	entry.refs.Add(1)
	r.opMu.Unlock()

	entry.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			entry.mu.Unlock()
			entry.refs.Add(-1)
		})
	}
}

// Connected 返回指定设备当前是否存在活动会话。
func (r *Registry) Connected(board string) bool {
	r.sessMu.Lock()
	defer r.sessMu.Unlock()
	_, ok := r.sessions[board]
	return ok
}

// Presence 在一次加锁内读取指定设备的连接状态和最近断连时刻。
func (r *Registry) Presence(board string) (bool, time.Time) {
	r.sessMu.Lock()
	defer r.sessMu.Unlock()
	_, online := r.sessions[board]
	return online, r.disconnected[board]
}

// OnlineDevices 返回按设备板号升序排列的当前活动会话板号快照。
func (r *Registry) OnlineDevices() []string {
	r.sessMu.Lock()
	defer r.sessMu.Unlock()
	out := make([]string, 0, len(r.sessions))
	for board := range r.sessions {
		out = append(out, board)
	}
	slices.Sort(out)
	return out
}

// StartedAt 返回注册表初始化的 UTC 时刻。
func (r *Registry) StartedAt() time.Time {
	r.sessMu.Lock()
	defer r.sessMu.Unlock()
	if r.startedAt.IsZero() {
		return r.nowUTC()
	}
	return r.startedAt
}

// DisconnectedAt 返回指定板号最近一次非替换断连的 UTC 时刻。
func (r *Registry) DisconnectedAt(board string) (time.Time, bool) {
	r.sessMu.Lock()
	defer r.sessMu.Unlock()
	ts, ok := r.disconnected[board]
	return ts, ok
}

// Send 将下行帧投入设备有界写队列并最多等待 5 秒写入结果。
func (r *Registry) Send(ctx context.Context, board string, frame dc589.Frame) error {
	return r.SendWithGuard(ctx, board, frame, nil)
}

// SendWithGuard 在投递下行帧并在写前守卫 beforeSend（在设备会话写路径上执行）通过后完成写入。
func (r *Registry) SendWithGuard(ctx context.Context, board string, frame dc589.Frame, beforeSend func() error) error {
	r.sessMu.Lock()
	sess, ok := r.sessions[board]
	var sender chan Transmission
	var sessCtx context.Context
	if ok {
		sender = sess.send
		sessCtx = sess.ctx
	}
	r.sessMu.Unlock()

	if !ok || sender == nil || (sessCtx != nil && sessCtx.Err() != nil) {
		return ErrDeviceOffline
	}

	done := make(chan error, 1)
	tx := Transmission{Frame: frame, Done: done, BeforeSend: beforeSend}
	select {
	case sender <- tx:
	default:
		return errors.New("设备写队列不可用")
	}

	var sessDone <-chan struct{}
	if sessCtx != nil {
		sessDone = sessCtx.Done()
	}

	timer := time.NewTimer(sendDeadline)
	defer timer.Stop()
	select {
	case err, received := <-done:
		if !received {
			return ErrDeviceOffline
		}
		return err
	case <-sessDone:
		select {
		case err, received := <-done:
			if !received {
				return ErrDeviceOffline
			}
			return err
		default:
			return ErrDeviceOffline
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("等待设备写入超时")
	}
}

// BeginConfigSync 标记当前设备会话正在执行配置同步，避免入站心跳并发直发 A6；返回幂等释放函数。
func (r *Registry) BeginConfigSync(board string) func() {
	r.sessMu.Lock()
	sess, ok := r.sessions[board]
	if ok {
		sess.configSyncActive = true
	}
	r.sessMu.Unlock()
	if !ok {
		return func() {}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			r.sessMu.Lock()
			if cur, exists := r.sessions[board]; exists && cur == sess {
				cur.configSyncActive = false
			}
			r.sessMu.Unlock()
		})
	}
}

// IsConfigSyncActive 返回当前在线会话是否正在执行参数配置同步。
func (r *Registry) IsConfigSyncActive(board string) bool {
	r.sessMu.Lock()
	defer r.sessMu.Unlock()
	sess, ok := r.sessions[board]
	return ok && sess.configSyncActive
}

// TryAcquireC7Sync 在防抖与并发合并窗口内尝试获取 0xC7 自动参数同步名额。
// 当会话正在执行配置同步、已存在待处理 C7 任务或距上次受理不足 c7DebounceWindow 时返回 (nil, false)。
func (r *Registry) TryAcquireC7Sync(board string) (func(), bool) {
	now := r.nowUTC()
	r.sessMu.Lock()
	sess, ok := r.sessions[board]
	if !ok || sess.configSyncActive || sess.c7SyncPending || (!sess.lastC7SyncAt.IsZero() && now.Sub(sess.lastC7SyncAt) < c7DebounceWindow) {
		r.sessMu.Unlock()
		return nil, false
	}
	sess.c7SyncPending = true
	sess.lastC7SyncAt = now
	r.sessMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			r.sessMu.Lock()
			if cur, exists := r.sessions[board]; exists && cur == sess {
				cur.c7SyncPending = false
			}
			r.sessMu.Unlock()
		})
	}, true
}

// UpdateHeartbeatConfig 更新当前在线会话使用的空闲与充电中心跳周期（安全范围内有效）。
func (r *Registry) UpdateHeartbeatConfig(board string, idle, charging uint16) {
	r.sessMu.Lock()
	defer r.sessMu.Unlock()
	sess, ok := r.sessions[board]
	if !ok {
		return
	}
	if idle > 0 {
		sess.idleHeartbeatSecs = idle
	}
	if charging > 0 {
		sess.chargingHeartbeatSecs = charging
	}
}

// HeartbeatPeriods 返回指定在线设备当前配置的心跳周期（空闲与充电中），离线时回退默认 60s / 15s。
func (r *Registry) HeartbeatPeriods(board string) (uint16, uint16) {
	r.sessMu.Lock()
	defer r.sessMu.Unlock()
	sess, ok := r.sessions[board]
	if !ok {
		return idleHeartbeatSecs, chargingHeartbeatSecs
	}
	idle, charging := sess.idleHeartbeatSecs, sess.chargingHeartbeatSecs
	if idle == 0 {
		idle = idleHeartbeatSecs
	}
	if charging == 0 {
		charging = chargingHeartbeatSecs
	}
	return idle, charging
}

// SetCharging 更新指定在线会话最新感知到的端口充电占用状态。
func (r *Registry) SetCharging(board string, charging bool) {
	r.sessMu.Lock()
	defer r.sessMu.Unlock()
	if sess, ok := r.sessions[board]; ok {
		sess.charging = charging
	}
}

// IsCharging 返回设备当前会话最新记录的在充状态；离线返回 false。
func (r *Registry) IsCharging(board string) bool {
	r.sessMu.Lock()
	defer r.sessMu.Unlock()
	sess, ok := r.sessions[board]
	return ok && sess.charging
}

// DeliverReply 检查并唤醒等待匹配 (board, session, command) 应答帧的请求协程。
func (r *Registry) DeliverReply(board string, frame dc589.Frame) bool {
	key := waiterKey{
		board:   board,
		session: frame.Session,
		command: frame.Command,
	}
	r.waitMu.Lock()
	ch, ok := r.waiters[key]
	if ok {
		delete(r.waiters, key)
	}
	r.waitMu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- frame:
	default:
	}
	return true
}

// SendAndWait 向在线设备发送帧并等待匹配的回执命令；若设备已发送后在等待期内断线返回 ErrDeviceOffline，超时返回 ErrWaitReplyTimeout。
func (r *Registry) SendAndWait(
	ctx context.Context,
	board string,
	frame dc589.Frame,
	expectedCmd uint8,
	timeout time.Duration,
) (dc589.Frame, error) {
	return r.SendAndWaitWithGuard(ctx, board, frame, expectedCmd, timeout, nil)
}

// SendAndWaitWithGuard 与 SendAndWait 相同，但在会话主循环写出帧前执行 beforeSend 守卫检查。
func (r *Registry) SendAndWaitWithGuard(
	ctx context.Context,
	board string,
	frame dc589.Frame,
	expectedCmd uint8,
	timeout time.Duration,
	beforeSend func() error,
) (dc589.Frame, error) {
	r.sessMu.Lock()
	sess, ok := r.sessions[board]
	var sessCtx context.Context
	if ok {
		sessCtx = sess.ctx
	}
	r.sessMu.Unlock()
	if !ok {
		return dc589.Frame{}, ErrDeviceOffline
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}

	key := waiterKey{
		board:   board,
		session: frame.Session,
		command: expectedCmd,
	}
	ch := make(chan dc589.Frame, 1)
	r.waitMu.Lock()
	if r.waiters == nil {
		r.waiters = make(map[waiterKey]chan dc589.Frame)
	}
	r.waiters[key] = ch
	r.waitMu.Unlock()
	defer func() {
		r.waitMu.Lock()
		if cur, exists := r.waiters[key]; exists && cur == ch {
			delete(r.waiters, key)
		}
		r.waitMu.Unlock()
	}()

	if err := r.SendWithGuard(ctx, board, frame, beforeSend); err != nil {
		return dc589.Frame{}, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var sessDone <-chan struct{}
	if sessCtx != nil {
		sessDone = sessCtx.Done()
	}

	select {
	case reply := <-ch:
		return reply, nil
	case <-sessDone:
		select {
		case reply := <-ch:
			return reply, nil
		default:
			return dc589.Frame{}, ErrDisconnectedAfterSend
		}
	case <-ctx.Done():
		return dc589.Frame{}, ctx.Err()
	case <-timer.C:
		return dc589.Frame{}, ErrWaitReplyTimeout
	}
}

// SpawnTask 在优雅停机关闭前受理一项后台持久任务；若停机已关闭受理则直接返回 nil。
// 返回的 done 通道会在任务执行完成并释放计数后收到结果或关闭。
func (r *Registry) SpawnTask(fn func() any) (<-chan any, bool) {
	r.tasksMu.Lock()
	if r.tasksClosed {
		r.tasksMu.Unlock()
		return nil, false
	}
	r.tasksWG.Add(1)
	r.tasksMu.Unlock()

	res := make(chan any, 1)
	go func() {
		defer r.tasksWG.Done()
		res <- fn()
		close(res)
	}()
	return res, true
}

// CloseAndWaitTasks 停止受理新命令任务并等待已受理的内部任务完成持久化收尾。
func (r *Registry) CloseAndWaitTasks() {
	r.tasksMu.Lock()
	r.tasksClosed = true
	r.tasksMu.Unlock()
	r.tasksWG.Wait()
}
