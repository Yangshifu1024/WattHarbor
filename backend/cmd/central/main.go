// Package main 提供 WattHarbor Central 应用入口，支持 serve、migrate、provision-runtime、maintain-partitions、dev-seed 与 dev-prepare 子命令。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	"wattharbor/internal/central"
	"wattharbor/internal/devtools/prepare"
	"wattharbor/internal/devtools/seed"
	"wattharbor/internal/platform/dbops"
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
		cfg, err := parseServeConfig(args[1:])
		if err != nil {
			return err
		}
		return central.Run(context.Background(), cfg)
	case "migrate":
		fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
		caPath := fs.String("mysql-ca", os.Getenv("MYSQL_CA_PATH"), "可选的 MySQL 服务端 CA 证书路径")
		migrationsDir := fs.String("migrations-dir", "", "可选的外部 Goose SQL 迁移目录（默认使用二进制内嵌迁移）")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return migrations.Run(context.Background(), *caPath, *migrationsDir)
	case "provision-runtime":
		opts, err := parseProvisionRuntimeOptions(args[1:])
		if err != nil {
			return err
		}
		return dbops.RunProvisionRuntime(context.Background(), opts)
	case "maintain-partitions":
		opts, err := parseMaintainPartitionsOptions(args[1:])
		if err != nil {
			return err
		}
		return dbops.RunMaintainPartitions(context.Background(), opts)
	case "dev-seed":
		opts, err := parseDevSeedOptions(args[1:])
		if err != nil {
			return err
		}
		return seed.Run(context.Background(), opts)
	case "dev-prepare":
		opts, err := parseDevPrepareOptions(args[1:])
		if err != nil {
			return err
		}
		return prepare.Run(context.Background(), opts)
	default:
		printUsage()
		return fmt.Errorf("未知子命令: %s", args[0])
	}
}

func parseServeConfig(args []string) (central.Config, error) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfg := central.ConfigFromEnv(version)
	fs.StringVar(&cfg.PublicAddr, "http-addr", cfg.PublicAddr, "公开 HTTP 监听地址")
	fs.StringVar(&cfg.InternalAddr, "internal-addr", cfg.InternalAddr, "受控内网 HTTP 监听地址")
	fs.StringVar(&cfg.DatabaseURL, "database-url", cfg.DatabaseURL, "Central 数据库连接串")
	fs.StringVar(&cfg.MySQLCAPath, "mysql-ca", cfg.MySQLCAPath, "可选的 MySQL CA 证书路径")
	fs.IntVar(&cfg.DBMaxOpenConns, "db-max-open-conns", cfg.DBMaxOpenConns, "数据库连接池最大连接数")
	fs.StringVar(&cfg.RedisCacheURL, "redis-url", cfg.RedisCacheURL, "缓存 Redis 连接串")
	fs.StringVar(&cfg.RedisStreamURL, "stream-url", cfg.RedisStreamURL, "业务事件流 Redis 连接串")
	fs.StringVar(&cfg.JWTSecret, "jwt-secret", cfg.JWTSecret, "JWT 签名密钥")
	fs.StringVar(&cfg.ServiceToken, "service-token", cfg.ServiceToken, "内网服务通信令牌")
	fs.StringVar(&cfg.GatewayRemoteURL, "gateway-remote-url", cfg.GatewayRemoteURL, "受控 Gateway 内部 HTTP 地址")
	fs.StringVar(&cfg.LoginMode, "login-mode", cfg.LoginMode, "用户登录渠道: wechat 或 development")
	fs.StringVar(&cfg.PaymentMode, "payment-mode", cfg.PaymentMode, "支付渠道模式: disabled, simulation 或 wechat_direct")
	fs.StringVar(&cfg.WechatPayment.MerchantID, "merchant", cfg.WechatPayment.MerchantID, "微信商户号")
	fs.StringVar(&cfg.WechatPayment.CertSerial, "serial", cfg.WechatPayment.CertSerial, "微信商户证书序列号")
	fs.StringVar(&cfg.WechatPayment.APIv3Key, "key", cfg.WechatPayment.APIv3Key, "微信 APIv3 密钥")
	fs.StringVar(&cfg.WechatPayment.PrivateKeyPath, "private-key", cfg.WechatPayment.PrivateKeyPath, "微信商户私钥路径")
	fs.StringVar(&cfg.WechatPayment.NotifyURL, "notify-url", cfg.WechatPayment.NotifyURL, "微信支付异步通知地址")
	fs.StringVar(&cfg.WechatAppID, "wechat-app-id", cfg.WechatAppID, "微信小程序 AppID")
	fs.StringVar(&cfg.WechatSecret, "wechat-secret", cfg.WechatSecret, "微信小程序 AppSecret")
	fs.StringVar(&cfg.ExportDir, "export-dir", cfg.ExportDir, "导出文件存储目录")
	fs.StringVar(&cfg.WebRoot, "web-root", cfg.WebRoot, "内置前端静态目录（含 admin 与 h5）")
	fs.StringVar(&cfg.AdminTrustedProxies, "admin-trusted-proxies", cfg.AdminTrustedProxies, "逗号分隔的受可信代理 IP 或网段")
	fs.StringVar(&cfg.AdminBootstrapUser, "admin-bootstrap-user", cfg.AdminBootstrapUser, "空库初始化管理员用户名")
	fs.StringVar(&cfg.AdminBootstrapPassword, "admin-bootstrap-password", cfg.AdminBootstrapPassword, "空库初始化管理员密码")
	if err := fs.Parse(args); err != nil {
		return central.Config{}, err
	}
	if raw := os.Getenv("TEST_LONG_ORDER_SCAN_UNIX"); raw != "" {
		ts, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return central.Config{}, fmt.Errorf("TEST_LONG_ORDER_SCAN_UNIX 无效: %w", err)
		}
		fixedAt := time.Unix(ts, 0).UTC()
		cfg.AutoStopClock = func() time.Time { return fixedAt }
	}
	return cfg, nil
}

func parseDevSeedOptions(args []string) (seed.Options, error) {
	fs := flag.NewFlagSet("dev-seed", flag.ContinueOnError)
	opts := seed.Options{
		DatabaseURL: os.Getenv("DATABASE_URL"),
		MySQLCAPath: os.Getenv("MYSQL_CA_PATH"),
		BaselineNow: os.Getenv("BASELINE_NOW"),
	}
	fs.StringVar(&opts.DatabaseURL, "database-url", opts.DatabaseURL, "Central 数据库连接串")
	fs.StringVar(&opts.MySQLCAPath, "mysql-ca", opts.MySQLCAPath, "MySQL CA 证书路径")
	fs.BoolVar(&opts.Clean, "clean", false, "仅移除已有开发示例数据")
	fs.StringVar(&opts.BaselineNow, "baseline-now", opts.BaselineNow, "固定造数参考时刻（RFC3339）")
	if err := fs.Parse(args); err != nil {
		return seed.Options{}, err
	}
	return opts, nil
}

func parseDevPrepareOptions(args []string) (prepare.Options, error) {
	fs := flag.NewFlagSet("dev-prepare", flag.ContinueOnError)
	opts := prepare.Options{
		APIBaseURL: os.Getenv("DEV_API_BASE_URL"),
		Username:   os.Getenv("ADMIN_BOOTSTRAP_USER"),
		Password:   os.Getenv("ADMIN_BOOTSTRAP_PASSWORD"),
	}
	fs.StringVar(&opts.APIBaseURL, "api-base-url", opts.APIBaseURL, "Central API 基址")
	fs.StringVar(&opts.Username, "username", opts.Username, "管理员登录账号")
	fs.StringVar(&opts.Password, "password", opts.Password, "管理员登录密码")
	if err := fs.Parse(args); err != nil {
		return prepare.Options{}, err
	}
	return opts, nil
}

func parseProvisionRuntimeOptions(args []string) (dbops.ProvisionOptions, error) {
	if len(args) > 0 {
		return dbops.ProvisionOptions{}, fmt.Errorf("用法: central provision-runtime（不接受额外参数）")
	}
	return dbops.ProvisionOptions{
		MySQLSocket:  os.Getenv("MYSQL_SOCKET"),
		MySQLHost:    os.Getenv("MYSQL_HOST"),
		MySQLPort:    os.Getenv("MYSQL_PORT"),
		RootPassword: os.Getenv("MYSQL_ROOT_PASSWORD"),
		AppPassword:  os.Getenv("DB_APP_PASSWORD"),
	}, nil
}

func parseMaintainPartitionsOptions(args []string) (dbops.PartitionOptions, error) {
	fs := flag.NewFlagSet("maintain-partitions", flag.ContinueOnError)
	opts := dbops.PartitionOptions{
		DatabaseURL: os.Getenv("DATABASE_URL"),
		MySQLCAPath: os.Getenv("MYSQL_CA_PATH"),
	}
	fs.StringVar(&opts.DatabaseURL, "database-url", opts.DatabaseURL, "Central 数据库连接串")
	fs.StringVar(&opts.MySQLCAPath, "mysql-ca", opts.MySQLCAPath, "MySQL CA 证书路径")
	fs.StringVar(&opts.Through, "through", "", "扩展截止月份 (YYYY-MM，默认向后 12 个月)")
	fs.BoolVar(&opts.Apply, "apply", false, "执行分区扩展（默认仅预览）")
	if err := fs.Parse(args); err != nil {
		return dbops.PartitionOptions{}, err
	}
	return opts, nil
}

func printUsage() {
	fmt.Println("用法: central <serve|migrate|provision-runtime|maintain-partitions|dev-seed|dev-prepare|version>")
}
