// Package dbops 提供面向 wattharbor 单库的运行账号最小权限初始化与月分区在线维护能力。
package dbops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
)

const (
	targetSchema   = "wattharbor"
	runtimeAccount = "'wattharbor_app'@'%'"
)

// ProvisionOptions 描述 `central provision-runtime` 命令的连接与凭据参数。
type ProvisionOptions struct {
	MySQLSocket  string
	MySQLHost    string
	MySQLPort    string
	RootPassword string
	AppPassword  string
	Stdout       io.Writer
}

// BuildProvisionStatements 校验密码并生成只授予 wattharbor 单库 DML 权限的 SQL 语句序列。
func BuildProvisionStatements(rootPassword, appPassword string) ([]string, error) {
	if rootPassword == "" || strings.ContainsRune(rootPassword, '\x00') {
		return nil, errors.New("MYSQL_ROOT_PASSWORD 不能为空且不能包含 NUL 字符")
	}
	if appPassword == "" || strings.ContainsRune(appPassword, '\x00') {
		return nil, errors.New("DB_APP_PASSWORD 不能为空且不能包含 NUL 字符")
	}
	escapedPassword := strings.ReplaceAll(appPassword, "'", "''")
	exactSchema := strings.ReplaceAll(targetSchema, "_", `\_`)
	return []string{
		"SET SESSION sql_mode='NO_BACKSLASH_ESCAPES'",
		fmt.Sprintf("CREATE USER IF NOT EXISTS %s IDENTIFIED BY '%s'", runtimeAccount, escapedPassword),
		fmt.Sprintf("ALTER USER %s IDENTIFIED BY '%s'", runtimeAccount, escapedPassword),
		fmt.Sprintf("REVOKE ALL PRIVILEGES, GRANT OPTION FROM %s", runtimeAccount),
		fmt.Sprintf("GRANT SELECT, INSERT, UPDATE, DELETE ON `%s`.* TO %s", exactSchema, runtimeAccount),
	}, nil
}

// RunProvisionRuntime 使用单条物理 MySQL 连接初始化或更新 wattharbor_app 运行账号权限。
// 错误消息不回显 SQL 语句与密码内容，防止凭据泄漏到容器日志。
func RunProvisionRuntime(ctx context.Context, opts ProvisionOptions) error {
	statements, err := BuildProvisionStatements(opts.RootPassword, opts.AppPassword)
	if err != nil {
		return err
	}

	cfg := mysqldriver.NewConfig()
	cfg.User = "root"
	cfg.Passwd = opts.RootPassword
	cfg.AllowNativePasswords = true
	cfg.Timeout = 10 * time.Second
	cfg.ReadTimeout = 30 * time.Second
	cfg.WriteTimeout = 30 * time.Second
	cfg.TLSConfig = "false"

	socket := strings.TrimSpace(opts.MySQLSocket)
	if socket != "" {
		cfg.Net = "unix"
		cfg.Addr = socket
	} else {
		host := strings.TrimSpace(opts.MySQLHost)
		if host == "" {
			host = "127.0.0.1"
		}
		port := strings.TrimSpace(opts.MySQLPort)
		if port == "" {
			port = "3306"
		}
		cfg.Net = "tcp"
		cfg.Addr = net.JoinHostPort(host, port)
	}

	connector, err := mysqldriver.NewConnector(cfg)
	if err != nil {
		return errors.New("构造 MySQL 初始化连接失败")
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	defer func() { _ = db.Close() }()

	runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	conn, err := db.Conn(runCtx)
	if err != nil {
		return errors.New("连接 MySQL 失败；请检查连接地址或 root 权限")
	}
	defer func() { _ = conn.Close() }()

	for _, stmt := range statements {
		if _, err := conn.ExecContext(runCtx, stmt); err != nil {
			return errors.New("初始化运行数据库账号失败；请检查 MySQL 连通性与 root 权限")
		}
	}

	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	_, _ = fmt.Fprintln(stdout, "Runtime database account provisioned.")
	return nil
}
