package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/gateway/tcp"
	"wattharbor/internal/platform/httpapi"
	"wattharbor/internal/platform/metrics"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/redis"
)

// GatewayConfig 描述 Gateway 运行所需的 TCP 监听、内网 HTTP 监听与数据连接配置。
type GatewayConfig struct {
	// DC589Addr 为设备长连接 TCP 监听地址（默认 0.0.0.0:9100）。
	DC589Addr string
	// InternalAddr 为受控内网 HTTP 监听地址（默认 127.0.0.1:8082）。
	InternalAddr string
	// DeviceMaxConnections 为 TCP 并发连接上限（默认 10000）。
	DeviceMaxConnections int
	// UnifiedDatabase 标识是否运行在生产单库模式。
	UnifiedDatabase bool
	// DatabaseURL 为 gateway_db 或生产单库连接串。
	DatabaseURL string
	// MySQLCAPath 为 MySQL CA 证书路径。
	MySQLCAPath string
	// DBMaxOpenConns 为数据库连接池上限。
	DBMaxOpenConns int
	// RedisStreamURL 为设备事件流 Redis 连接串。
	RedisStreamURL string
	// ServiceToken 为内部 HTTP 服务令牌。
	ServiceToken string
	// Version 为当前二进制版本号。
	Version string
}

// DefaultGatewayConfigFromEnv 从环境变量加载 Gateway 配置并应用默认端口和预算。
func DefaultGatewayConfigFromEnv(version string) GatewayConfig {
	maxTCP := 10000
	if raw := os.Getenv("DEVICE_MAX_CONNECTIONS"); raw != "" {
		var parsed int
		if _, err := fmt.Sscanf(raw, "%d", &parsed); err == nil && parsed > 0 {
			maxTCP = parsed
		}
	}
	maxDB := 20
	if raw := os.Getenv("DB_MAX_OPEN_CONNS"); raw != "" {
		var parsed int
		if _, err := fmt.Sscanf(raw, "%d", &parsed); err == nil && parsed > 0 {
			maxDB = parsed
		}
	}
	return GatewayConfig{
		DC589Addr:            firstNonEmpty(os.Getenv("DC589_ADDR"), "0.0.0.0:9100"),
		InternalAddr:         firstNonEmpty(os.Getenv("GATEWAY_INTERNAL_ADDR"), "127.0.0.1:8082"),
		DeviceMaxConnections: maxTCP,
		UnifiedDatabase:      os.Getenv("APP_UNIFIED_DATABASE") == "true",
		DatabaseURL:          os.Getenv("DATABASE_URL_GATEWAY"),
		MySQLCAPath:          os.Getenv("MYSQL_CA_PATH"),
		DBMaxOpenConns:       maxDB,
		RedisStreamURL:       os.Getenv("REDIS_STREAM_URL"),
		ServiceToken:         os.Getenv("SERVICE_TOKEN"),
		Version:              version,
	}
}

// GatewayDeps 定义构建 Gateway Laravel Go 内网 HTTP 应用的依赖。
type GatewayDeps struct {
	ServiceToken string
	Metrics      *metrics.Collector
	TCPLimit     *tcp.ConnectionLimit
	ReadyCheck   func(ctx context.Context) error
	Stopping     *atomic.Bool
	Env          *config.Env
}

// BuildGatewayApp 使用 Laravel Go 构造 Gateway 受控内网 HTTP 服务（:8082）。
// 仅暴露 /health/live、/health/ready、/metrics（拼入 TCP 指标）及服务令牌保护的 /api/v1/internal/*。
func BuildGatewayApp(deps GatewayDeps) (*laravel.App, error) {
	if deps.ServiceToken == "" {
		return nil, errors.New("必须提供非空 SERVICE_TOKEN")
	}
	if deps.Metrics == nil || deps.TCPLimit == nil {
		return nil, errors.New("Metrics 与 TCPLimit 不能为空")
	}
	expectedToken := httpapi.TokenDigest(deps.ServiceToken)
	healthCheck := registerHealthRoutes(deps.Stopping, deps.ReadyCheck)

	return newBareLaravelApp(deps.Env, deps.Metrics, func(route *routing.Router, _ *config.Config) {
		healthCheck(route)
		route.Handle("/metrics", deps.Metrics.Handler(deps.TCPLimit.Metrics))
		internal := route.Prefix("/api/v1/internal").Middleware(httpapi.LaravelServiceTokenMiddleware{
			Expected: expectedToken,
		})
		internal.Get("/ping", func(r *web.Request) *web.Response {
			return httpapi.WebRespond(httpapi.RequestIDFromContext(r.Context()), http.StatusOK, 0, "ok", map[string]string{
				"surface": "gateway-internal",
			})
		})
	})
}

// RunGateway 启动 Gateway 的 gnet TCP 接入服务与 Laravel Go 内网 HTTP 服务，并按既定顺序优雅停机。
func RunGateway(ctx context.Context, cfg GatewayConfig) error {
	tcpAddr, err := NormalizeListenAddr(cfg.DC589Addr)
	if err != nil {
		return fmt.Errorf("DC589 TCP 监听地址无效: %w", err)
	}
	httpAddr, err := NormalizeListenAddr(cfg.InternalAddr)
	if err != nil {
		return fmt.Errorf("Gateway 内网 HTTP 地址无效: %w", err)
	}
	if cfg.DatabaseURL == "" || cfg.RedisStreamURL == "" || cfg.ServiceToken == "" {
		return errors.New("缺少 DATABASE_URL_GATEWAY、REDIS_STREAM_URL 或 SERVICE_TOKEN")
	}

	limits := mysql.DefaultPoolLimits()
	if cfg.DBMaxOpenConns > 0 {
		limits.MaxConnections = cfg.DBMaxOpenConns
	}
	db, err := mysql.Connect(ctx, cfg.DatabaseURL, cfg.MySQLCAPath, limits, mysql.IsolationReadCommitted)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	stream, err := redis.Connect(ctx, cfg.RedisStreamURL)
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()

	schema := "gateway_db"
	if cfg.UnifiedDatabase {
		schema = "wattharbor"
	}
	collector, err := metrics.New("gateway", cfg.Version, []metrics.SchemaPool{{Schema: schema, DB: db}})
	if err != nil {
		return err
	}
	tcpLimit, err := tcp.NewConnectionLimit(cfg.DeviceMaxConnections)
	if err != nil {
		return err
	}
	tcpServer, err := tcp.NewServer(tcpLimit, nil)
	if err != nil {
		return err
	}

	var stopping atomic.Bool
	httpApp, err := BuildGatewayApp(GatewayDeps{
		ServiceToken: cfg.ServiceToken,
		Metrics:      collector,
		TCPLimit:     tcpLimit,
		Stopping:     &stopping,
		ReadyCheck: func(checkCtx context.Context) error {
			if err := mysql.Ping(checkCtx, db); err != nil {
				return err
			}
			return redis.Ping(checkCtx, stream)
		},
	})
	if err != nil {
		return err
	}
	defer func() { _ = httpApp.Close() }()

	httpSrv := &http.Server{Addr: httpAddr, Handler: httpApp, ReadHeaderTimeout: 10 * time.Second}
	sigCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	httpErrCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			httpErrCh <- err
		} else {
			httpErrCh <- nil
		}
	}()

	tcpErrCh := make(chan error, 1)
	go func() {
		tcpErrCh <- tcpServer.Serve(tcpAddr)
	}()

	<-tcpServer.Ready()
	if bootErr := tcpServer.BootErr(); bootErr != nil {
		stopping.Store(true)
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = httpSrv.Shutdown(shutCtx)
		cancel()
		return fmt.Errorf("启动 Gateway gnet TCP 服务失败: %w", bootErr)
	}

	slog.Info("Gateway 开始监听", "http", httpAddr, "dc589", tcpAddr)

	var runErr error
	select {
	case <-sigCtx.Done():
	case err := <-httpErrCh:
		runErr = err
	case err := <-tcpErrCh:
		runErr = err
	}

	// 停机顺序：退出就绪 -> 停止内网 HTTP -> 停止 gnet TCP -> 释放数据库连接池。
	stopping.Store(true)
	shutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutCtx); err != nil && runErr == nil {
		runErr = err
	}
	if err := tcpServer.Shutdown(shutCtx); err != nil && runErr == nil {
		runErr = err
	}
	return runErr
}
