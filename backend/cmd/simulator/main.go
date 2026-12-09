// Package main 为 DC589 设备模拟器命令行入口，负责参数解析、协议驱动选择及信号处理。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	simdc589 "wattharbor/internal/simulator/dc589"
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
	once := fs.Bool("once", false, "仅执行一次注册、校时和心跳确认后退出")

	boardID := fs.String("board-id", "5348240514082652", "16 位十进制设备板号")
	hardware := fs.String("hardware", "SH10HP01", "8 字节硬件版本")
	softwareID := fs.String("software-id", "DC589SW1", "8 字节软件标识")
	softwareVer := fs.Uint("software-version", 107, "软件版本号 (0-65535)")
	module := fs.String("module", "1234567812345678", "16 字符通信模块编号")
	sim := fs.String("sim", "89860000000000000001", "20 字符 SIM 卡编号")
	signalVal := fs.Uint("signal", 4, "设备信号强度 (0-255)")
	ports := fs.Uint("ports", 2, "设备端口数量 (1-20)")
	heartbeatSecs := fs.Uint("heartbeat-seconds", 60, "初始心跳间隔秒数")
	scenario := fs.String("scenario", "by-energy", "模拟场景 (by-time|by-energy|stop-on-command|reject-start|fault|silent|reconnect)")
	reconnectSecs := fs.Uint("reconnect-after-seconds", 3, "断线重连等待秒数")
	faultSecs := fs.Uint("fault-after-seconds", 5, "fault 场景起充后故障触发秒数")
	power := fs.Uint("power", 1500, "固定充电功率，单位 0.1 W")
	control := fs.String("control", "127.0.0.1:9190", "本地 HTTP 环回控制地址（空串禁用）")
	tui := fs.Bool("tui", false, "启用终端交互界面")
	stateFile := fs.String("state-file", "", "状态持久化文件路径")
	importGoState := fs.String("import-go-state", "", "从历史 Go 状态快照导入")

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
	if *softwareVer > 65535 || *signalVal > 255 || *ports > 20 || *heartbeatSecs > 65535 || *reconnectSecs > 65535 || *faultSecs > 65535 || *power > 65535 {
		return fmt.Errorf("命令行数值参数超出协议范围")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return simdc589.Run(ctx, *gateway, *once, simdc589.Args{
		BoardID:               *boardID,
		HardwareVersion:       *hardware,
		SoftwareID:            *softwareID,
		SoftwareVersion:       uint16(*softwareVer),
		ModuleID:              *module,
		SIM:                   *sim,
		Signal:                uint8(*signalVal),
		Ports:                 uint8(*ports),
		HeartbeatSeconds:      uint16(*heartbeatSecs),
		Scenario:              *scenario,
		ReconnectAfterSeconds: uint16(*reconnectSecs),
		FaultAfterSeconds:     uint16(*faultSecs),
		PowerDeciwatts:        uint16(*power),
		ControlAddr:           *control,
		TUI:                   *tui,
		StateFile:             *stateFile,
		ImportGoState:         *importGoState,
	})
}
