// Package main 提供 DC589 设备模拟器 CLI 骨架（Phase 1 将接入完整协议编解码、状态机、控制口与 TUI）。
package main

import (
	"flag"
	"fmt"
	"os"
)

const version = "0.1.0-go"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "simulator 执行失败: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("simulator", flag.ContinueOnError)
	showVer := fs.Bool("version", false, "输出版本信息")
	protocol := fs.String("protocol", "dc589", "设备协议驱动（当前支持 dc589）")
	gateway := fs.String("gateway", "127.0.0.1:9100", "Gateway TCP 地址")
	boardID := fs.String("board-id", "5348240514082652", "16 位十进制设备板号")
	ports := fs.Int("ports", 2, "设备端口数量（1-20）")
	scenario := fs.String("scenario", "stop-on-command", "模拟场景")
	control := fs.String("control", "127.0.0.1:9190", "本地 HTTP 控制地址（空串禁用）")
	stateFile := fs.String("state-file", "", "状态持久化文件路径")
	tui := fs.Bool("tui", false, "启用终端交互界面")
	once := fs.Bool("once", false, "仅执行一次接入验证")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVer {
		fmt.Printf("simulator %s\n", version)
		return nil
	}
	if *protocol != "dc589" {
		return fmt.Errorf("不支持的设备协议: %s", *protocol)
	}
	if *ports < 1 || *ports > 20 {
		return fmt.Errorf("端口数量超出范围 (1-20): %d", *ports)
	}
	return fmt.Errorf(
		"simulator Phase 0 骨架已就绪（protocol=%s gateway=%s board=%s ports=%d scenario=%s control=%s state=%s tui=%v once=%v），完整设备状态机将在 Phase 1 接入",
		*protocol, *gateway, *boardID, *ports, *scenario, *control, *stateFile, *tui, *once,
	)
}
