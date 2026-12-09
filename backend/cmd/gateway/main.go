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
	cfg, showVer, err := parseGatewayFlags(args)
	if err != nil {
		return err
	}
	if showVer {
		fmt.Printf("gateway %s\n", version)
		return nil
	}
	return bootstrap.RunGateway(context.Background(), cfg)
}

func parseGatewayFlags(args []string) (bootstrap.GatewayConfig, bool, error) {
	fs := flag.NewFlagSet("gateway", flag.ContinueOnError)
	showVer := fs.Bool("version", false, "输出版本信息")
	cfg := bootstrap.DefaultGatewayConfigFromEnv(version)
	fs.StringVar(&cfg.DC589Addr, "dc589-addr", cfg.DC589Addr, "DC589 设备 TCP 监听地址")
	fs.StringVar(&cfg.InternalAddr, "http-addr", cfg.InternalAddr, "受控内网 HTTP 监听地址")
	fs.StringVar(&cfg.InternalAddr, "internal-addr", cfg.InternalAddr, "受控内网 HTTP 监听地址（兼容别名）")
	fs.IntVar(&cfg.DeviceMaxConnections, "device-max-connections", cfg.DeviceMaxConnections, "设备 TCP 并发连接数上限")
	fs.StringVar(&cfg.DatabaseURL, "database-url", cfg.DatabaseURL, "Gateway 数据库连接串")
	fs.BoolVar(&cfg.UnifiedDatabase, "unified-database", cfg.UnifiedDatabase, "单库部署写入 gateway_event_outbox")
	fs.StringVar(&cfg.MySQLCAPath, "mysql-ca", cfg.MySQLCAPath, "MySQL 服务端 CA 证书路径")
	fs.IntVar(&cfg.DBMaxOpenConns, "db-max-open-conns", cfg.DBMaxOpenConns, "数据库连接池最大连接数")
	fs.StringVar(&cfg.RedisStreamURL, "redis-url", cfg.RedisStreamURL, "设备事件 Redis Stream 连接串")
	fs.StringVar(&cfg.ServiceToken, "service-token", cfg.ServiceToken, "受控内网服务令牌")
	fs.StringVar(&cfg.CentralInternalURL, "central-internal-url", cfg.CentralInternalURL, "Central 授权接口受控内网根地址")
	if err := fs.Parse(args); err != nil {
		return bootstrap.GatewayConfig{}, false, err
	}
	return cfg, *showVer, nil
}
