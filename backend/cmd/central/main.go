// Package main 提供 WattHarbor Central 应用入口，基于 go.laravel.com/console 与 laravel.Command
// 统一托管 serve、migrate、migrate:status、provision-runtime、dev-seed、dev-prepare 与 version 子命令。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"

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

func newCLIApp() (*laravel.App, error) {
	return laravel.New(laravel.Options{
		Env: config.NewEnv(map[string]string{
			"APP_ENV":     "production",
			"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			"LOG_CHANNEL": "stderr",
		}),
		Commands: []laravel.Command{
			&serveCommand{},
			&migrateCommand{},
			&migrateStatusCommand{},
			&provisionRuntimeCommand{},
			&devSeedCommand{},
			&devPrepareCommand{},
			&versionCommand{},
		},
	})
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
	}

	app, err := newCLIApp()
	if err != nil {
		return err
	}
	defer func() { _ = app.Close() }()

	c := console.New(os.Stdin, os.Stdout, os.Stderr)
	if err := app.Call(context.Background(), c, args...); err != nil {
		var exitErr *console.ExitError
		if errors.As(err, &exitErr) && exitErr.Err == nil {
			return fmt.Errorf("命令退出码 %d", exitErr.Code)
		}
		return err
	}
	return nil
}

type serveCommand struct {
	cfg               central.Config
	rawAutoStopUnix   string
	parseClockApplied bool
}

func (*serveCommand) Name() string { return "serve" }
func (*serveCommand) Description() string {
	return "启动 Central 公开与内网双 HTTP 服务及后台任务"
}
func (*serveCommand) LongRunning() bool { return true }
func (cmd *serveCommand) Flags(fs *flag.FlagSet) {
	cmd.cfg = central.ConfigFromEnv(version)
	bindServeFlags(fs, &cmd.cfg)
	cmd.rawAutoStopUnix = os.Getenv("TEST_LONG_ORDER_SCAN_UNIX")
	cmd.parseClockApplied = true
}

func (cmd *serveCommand) Run(ctx context.Context, _ *console.Console) error {
	if cmd.rawAutoStopUnix != "" {
		ts, err := strconv.ParseInt(cmd.rawAutoStopUnix, 10, 64)
		if err != nil {
			return fmt.Errorf("TEST_LONG_ORDER_SCAN_UNIX 无效: %w", err)
		}
		fixedAt := time.Unix(ts, 0).UTC()
		cmd.cfg.AutoStopClock = func() time.Time { return fixedAt }
	}
	return central.Run(ctx, cmd.cfg)
}

type migrateCommand struct{}

func (*migrateCommand) Name() string { return "migrate" }
func (*migrateCommand) Description() string {
	return "基于 go.laravel.com/schema 非交互执行 wattharbor 迁移"
}
func (*migrateCommand) Run(ctx context.Context, _ *console.Console) error {
	return migrations.Run(ctx)
}

type migrateStatusCommand struct{}

func (*migrateStatusCommand) Name() string { return "migrate:status" }
func (*migrateStatusCommand) Description() string {
	return "查看 wattharbor 各 Schema 迁移版本状态"
}
func (*migrateStatusCommand) Run(ctx context.Context, c *console.Console) error {
	statuses, err := migrations.Status(ctx)
	if err != nil {
		return err
	}
	for _, st := range statuses {
		state := "pending"
		if st.Batch > 0 {
			state = fmt.Sprintf("ran (batch %d)", st.Batch)
		}
		c.Infof("%s\t%s", st.Name, state)
	}
	return nil
}

type provisionRuntimeCommand struct{}

func (*provisionRuntimeCommand) Name() string { return "provision-runtime" }
func (*provisionRuntimeCommand) Description() string {
	return "初始化或更新 wattharbor_app 最小权限运行账号"
}
func (*provisionRuntimeCommand) Run(ctx context.Context, _ *console.Console) error {
	opts, err := parseProvisionRuntimeOptions(nil)
	if err != nil {
		return err
	}
	return dbops.RunProvisionRuntime(ctx, opts)
}

type devSeedCommand struct {
	opts seed.Options
}

func (*devSeedCommand) Name() string        { return "dev-seed" }
func (*devSeedCommand) Description() string { return "清理或幂等重建本地开发示例数据" }
func (cmd *devSeedCommand) Flags(fs *flag.FlagSet) {
	cmd.opts = seed.Options{
		DatabaseURL: os.Getenv("DATABASE_URL"),
		BaselineNow: os.Getenv("BASELINE_NOW"),
	}
	fs.StringVar(&cmd.opts.DatabaseURL, "database-url", cmd.opts.DatabaseURL, "Central 数据库连接串")
	fs.BoolVar(&cmd.opts.Clean, "clean", false, "仅移除已有开发示例数据")
	fs.StringVar(&cmd.opts.BaselineNow, "baseline-now", cmd.opts.BaselineNow, "固定造数参考时刻（RFC3339）")
}
func (cmd *devSeedCommand) Run(ctx context.Context, _ *console.Console) error {
	return seed.Run(ctx, cmd.opts)
}

type devPrepareCommand struct {
	opts prepare.Options
}

func (*devPrepareCommand) Name() string        { return "dev-prepare" }
func (*devPrepareCommand) Description() string { return "调用管理端 API 准备联调前置状态" }
func (cmd *devPrepareCommand) Flags(fs *flag.FlagSet) {
	cmd.opts = prepare.Options{
		APIBaseURL: os.Getenv("DEV_API_BASE_URL"),
		Username:   os.Getenv("ADMIN_BOOTSTRAP_USER"),
		Password:   os.Getenv("ADMIN_BOOTSTRAP_PASSWORD"),
	}
	fs.StringVar(&cmd.opts.APIBaseURL, "api-base-url", cmd.opts.APIBaseURL, "Central API 基址")
	fs.StringVar(&cmd.opts.Username, "username", cmd.opts.Username, "管理员登录账号")
	fs.StringVar(&cmd.opts.Password, "password", cmd.opts.Password, "管理员登录密码")
}
func (cmd *devPrepareCommand) Run(ctx context.Context, _ *console.Console) error {
	return prepare.Run(ctx, cmd.opts)
}

type versionCommand struct{}

func (*versionCommand) Name() string        { return "version" }
func (*versionCommand) Description() string { return "输出 Central 版本号" }
func (*versionCommand) Run(_ context.Context, _ *console.Console) error {
	fmt.Printf("central %s\n", version)
	return nil
}

func bindServeFlags(fs *flag.FlagSet, cfg *central.Config) {
	fs.StringVar(&cfg.PublicAddr, "http-addr", cfg.PublicAddr, "公开 HTTP 监听地址")
	fs.StringVar(&cfg.InternalAddr, "internal-addr", cfg.InternalAddr, "受控内网 HTTP 监听地址")
	fs.StringVar(&cfg.DatabaseURL, "database-url", cfg.DatabaseURL, "Central 数据库连接串")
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
}

func parseServeConfig(args []string) (central.Config, error) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfg := central.ConfigFromEnv(version)
	bindServeFlags(fs, &cfg)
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
		BaselineNow: os.Getenv("BASELINE_NOW"),
	}
	fs.StringVar(&opts.DatabaseURL, "database-url", opts.DatabaseURL, "Central 数据库连接串")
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

func printUsage() {
	fmt.Println("用法: central <serve|migrate|migrate:status|provision-runtime|dev-seed|dev-prepare|version>")
}
