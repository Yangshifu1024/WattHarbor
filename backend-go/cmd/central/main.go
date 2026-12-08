// Package main 提供 WattHarbor Central 应用入口，支持 serve、migrate 与 dev-seed 子命令。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"wattharbor/bootstrap"
	"wattharbor/internal/platform/migrations"
)

const version = "0.1.0-go"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "central 执行失败: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		printUsage()
		return nil
	}
	switch args[0] {
	case "--version", "-v", "version":
		fmt.Printf("central %s\n", version)
		return nil
	case "--help", "-h", "help":
		printUsage()
		return nil
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ContinueOnError)
		cfg := bootstrap.DefaultCentralConfigFromEnv(version)
		fs.StringVar(&cfg.PublicAddr, "http-addr", cfg.PublicAddr, "公开 HTTP 监听地址")
		fs.StringVar(&cfg.InternalAddr, "internal-addr", cfg.InternalAddr, "受控内网 HTTP 监听地址")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return bootstrap.RunCentral(context.Background(), cfg)
	case "migrate":
		fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
		schemaRaw := fs.String("schema", "all", "迁移目标: all, gateway_db, central_db, worker_db, unified")
		caPath := fs.String("mysql-ca", os.Getenv("MYSQL_CA_PATH"), "MySQL 服务端 CA 证书路径")
		migrationsDir := fs.String("migrations-dir", "", "Goose SQL 迁移目录（默认自动定位 backend/migrations）")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		sel, err := migrations.ParseSelection(*schemaRaw)
		if err != nil {
			return err
		}
		return migrations.Run(context.Background(), sel, *caPath, *migrationsDir)
	case "dev-seed":
		return fmt.Errorf("dev-seed 将在 Phase 3 业务用例迁入后启用")
	default:
		printUsage()
		return fmt.Errorf("未知子命令: %s", args[0])
	}
}

func printUsage() {
	fmt.Println("用法: central <serve|migrate|dev-seed|version>")
}
