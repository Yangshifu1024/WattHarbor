// Package main 提供 WattHarbor Gateway 独立入口，装配 gnet DC589/TCP 与 Laravel Go 内网 HTTP。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"wattharbor/bootstrap"
)

const version = "0.1.0-go"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "gateway 执行失败: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("gateway", flag.ContinueOnError)
	showVer := fs.Bool("version", false, "输出版本信息")
	cfg := bootstrap.DefaultGatewayConfigFromEnv(version)
	fs.StringVar(&cfg.DC589Addr, "dc589-addr", cfg.DC589Addr, "DC589 设备 TCP 监听地址")
	fs.StringVar(&cfg.InternalAddr, "internal-addr", cfg.InternalAddr, "受控内网 HTTP 监听地址")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVer {
		fmt.Printf("gateway %s\n", version)
		return nil
	}
	return bootstrap.RunGateway(context.Background(), cfg)
}
