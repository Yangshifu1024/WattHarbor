package main

import (
	"testing"
	"time"
)

func TestParseServeConfigWithSimulationAndClockEnv(t *testing.T) {
	t.Setenv("TEST_LONG_ORDER_SCAN_UNIX", "1700000000")
	cfg, err := parseServeConfig([]string{
		"--database-url", "mysql://localhost/central_db",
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
		"--database-url", "mysql://localhost/central_db",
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
