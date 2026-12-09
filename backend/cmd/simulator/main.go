// Package main 为多实例设备模拟器单进程 Web 控制台入口。
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"wattharbor/internal/simulator/webui"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := webui.Serve(ctx, webui.DefaultListenAddr); err != nil {
		fmt.Fprintf(os.Stderr, "simulator 启动失败: %v\n", err)
		os.Exit(1)
	}
}
