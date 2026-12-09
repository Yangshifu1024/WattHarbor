package main

import (
	"testing"
	"time"
)

func TestParseServeConfigWithSimulationAndClockEnv(t *testing.T) {
	t.Setenv("TEST_LONG_ORDER_SCAN_UNIX", "1700000000")
	cfg, err := parseServeConfig([]string{
		"--database-url", "mysql://localhost/wattharbor",
		"--redis-url", "redis://localhost",
		"--mysql-ca", "ca.pem",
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
		"--mysql-ca", "ca.pem",
		"--clean",
		"--baseline-now", "2026-05-01T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("parseDevSeedOptions 失败: %v", err)
	}
	if !opts.Clean || opts.BaselineNow != "2026-05-01T00:00:00Z" || opts.MySQLCAPath != "ca.pem" {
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

func TestParseMaintainPartitionsOptions(t *testing.T) {
	opts, err := parseMaintainPartitionsOptions([]string{
		"--database-url", "mysql://localhost/wattharbor",
		"--mysql-ca", "ca.pem",
		"--through", "2028-06",
		"--apply",
	})
	if err != nil {
		t.Fatalf("parseMaintainPartitionsOptions 失败: %v", err)
	}
	if !opts.Apply || opts.Through != "2028-06" || opts.MySQLCAPath != "ca.pem" {
		t.Fatalf("maintain-partitions 参数解析异常: %+v", opts)
	}
}
