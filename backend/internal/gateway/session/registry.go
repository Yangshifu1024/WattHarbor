// Package session 实现 DC589 设备 TCP 会话管理、连接替换、每板串行互斥锁与有界下行队列。
package session

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"wattharbor/internal/protocol/dc589"
)

const (
	writeQueueSize = 16
	sendDeadline   = 5 * time.Second
	maxOpEntries   = 8192
)

// Transmission 封装一条待发往设备 TCP 连接的协议帧及写入完成回执通道。
type Transmission struct {
	Frame dc589.Frame
	Done  chan error
}

type activeSession struct {
	id     [6]byte
	cancel context.CancelFunc
	send   chan Transmission
}

type opEntry struct {
	mu   sync.Mutex
	refs atomic.Int64
}

// Registry 管理当前在线设备会话映射、每块设备的串行操作锁以及待收敛的内部命令任务。
type Registry struct {
	sessMu   sync.Mutex
	sessions map[string]*activeSession

	opMu       sync.Mutex
	operations map[string]*opEntry

	tasksMu     sync.Mutex
	tasksClosed bool
	tasksWG     sync.WaitGroup
}

// NewRegistry 创建空设备会话与操作注册表。
func NewRegistry() *Registry {
	return &Registry{
		sessions:   make(map[string]*activeSession),
		operations: make(map[string]*opEntry),
	}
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
		id:     id,
		cancel: cancel,
		send:   ch,
	}
	r.sessMu.Unlock()

	if old != nil {
		old.cancel()
	}
	return ctx, ch
}

// Detach 仅当注册表当前仍指向指定会话号 id 时移除连接，避免误删已接入的新会话。
func (r *Registry) Detach(board string, id [6]byte) {
	r.sessMu.Lock()
	defer r.sessMu.Unlock()
	cur, ok := r.sessions[board]
	if ok && cur.id == id {
		delete(r.sessions, board)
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

// OnlineDevices 返回当前存在活动会话的设备板号快照。
func (r *Registry) OnlineDevices() []string {
	r.sessMu.Lock()
	defer r.sessMu.Unlock()
	out := make([]string, 0, len(r.sessions))
	for board := range r.sessions {
		out = append(out, board)
	}
	return out
}

// Send 将下行帧投入设备有界写队列并最多等待 5 秒写入结果。
func (r *Registry) Send(ctx context.Context, board string, frame dc589.Frame) error {
	r.sessMu.Lock()
	sess, ok := r.sessions[board]
	var sender chan Transmission
	var sessCtx context.Context
	if ok {
		sender = sess.send
	}
	r.sessMu.Unlock()
	_ = sessCtx

	if !ok || sender == nil {
		return errors.New("设备当前不在线")
	}

	done := make(chan error, 1)
	tx := Transmission{Frame: frame, Done: done}
	select {
	case sender <- tx:
	default:
		return errors.New("设备写队列不可用")
	}

	timer := time.NewTimer(sendDeadline)
	defer timer.Stop()
	select {
	case err, received := <-done:
		if !received {
			return errors.New("设备会话已关闭")
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("等待设备写入超时")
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
