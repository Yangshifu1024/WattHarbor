package redis

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
)

func TestConnectRejectsInvalidURL(t *testing.T) {
	for _, raw := range []string{"", "http://127.0.0.1:6379", "redis://:bad host"} {
		if _, err := Connect(context.Background(), raw); err == nil {
			t.Fatalf("无效 Redis URL %q 应返回错误", raw)
		}
	}
}

func TestConnectWithRESPStub(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听测试端口失败: %v", err)
	}
	defer func() { _ = ln.Close() }()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if strings.HasPrefix(line, "*") {
						// 消费 RESP2 数组参数，简略按命令首字响应 PONG/OK。
						var cmd string
						var count int
						for _, ch := range strings.TrimSpace(line[1:]) {
							count = count*10 + int(ch-'0')
						}
						for i := 0; i < count; i++ {
							lenLine, err := r.ReadString('\n')
							if err != nil {
								return
							}
							var n int
							for _, ch := range strings.TrimSpace(lenLine[1:]) {
								n = n*10 + int(ch-'0')
							}
							buf := make([]byte, n+2)
							if _, err := r.Read(buf); err != nil {
								return
							}
							if i == 0 {
								cmd = strings.ToUpper(string(buf[:n]))
							}
						}
						switch cmd {
						case "PING":
							_, _ = c.Write([]byte("+PONG\r\n"))
						case "HELLO":
							_, _ = c.Write([]byte("-ERR unknown command 'HELLO'\r\n"))
						default:
							_, _ = c.Write([]byte("+OK\r\n"))
						}
					}
				}
			}(conn)
		}
	}()

	client, err := Connect(context.Background(), "redis://"+ln.Addr().String()+"/0")
	if err != nil {
		t.Fatalf("连接测试 RESP 服务失败: %v", err)
	}
	defer func() { _ = client.Close() }()
	if err := Ping(context.Background(), client); err != nil {
		t.Fatalf("PING 应成功: %v", err)
	}
}
