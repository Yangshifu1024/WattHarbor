package mysql

import (
	"context"
	"testing"
	"time"
)

func TestBuildConfigEnforcesUTCAndFlags(t *testing.T) {
	cfg, err := BuildConfig("mysql://wattharbor:secret@127.0.0.1:3307/wattharbor?ssl-mode=DISABLED", IsolationReadCommitted, false)
	if err != nil {
		t.Fatalf("解析合法 URL 失败: %v", err)
	}
	if cfg.Addr != "127.0.0.1:3307" || cfg.DBName != "wattharbor" {
		t.Fatalf("地址或库名不符: addr=%s db=%s", cfg.Addr, cfg.DBName)
	}
	if cfg.User != "wattharbor" || cfg.Passwd != "secret" {
		t.Fatalf("凭据解析不符")
	}
	if !cfg.ParseTime || cfg.Loc != time.UTC {
		t.Fatal("必须强制启用 ParseTime 与 UTC")
	}
	if cfg.ClientFoundRows {
		t.Fatal("ClientFoundRows 必须保持 false")
	}
	if cfg.MultiStatements {
		t.Fatal("普通连接不得启用 MultiStatements")
	}
	if cfg.TLSConfig != "false" {
		t.Fatalf("期望强制关闭 TLS，实际为 %q", cfg.TLSConfig)
	}
	if cfg.Params["time_zone"] != "'+00:00'" || cfg.Params["transaction_isolation"] != "'READ-COMMITTED'" {
		t.Fatalf("会话参数不符合预期: %+v", cfg.Params)
	}

	migCfg, err := BuildConfig("mysql://wattharbor:secret@mysql/wattharbor", IsolationRepeatableRead, true)
	if err != nil {
		t.Fatalf("解析默认端口 URL 失败: %v", err)
	}
	if migCfg.Addr != "mysql:3306" || !migCfg.MultiStatements || migCfg.TLSConfig != "false" || migCfg.Params["transaction_isolation"] != "'REPEATABLE-READ'" {
		t.Fatalf("迁移配置不符合预期: %+v", migCfg)
	}

	for _, invalid := range []string{
		"postgres://127.0.0.1/db",
		"mysql://127.0.0.1",
		"mysql:///db",
		"mysql://127.0.0.1/a/b",
	} {
		if _, err := BuildConfig(invalid, IsolationRepeatableRead, false); err == nil {
			t.Fatalf("无效 URL %q 应返回错误", invalid)
		}
	}
}

func TestConnectRejectsInvalidPoolLimits(t *testing.T) {
	if _, err := Connect(context.Background(), "mysql://u:p@127.0.0.1:3306/db", PoolLimits{MaxConnections: 0}, IsolationRepeatableRead); err == nil {
		t.Fatal("MaxConnections <= 0 必须返回错误")
	}
}
