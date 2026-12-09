// Package mysql 提供按需 CA 校验证书与主机名的 MySQL 连接池、会话时区及事务隔离级别封装。
package mysql

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
)

// Isolation 表示新建 MySQL 会话默认采用的事务隔离级别。
type Isolation uint8

const (
	// IsolationRepeatableRead 表示常规业务连接池使用的可重复读隔离级别。
	IsolationRepeatableRead Isolation = iota
	// IsolationReadCommitted 表示设备事件与业务重放连接池使用的读已提交隔离级别。
	IsolationReadCommitted
)

// PoolLimits 定义单个 MySQL 连接池的连接预算与生命周期限制。
type PoolLimits struct {
	// MaxConnections 为池内允许的最大连接数，必须大于 0。
	MaxConnections int
	// MaxLifetime 为单条连接的最大存活时长；<= 0 表示不限制。
	MaxLifetime time.Duration
	// IdleTimeout 为空闲连接的最大保留时长；<= 0 表示不限制。
	IdleTimeout time.Duration
}

// DefaultPoolLimits 返回与原基础设施一致的默认连接池预算（20 连接、30 分钟存活、5 分钟空闲）。
func DefaultPoolLimits() PoolLimits {
	return PoolLimits{
		MaxConnections: 20,
		MaxLifetime:    30 * time.Minute,
		IdleTimeout:    5 * time.Minute,
	}
}

// RegisterCA 读取指定路径的 PEM 根证书并注册启用服务器证书及主机名校验的 TLS 配置。
// 入参 caPath 必须指向包含合法 PEM 证书的文件；返回注册后的 TLS 配置名称与可能的错误。
func RegisterCA(caPath string) (string, error) {
	trimmed := strings.TrimSpace(caPath)
	if trimmed == "" {
		return "", errors.New("必须提供 MySQL CA 文件")
	}
	pemBytes, err := os.ReadFile(trimmed) //nolint:gosec // 读取运维显式配置的 MySQL CA 证书路径
	if err != nil {
		return "", fmt.Errorf("读取 MySQL CA 文件失败: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return "", errors.New("MySQL CA 文件不包含有效的 PEM 证书")
	}
	sum := sha256.Sum256(pemBytes)
	name := "wh-ca-" + hex.EncodeToString(sum[:8])
	if err := mysqldriver.RegisterTLSConfig(name, &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}); err != nil {
		return "", fmt.Errorf("注册 MySQL TLS 配置失败: %w", err)
	}
	return name, nil
}

// BuildConfig 将 mysql:// URL 解析为强制 UTC、指定隔离级别与受控参数的驱动配置。
// 入参 rawURL 为连接串，tlsName 为已注册的 TLS 配置名，isolation 为会话默认隔离级别，
// multiStatements 仅允许在迁移专用连接中启用。
func BuildConfig(rawURL, tlsName string, isolation Isolation, multiStatements bool) (*mysqldriver.Config, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, errors.New("MySQL URL 配置无效")
	}
	if parsed.Scheme != "mysql" || parsed.Host == "" {
		return nil, errors.New("MySQL URL 必须包含 mysql 协议与主机地址")
	}
	database := strings.TrimPrefix(parsed.Path, "/")
	if database == "" || strings.Contains(database, "/") {
		return nil, errors.New("MySQL URL 必须指定单一数据库名称")
	}
	host := parsed.Hostname()
	port := parsed.Port()
	if host == "" {
		return nil, errors.New("MySQL URL 缺少主机名")
	}
	if port == "" {
		port = "3306"
	}
	password, _ := parsed.User.Password()
	isolationValue := "'REPEATABLE-READ'"
	if isolation == IsolationReadCommitted {
		isolationValue = "'READ-COMMITTED'"
	}

	cfg := mysqldriver.NewConfig()
	cfg.User = parsed.User.Username()
	cfg.Passwd = password
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(host, port)
	cfg.DBName = database
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.Timeout = 5 * time.Second
	cfg.ReadTimeout = 30 * time.Second
	cfg.WriteTimeout = 30 * time.Second
	// 与现有 Go/Rust 约定对齐：UPDATE 仅统计实际发生变更的行数，避免幂等更新误判。
	cfg.ClientFoundRows = false
	cfg.MultiStatements = multiStatements
	if tlsName != "" {
		cfg.TLSConfig = tlsName
	} else {
		cfg.TLSConfig = "false"
	}
	cfg.Params = map[string]string{
		"time_zone":             "'+00:00'",
		"transaction_isolation": isolationValue,
		"sql_mode":              "'STRICT_TRANS_TABLES,NO_ENGINE_SUBSTITUTION'",
	}
	return cfg, nil
}

// Connect 建立 MySQL 连接池并完成连通性探测。
// 当 caPath 非空时，无论 URL 是否带有 TLS 查询参数均强制启用 TLS 1.2+ 与证书链/主机名校验；
// 当 caPath 为空时（容器内网直连场景），显式关闭 TLS（tls=false）。
func Connect(ctx context.Context, rawURL, caPath string, limits PoolLimits, isolation Isolation) (*sql.DB, error) {
	if limits.MaxConnections <= 0 {
		return nil, errors.New("MySQL 池连接上限必须为正")
	}
	var tlsName string
	if strings.TrimSpace(caPath) != "" {
		var err error
		tlsName, err = RegisterCA(caPath)
		if err != nil {
			return nil, err
		}
	}
	cfg, err := BuildConfig(rawURL, tlsName, isolation, false)
	if err != nil {
		return nil, err
	}
	return openAndPing(ctx, cfg, limits)
}

// ConnectForMigration 建立迁移专用的 MySQL 连接池（允许执行多语句 DDL 脚本，保持至少 2 条连接以便并行持有 GET_LOCK 与执行 Goose 迁移）。
// 该连接池不得用于常规业务读写；caPath 非空时启用 TLS 校验，为空时容器内网直连。
func ConnectForMigration(ctx context.Context, rawURL, caPath string) (*sql.DB, error) {
	var tlsName string
	if strings.TrimSpace(caPath) != "" {
		var err error
		tlsName, err = RegisterCA(caPath)
		if err != nil {
			return nil, err
		}
	}
	cfg, err := BuildConfig(rawURL, tlsName, IsolationRepeatableRead, true)
	if err != nil {
		return nil, err
	}
	return openAndPing(ctx, cfg, PoolLimits{
		MaxConnections: 2,
		MaxLifetime:    15 * time.Minute,
		IdleTimeout:    5 * time.Minute,
	})
}

func openAndPing(ctx context.Context, cfg *mysqldriver.Config, limits PoolLimits) (*sql.DB, error) {
	connector, err := mysqldriver.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("构造 MySQL 连接器失败: %w", err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(limits.MaxConnections)
	db.SetMaxIdleConns(limits.MaxConnections)
	if limits.MaxLifetime > 0 {
		db.SetConnMaxLifetime(limits.MaxLifetime)
	}
	if limits.IdleTimeout > 0 {
		db.SetConnMaxIdleTime(limits.IdleTimeout)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("连接 MySQL 失败: %w", err)
	}
	return db, nil
}

// Ping 对连接池执行连通性探测，超时由调用方传入的 ctx 控制。
func Ping(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errors.New("MySQL 连接池未初始化")
	}
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("MySQL PING 失败: %w", err)
	}
	return nil
}

// BeginReadCommitted 在当前连接池上开启仅针对本次事务的 READ COMMITTED 事务。
// 调用方负责 Commit 或 Rollback，事务结束后连接恢复池默认隔离级别。
func BeginReadCommitted(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	return db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

// BeginRepeatableRead 在当前连接池上开启 REPEATABLE READ 事务，由调用方负责提交或回滚。
func BeginRepeatableRead(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	return db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
}
