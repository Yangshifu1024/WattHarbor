// Package tcp 基于 panjf2000/gnet/v2 实现 DC589 设备 TCP 长连接网关。
// Event-Loop 线程仅执行非阻塞连接准入、缓冲区切片与拷贝；业务处理与持久化由每连接串行 Actor 顺序执行，下行写回统一使用 AsyncWrite。
package tcp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/panjf2000/gnet/v2"
)

const asyncWriteTimeout = 5 * time.Second

// ConnectionLimit 维护网关 TCP 并发连接上限及对应的 Prometheus 指标计数。
// 所有指标名称与标签均对齐原 Gateway 实现。
type ConnectionLimit struct {
	capacity   int64
	current    atomic.Int64
	accepted   atomic.Uint64
	rejected   atomic.Uint64
	connErrors atomic.Uint64
	resErrors  atomic.Uint64
}

// NewConnectionLimit 创建指定并发上限的连接控制器；capacity 必须大于 0。
func NewConnectionLimit(capacity int) (*ConnectionLimit, error) {
	if capacity <= 0 {
		return nil, errors.New("DEVICE_MAX_CONNECTIONS 必须大于 0")
	}
	return &ConnectionLimit{capacity: int64(capacity)}, nil
}

// TryAcquire 尝试占用一个连接名额；达到上限时拒绝并递增拒绝计数。
func (l *ConnectionLimit) TryAcquire() bool {
	for {
		cur := l.current.Load()
		if cur >= l.capacity {
			l.rejected.Add(1)
			return false
		}
		if l.current.CompareAndSwap(cur, cur+1) {
			l.accepted.Add(1)
			return true
		}
	}
}

// Release 归还一个已占用的连接名额，仅在曾成功占用许可的连接关闭时调用一次。
func (l *ConnectionLimit) Release() {
	l.current.Add(-1)
}

// Current 返回当前已受理但尚未关闭的 TCP 连接数（含尚未完成注册的连接）。
func (l *ConnectionLimit) Current() int64 {
	return l.current.Load()
}

// Rejected 返回因超出并发上限而被拒绝的连接累计次数。
func (l *ConnectionLimit) Rejected() uint64 {
	return l.rejected.Load()
}

// Metrics 输出 Gateway TCP 监听层 Prometheus 文本指标。
func (l *ConnectionLimit) Metrics() string {
	return fmt.Sprintf(
		"# TYPE gateway_tcp_connections gauge\n"+
			"gateway_tcp_connections %d\n"+
			"# TYPE gateway_tcp_connections_accepted_total counter\n"+
			"gateway_tcp_connections_accepted_total %d\n"+
			"# TYPE gateway_tcp_connections_rejected_total counter\n"+
			"gateway_tcp_connections_rejected_total %d\n"+
			"# TYPE gateway_tcp_accept_errors_total counter\n"+
			"gateway_tcp_accept_errors_total{kind=\"connection\"} %d\n"+
			"gateway_tcp_accept_errors_total{kind=\"resource\"} %d\n",
		l.current.Load(),
		l.accepted.Load(),
		l.rejected.Load(),
		l.connErrors.Load(),
		l.resErrors.Load(),
	)
}

// TrafficHandler 定义从 Event-Loop 解出帧或原始数据切片后的异步串行处理回调。
// 回调在连接专属 Actor goroutine 中运行，如需向对端写回必须通过 conn.AsyncWrite。
type TrafficHandler func(ctx context.Context, conn gnet.Conn, data []byte) error

// SessionConn 抽象每连接会话 Actor 使用的非阻塞下行写入与地址查询能力。
type SessionConn interface {
	// RemoteAddr 返回对端地址文本（格式通常为 IP:Port）。
	RemoteAddr() string
	// AsyncWrite 经 gnet 异步发送完整字节切片并在 5 秒超时前等待写出完成。
	AsyncWrite(ctx context.Context, data []byte) error
	// Close 关闭底层 TCP 连接。
	Close() error
}

// SessionHandler 在连接专属 Actor goroutine 中驱动完整设备会话生命周期直至退出。
// incoming 队列由 Event-Loop 投递收到的字节片，连接断开时由 OnClose 关闭 incoming 并取消 ctx。
type SessionHandler func(ctx context.Context, conn SessionConn, incoming <-chan []byte)

type gnetSessionConn struct {
	c gnet.Conn
}

func (g gnetSessionConn) RemoteAddr() string {
	if addr := g.c.RemoteAddr(); addr != nil {
		return addr.String()
	}
	return ""
}

func (g gnetSessionConn) AsyncWrite(ctx context.Context, data []byte) error {
	payload := append([]byte(nil), data...)
	done := make(chan error, 1)
	if err := g.c.AsyncWrite(payload, func(_ gnet.Conn, writeErr error) error {
		select {
		case done <- writeErr:
		default:
		}
		return nil
	}); err != nil {
		return fmt.Errorf("提交设备异步写入失败: %w", err)
	}
	timer := time.NewTimer(asyncWriteTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("设备异步写入失败: %w", err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("等待设备 TCP 写入超时")
	}
}

func (g gnetSessionConn) Close() error {
	return g.c.Close()
}

type connState struct {
	queue       chan []byte
	ctx         context.Context
	cancel      context.CancelFunc
	closeOnce   sync.Once
	releaseOnce sync.Once
}

func (cs *connState) stop() {
	cs.closeOnce.Do(func() {
		cs.cancel()
		close(cs.queue)
	})
}

// Server 封装基于 gnet/v2 的设备 TCP 监听引擎与优雅停机控制。
type Server struct {
	*gnet.BuiltinEventEngine

	limit          *ConnectionLimit
	handler        TrafficHandler
	sessionHandler SessionHandler
	actors         sync.WaitGroup

	mu        sync.Mutex
	engine    gnet.Engine
	hasEngine bool
	readyOnce sync.Once
	readyCh   chan struct{}
	bootErr   error
}

// NewServer 构造 gnet 设备网关服务（逐包回调模型）。handler 允许为 nil。
func NewServer(limit *ConnectionLimit, handler TrafficHandler) (*Server, error) {
	if limit == nil {
		return nil, errors.New("ConnectionLimit 不能为空")
	}
	return &Server{
		limit:   limit,
		handler: handler,
		readyCh: make(chan struct{}),
	}, nil
}

// NewSessionServer 构造基于完整连接会话生命周期 Actor 的 gnet 设备网关服务。
func NewSessionServer(limit *ConnectionLimit, handler SessionHandler) (*Server, error) {
	if limit == nil {
		return nil, errors.New("ConnectionLimit 不能为空")
	}
	if handler == nil {
		return nil, errors.New("SessionHandler 不能为空")
	}
	return &Server{
		limit:          limit,
		sessionHandler: handler,
		readyCh:        make(chan struct{}),
	}, nil
}

// Ready 返回会在引擎绑定监听端口完成（或启动失败）后关闭的通道。
func (s *Server) Ready() <-chan struct{} {
	return s.readyCh
}

// BootErr 返回引擎启动阶段的错误（若存在）；应在 Ready() 关闭后读取。
func (s *Server) BootErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bootErr
}

// Serve 启动 gnet 事件循环并在 listenAddr 阻塞运行，直到 Shutdown 被调用。
func (s *Server) Serve(listenAddr string) error {
	protoAddr := listenAddr
	if len(protoAddr) > 0 && protoAddr[0] == ':' {
		protoAddr = "0.0.0.0" + protoAddr
	}
	if _, _, err := net.SplitHostPort(protoAddr); err != nil {
		s.readyOnce.Do(func() {
			s.mu.Lock()
			s.bootErr = err
			s.mu.Unlock()
			close(s.readyCh)
		})
		return fmt.Errorf("无效 TCP 监听地址 %q: %w", listenAddr, err)
	}
	err := gnet.Run(
		s,
		"tcp://"+protoAddr,
		gnet.WithMulticore(true),
		gnet.WithReuseAddr(true),
		gnet.WithTCPNoDelay(gnet.TCPNoDelay),
		gnet.WithTicker(true),
	)
	s.readyOnce.Do(func() {
		s.mu.Lock()
		s.bootErr = err
		s.mu.Unlock()
		close(s.readyCh)
	})
	return err
}

// Shutdown 优雅停止 gnet 监听、排空连接，并等待全部每连接 Actor goroutine 退出。
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	eng := s.engine
	has := s.hasEngine
	s.mu.Unlock()
	var stopErr error
	if has {
		stopErr = eng.Stop(ctx)
	}
	done := make(chan struct{})
	go func() {
		s.actors.Wait()
		close(done)
	}()
	select {
	case <-done:
		return stopErr
	case <-ctx.Done():
		if stopErr != nil {
			return stopErr
		}
		return ctx.Err()
	}
}

// OnBoot 保存 gnet.Engine 句柄并立即关闭 Ready 通道以通知调用方监听就绪。
func (s *Server) OnBoot(eng gnet.Engine) gnet.Action {
	s.mu.Lock()
	s.engine = eng
	s.hasEngine = true
	s.mu.Unlock()
	s.readyOnce.Do(func() {
		close(s.readyCh)
	})
	return gnet.None
}

// OnOpen 在内核接收新 TCP 连接时立即执行并发名额校验，超限时立刻关闭且不消耗多余资源。
func (s *Server) OnOpen(c gnet.Conn) ([]byte, gnet.Action) {
	if !s.limit.TryAcquire() {
		return nil, gnet.Close
	}
	ctx, cancel := context.WithCancel(context.Background())
	state := &connState{
		queue:  make(chan []byte, 64),
		ctx:    ctx,
		cancel: cancel,
	}
	c.SetContext(state)

	s.actors.Add(1)
	go s.runConnActor(ctx, c, state)
	return nil, gnet.None
}

// OnTraffic 运行在 gnet Reactor 线程中，严禁阻塞；仅拷贝当前可读字节投递到该连接的串行 Actor。
func (s *Server) OnTraffic(c gnet.Conn) gnet.Action {
	state, ok := c.Context().(*connState)
	if !ok || state == nil {
		return gnet.Close
	}
	buf, err := c.Next(-1)
	if err != nil {
		return gnet.Close
	}
	if len(buf) == 0 {
		return gnet.None
	}
	payload := append([]byte(nil), buf...)
	select {
	case <-state.ctx.Done():
		return gnet.None
	default:
	}
	select {
	case state.queue <- payload:
		return gnet.None
	case <-state.ctx.Done():
		return gnet.None
	default:
		// 单连接入站积压超过上限，断开异常设备以保护网关内存。
		return gnet.Close
	}
}

// OnTick 周期性触发，连接级注册/心跳超时由各会话 Actor 内独立定时器精确判定。
func (s *Server) OnTick() (time.Duration, gnet.Action) {
	return 1 * time.Second, gnet.None
}

// OnClose 在连接关闭时以非阻塞方式通知 Actor 停止，并精确归还唯一一次连接并发名额。
// 注意：严禁在 Reactor 回调中阻塞等待 Actor，否则若 Actor 正在执行 AsyncWrite/Close 将引发死锁。
func (s *Server) OnClose(c gnet.Conn, _ error) gnet.Action {
	state, ok := c.Context().(*connState)
	if !ok || state == nil {
		return gnet.None
	}
	state.stop()
	state.releaseOnce.Do(func() {
		s.limit.Release()
	})
	return gnet.None
}

func (s *Server) runConnActor(ctx context.Context, c gnet.Conn, state *connState) {
	defer s.actors.Done()
	if s.sessionHandler != nil {
		sc := gnetSessionConn{c: c}
		s.sessionHandler(ctx, sc, state.queue)
		_ = c.Close()
		return
	}
	for payload := range state.queue {
		if ctx.Err() != nil {
			return
		}
		if s.handler != nil {
			if err := s.handler(ctx, c, payload); err != nil {
				_ = c.Close()
				return
			}
		}
	}
}
