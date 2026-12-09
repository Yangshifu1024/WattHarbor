package mysql

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRegisterCAValidation(t *testing.T) {
	if _, err := RegisterCA(""); err == nil {
		t.Fatal("空 CA 路径必须报错")
	}
	if _, err := RegisterCA(filepath.Join(t.TempDir(), "missing.pem")); err == nil {
		t.Fatal("不存在的 CA 文件必须报错")
	}
	bad := filepath.Join(t.TempDir(), "bad.pem")
	if err := os.WriteFile(bad, []byte("not-a-pem"), 0o600); err != nil {
		t.Fatalf("写入测试文件失败: %v", err)
	}
	if _, err := RegisterCA(bad); err == nil {
		t.Fatal("无效 PEM 内容必须报错")
	}

	good := writeSelfSignedCAPEM(t)
	name, err := RegisterCA(good)
	if err != nil {
		t.Fatalf("合法 PEM 应注册成功: %v", err)
	}
	if name == "" {
		t.Fatal("期望返回非空 TLS 配置名")
	}
}

func TestBuildConfigEnforcesUTCAndFlags(t *testing.T) {
	cfg, err := BuildConfig("mysql://wattharbor:secret@127.0.0.1:3307/wattharbor?ssl-mode=DISABLED", "wh-ca-test", IsolationReadCommitted, false)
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
	if cfg.TLSConfig != "wh-ca-test" {
		t.Fatalf("期望强制绑定自定义 TLS，实际为 %q", cfg.TLSConfig)
	}
	if cfg.Params["time_zone"] != "'+00:00'" || cfg.Params["transaction_isolation"] != "'READ-COMMITTED'" {
		t.Fatalf("会话参数不符合预期: %+v", cfg.Params)
	}

	plainCfg, err := BuildConfig("mysql://wattharbor:secret@mysql/wattharbor", "", IsolationRepeatableRead, false)
	if err != nil {
		t.Fatalf("解析无 TLS URL 失败: %v", err)
	}
	if plainCfg.TLSConfig != "false" {
		t.Fatalf("空 tlsName 必须显式设置 TLSConfig=\"false\"，实际为 %q", plainCfg.TLSConfig)
	}

	migCfg, err := BuildConfig("mysql://wattharbor:secret@mysql/wattharbor", "wh-ca-test", IsolationRepeatableRead, true)
	if err != nil {
		t.Fatalf("解析默认端口 URL 失败: %v", err)
	}
	if migCfg.Addr != "mysql:3306" || !migCfg.MultiStatements || migCfg.Params["transaction_isolation"] != "'REPEATABLE-READ'" {
		t.Fatalf("迁移配置不符合预期: %+v", migCfg)
	}

	for _, invalid := range []string{
		"postgres://127.0.0.1/db",
		"mysql://127.0.0.1",
		"mysql:///db",
		"mysql://127.0.0.1/a/b",
	} {
		if _, err := BuildConfig(invalid, "wh-ca-test", IsolationRepeatableRead, false); err == nil {
			t.Fatalf("无效 URL %q 应返回错误", invalid)
		}
	}
}

func TestConnectRejectsInvalidPoolLimits(t *testing.T) {
	ca := writeSelfSignedCAPEM(t)
	if _, err := Connect(context.Background(), "mysql://u:p@127.0.0.1:3306/db", ca, PoolLimits{MaxConnections: 0}, IsolationRepeatableRead); err == nil {
		t.Fatal("MaxConnections <= 0 必须返回错误")
	}
}

func writeSelfSignedCAPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成测试密钥失败: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "WattHarbor Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("签发测试证书失败: %v", err)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("写入测试证书失败: %v", err)
	}
	return path
}
