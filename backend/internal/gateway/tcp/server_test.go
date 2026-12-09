package tcp

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/panjf2000/gnet/v2"
)

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("申请临时空闲端口失败: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestGnetServerLimitAsyncWriteAndShutdown(t *testing.T) {
	limit, err := NewConnectionLimit(2)
	if err != nil {
		t.Fatalf("创建连接控制器失败: %v", err)
	}
	srv, err := NewServer(limit, func(_ context.Context, c gnet.Conn, data []byte) error {
		reply := append([]byte("ack:"), data...)
		return c.AsyncWrite(reply, nil)
	})
	if err != nil {
		t.Fatalf("创建 gnet 服务失败: %v", err)
	}

	addr := freeLoopbackAddr(t)
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(addr)
	}()

	select {
	case <-srv.Ready():
		if err := srv.BootErr(); err != nil {
			t.Fatalf("gnet 启动失败: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("等待 gnet 启动超时")
	}

	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(stopCtx); err != nil {
			t.Fatalf("gnet 优雅停机失败: %v", err)
		}
		select {
		case err := <-serveDone:
			if err != nil {
				t.Fatalf("Serve 返回错误: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("等待 Serve 退出超时")
		}
	}()

	// 建立 2 条允许的并发连接并通过 AsyncWrite 验证收发。
	c1, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("建立第 1 条连接失败: %v", err)
	}
	defer func() { _ = c1.Close() }()
	c2, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("建立第 2 条连接失败: %v", err)
	}
	defer func() { _ = c2.Close() }()

	if _, err := c1.Write([]byte("ping")); err != nil {
		t.Fatalf("写入连接 1 失败: %v", err)
	}
	buf := make([]byte, 16)
	_ = c1.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := c1.Read(buf)
	if err != nil || string(buf[:n]) != "ack:ping" {
		t.Fatalf("连接 1 回显不符: n=%d data=%q err=%v", n, string(buf[:n]), err)
	}

	// 第 3 条超限连接应被 OnOpen 立即关闭并递增拒绝计数。
	c3, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err == nil {
		_ = c3.SetReadDeadline(time.Now().Add(2 * time.Second))
		one := make([]byte, 1)
		_, readErr := c3.Read(one)
		_ = c3.Close()
		if readErr == nil {
			t.Fatal("超限连接应被服务端关闭")
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if limit.Rejected() >= 1 && limit.Current() == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if limit.Rejected() < 1 {
		t.Fatalf("期望拒绝计数 >= 1，实际为 %d", limit.Rejected())
	}

	_ = c1.Close()
	_ = c2.Close()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if limit.Current() == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if limit.Current() != 0 {
		t.Fatalf("连接全部关闭后 current 应归零，实际为 %d", limit.Current())
	}

	metricsText := limit.Metrics()
	for _, want := range []string{
		"gateway_tcp_connections 0",
		fmt.Sprintf("gateway_tcp_connections_accepted_total %d", 2),
		"gateway_tcp_connections_rejected_total 1",
	} {
		if !strings.Contains(metricsText, want) {
			t.Fatalf("TCP 指标缺少 %q:\n%s", want, metricsText)
		}
	}
	_ = io.EOF
}

func TestGnetSessionServerAsyncWriteAndDisconnect(t *testing.T) {
	limit, err := NewConnectionLimit(4)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewSessionServer(limit, func(ctx context.Context, conn SessionConn, incoming <-chan []byte) {
		for {
			select {
			case <-ctx.Done():
				return
			case data, ok := <-incoming:
				if !ok {
					return
				}
				if err := conn.AsyncWrite(ctx, append([]byte("sess:"), data...)); err != nil {
					return
				}
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	addr := freeLoopbackAddr(t)
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(addr)
	}()

	select {
	case <-srv.Ready():
		if err := srv.BootErr(); err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("等待 gnet 会话服务启动超时")
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-serveDone
	}()

	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 32)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := c.Read(buf)
	if err != nil || string(buf[:n]) != "sess:hello" {
		t.Fatalf("会话服务回显异常: n=%d data=%q err=%v", n, string(buf[:n]), err)
	}
	_ = c.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if limit.Current() == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if limit.Current() != 0 {
		t.Fatalf("连接关闭后 current 应归零，实际为 %d", limit.Current())
	}
}
