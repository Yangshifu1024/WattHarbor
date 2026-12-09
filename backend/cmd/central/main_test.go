package main

import (
	"strings"
	"testing"
	"time"
)

func TestParseServeConfigWithSimulationAndClockEnv(t *testing.T) {
	t.Setenv("TEST_LONG_ORDER_SCAN_UNIX", "1700000000")
	cfg, err := parseServeConfig([]string{
		"--database-url", "mysql://localhost/wattharbor",
		"--redis-url", "redis://localhost",
		"--jwt-secret", "fixture-session-secret-at-least-32-bytes",
		"--service-token", "fixture-token",
		"--payment-mode", "simulation",
		"--private-key", "",
		"--login-mode", "development",
		"--admin-trusted-proxies", "127.0.0.1,10.0.0.0/8",
	})
	if err != nil {
		t.Fatalf("parseServeConfig 失败: %v", err)
	}
	if cfg.PaymentMode != "simulation" || cfg.WechatPayment.PrivateKeyPath != "" {
		t.Fatalf("simulation 与空私钥参数解析异常: %+v", cfg.PaymentMode)
	}
	if cfg.LoginMode != "development" || cfg.AdminTrustedProxies != "127.0.0.1,10.0.0.0/8" {
		t.Fatalf("登录模式或受信代理参数异常: %+v", cfg)
	}
	if cfg.AutoStopClock == nil || !cfg.AutoStopClock().Equal(time.Unix(1700000000, 0).UTC()) {
		t.Fatal("TEST_LONG_ORDER_SCAN_UNIX 注入时钟未生效")
	}
}

func TestParseDevSeedOptions(t *testing.T) {
	opts, err := parseDevSeedOptions([]string{
		"--database-url", "mysql://localhost/wattharbor",
		"--clean",
		"--baseline-now", "2026-05-01T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("parseDevSeedOptions 失败: %v", err)
	}
	if !opts.Clean || opts.BaselineNow != "2026-05-01T00:00:00Z" || opts.DatabaseURL != "mysql://localhost/wattharbor" {
		t.Fatalf("dev-seed 参数解析异常: %+v", opts)
	}
}

func TestParseDevPrepareOptions(t *testing.T) {
	t.Setenv("DEV_API_BASE_URL", "http://127.0.0.1:18080/api/v1")
	t.Setenv("ADMIN_BOOTSTRAP_USER", "ops")
	t.Setenv("ADMIN_BOOTSTRAP_PASSWORD", "secret")
	opts, err := parseDevPrepareOptions([]string{
		"--api-base-url", "http://127.0.0.1:28080/api/v1",
	})
	if err != nil {
		t.Fatalf("parseDevPrepareOptions 失败: %v", err)
	}
	if opts.APIBaseURL != "http://127.0.0.1:28080/api/v1" || opts.Username != "ops" || opts.Password != "secret" {
		t.Fatalf("dev-prepare 参数解析异常: %+v", opts)
	}
}

func TestParseProvisionRuntimeRejectsArgs(t *testing.T) {
	if _, err := parseProvisionRuntimeOptions([]string{"--extra"}); err == nil {
		t.Fatal("期望 provision-runtime 拒绝额外参数")
	}
	t.Setenv("MYSQL_SOCKET", "/var/run/mysqld/mysqld.sock")
	t.Setenv("MYSQL_ROOT_PASSWORD", "root-pw")
	t.Setenv("DB_APP_PASSWORD", "app-pw")
	opts, err := parseProvisionRuntimeOptions(nil)
	if err != nil {
		t.Fatalf("parseProvisionRuntimeOptions 失败: %v", err)
	}
	if opts.MySQLSocket != "/var/run/mysqld/mysqld.sock" || opts.RootPassword != "root-pw" || opts.AppPassword != "app-pw" {
		t.Fatalf("provision-runtime 环境变量读取异常: %+v", opts)
	}
}

func TestNewCLIAppAndRunDispatch(t *testing.T) {
	app, err := newCLIApp()
	if err != nil {
		t.Fatalf("newCLIApp 构造失败（可能存在保留命令名冲突）: %v", err)
	}
	if err := app.Close(); err != nil {
		t.Fatalf("关闭 CLI App 失败: %v", err)
	}

	for _, args := range [][]string{
		nil,
		{"--version"},
		{"version"},
		{"--help"},
	} {
		if err := run(args); err != nil {
			t.Fatalf("run(%v) 意外失败: %v", args, err)
		}
	}

	t.Setenv("DATABASE_URL", "")
	if err := run([]string{"migrate"}); err == nil || !strings.Contains(err.Error(), "缺少环境变量 DATABASE_URL") {
		t.Fatalf("期望 migrate 命中缺少 DATABASE_URL 校验，实际: %v", err)
	}
	if err := run([]string{"migrate", "--extra"}); err == nil {
		t.Fatal("期望 migrate 拒绝额外参数")
	}
	if err := run([]string{"migrate:status"}); err == nil || !strings.Contains(err.Error(), "缺少环境变量 DATABASE_URL") {
		t.Fatalf("期望 migrate:status 命中缺少 DATABASE_URL 校验，实际: %v", err)
	}
	if err := run([]string{"dev-seed"}); err == nil || !strings.Contains(err.Error(), "缺少 DATABASE_URL") {
		t.Fatalf("期望 dev-seed 经 newCLIApp 分发并命中缺少 DATABASE_URL 校验，实际: %v", err)
	}
}
