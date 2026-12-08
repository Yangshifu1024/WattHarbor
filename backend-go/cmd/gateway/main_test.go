package main

import "testing"

func TestParseGatewayFlagsParity(t *testing.T) {
	cfg, showVer, err := parseGatewayFlags([]string{
		"--dc589-addr", "127.0.0.1:9101",
		"--http-addr", "127.0.0.1:8083",
		"--device-max-connections", "5000",
		"--database-url", "mysql://localhost/gateway_db",
		"--unified-database",
		"--mysql-ca", "ca.pem",
		"--db-max-open-conns", "30",
		"--redis-url", "redis://localhost:6380",
		"--service-token", "tok",
		"--central-internal-url", "http://127.0.0.1:8081",
	})
	if err != nil {
		t.Fatalf("parseGatewayFlags 失败: %v", err)
	}
	if showVer || cfg.InternalAddr != "127.0.0.1:8083" || !cfg.UnifiedDatabase || cfg.DeviceMaxConnections != 5000 || cfg.DBMaxOpenConns != 30 {
		t.Fatalf("Gateway CLI 参数解析异常: %+v", cfg)
	}
}
