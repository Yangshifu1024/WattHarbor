// Package gateway 是 Gateway 进程的组合根：装配 DC589 TCP 接入、受控内网 HTTP、Outbox 与后台任务并管理生命周期。
package gateway

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"wattharbor/internal/platform/server"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/gateway/centralclient"
	"wattharbor/internal/gateway/command"
	gwoutbox "wattharbor/internal/gateway/eventout"
	gwhttpapi "wattharbor/internal/gateway/internalapi"
	"wattharbor/internal/gateway/ops"
	"wattharbor/internal/gateway/session"
	"wattharbor/internal/gateway/store"
	"wattharbor/internal/gateway/tcp"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/metrics"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/redis"
)

// Config 描述 Gateway 运行所需的 TCP 监听、内网 HTTP 监听与数据连接配置。
type Config struct {
	// DC589Addr 为设备长连接 TCP 监听地址（默认 0.0.0.0:9100）。
	DC589Addr string
	// InternalAddr 为受控内网 HTTP 监听地址（默认 127.0.0.1:8082）。
	InternalAddr string
	// DeviceMaxConnections 为 TCP 并发连接上限（默认 10000）。
	DeviceMaxConnections int
	// DatabaseURL 为 wattharbor 单库连接串。
	DatabaseURL string
	// MySQLCAPath 为可选的 MySQL CA 证书路径（为空时走容器内网直连）。
	MySQLCAPath string
	// DBMaxOpenConns 为数据库连接池上限。
	DBMaxOpenConns int
	// RedisStreamURL 为设备事件流 Redis 连接串。
	RedisStreamURL string
	// ServiceToken 为内部 HTTP 服务令牌。
	ServiceToken string
	// CentralInternalURL 为 Central 受控内网根地址（默认 http://127.0.0.1:8081）。
	CentralInternalURL string
	// Version 为当前二进制版本号。
	Version string
}

// ConfigFromEnv 从环境变量加载 Gateway 配置并应用默认端口和预算。
func ConfigFromEnv(version string) Config {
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
	return Config{
		DC589Addr:            cmp.Or(os.Getenv("DC589_ADDR"), "0.0.0.0:9100"),
		InternalAddr:         cmp.Or(os.Getenv("GATEWAY_INTERNAL_ADDR"), "127.0.0.1:8082"),
		DeviceMaxConnections: maxTCP,
		DatabaseURL:          os.Getenv("DATABASE_URL"),
		MySQLCAPath:          os.Getenv("MYSQL_CA_PATH"),
		DBMaxOpenConns:       maxDB,
		RedisStreamURL:       os.Getenv("REDIS_STREAM_URL"),
		ServiceToken:         os.Getenv("SERVICE_TOKEN"),
		CentralInternalURL:   cmp.Or(os.Getenv("CENTRAL_INTERNAL_URL"), "http://127.0.0.1:8081"),
		Version:              version,
	}
}

// Deps 定义构建 Gateway Laravel Go 内网 HTTP 应用的依赖。
type Deps struct {
	DB           *sql.DB
	ServiceToken string
	Metrics      *metrics.Collector
	TCPLimit     *tcp.ConnectionLimit
	Latest       *store.LatestSamples
	Registry     *session.Registry
	Central      *centralclient.Client
	Scanners     *diagnostics.Scanners
	ReadyCheck   func(ctx context.Context) error
	Stopping     *atomic.Bool
	Env          *config.Env
}

// BuildApp 使用 Laravel Go 构造 Gateway 受控内网 HTTP 服务（:8082）。
// 仅暴露 /health/live、/health/ready、/metrics（拼入 TCP 指标）及服务令牌保护的 /api/v1/internal/*。
func BuildApp(deps Deps) (*laravel.App, error) {
	if deps.ServiceToken == "" {
		return nil, errors.New("必须提供非空 SERVICE_TOKEN")
	}
	if deps.Metrics == nil || deps.TCPLimit == nil {
		return nil, errors.New("Metrics 与 TCPLimit 不能为空")
	}
	if deps.Latest == nil {
		deps.Latest = store.NewLatestSamples()
	}
	if deps.Registry == nil {
		deps.Registry = session.NewRegistry()
	}
	if deps.Scanners == nil {
		deps.Scanners = diagnostics.NewScanners()
	}

	expectedToken := httpx.TokenDigest(deps.ServiceToken)
	healthCheck := server.HealthRoutes(deps.Stopping, deps.ReadyCheck)

	return server.NewLaravelApp(deps.Env, deps.Metrics, func(route *routing.Router, _ *config.Config) {
		healthCheck(route)
		route.Handle("/metrics", deps.Metrics.Handler(deps.TCPLimit.Metrics))

		internal := route.Prefix("/api/v1/internal").Middleware(httpx.LaravelServiceTokenMiddleware{
			Expected: expectedToken,
		})
		internal.Get("/ping", func(r *web.Request) *web.Response {
			return httpx.WebRespond(httpx.RequestIDFromContext(r.Context()), http.StatusOK, 0, "ok", map[string]string{
				"surface": "gateway-internal",
			})
		})
		gwhttpapi.RegisterRoutes(internal, gwhttpapi.Deps{
			DB:       deps.DB,
			Latest:   deps.Latest,
			Registry: deps.Registry,
			Central:  deps.Central,
			Scanners: deps.Scanners,
		})

		route.Fallback(func(r *web.Request) *web.Response {
			id := httpx.RequestIDFromContext(r.Context())
			if id == "" {
				id = httpx.ResolveRequestID(r.Header.Get("X-Request-Id"))
			}
			return httpx.WebRespond(id, http.StatusNotFound, 1004, "接口尚未提供，请确认服务版本", nil)
		})
	})
}

// Run 启动 Gateway 的 gnet TCP 接入服务、后台工作协程与 Laravel Go 内网 HTTP 服务，并按既定顺序优雅停机。
func Run(ctx context.Context, cfg Config) error {
	tcpAddr, err := server.NormalizeListenAddr(cfg.DC589Addr)
	if err != nil {
		return fmt.Errorf("DC589 TCP 监听地址无效: %w", err)
	}
	httpAddr, err := server.NormalizeListenAddr(cfg.InternalAddr)
	if err != nil {
		return fmt.Errorf("Gateway 内网 HTTP 地址无效: %w", err)
	}
	if cfg.DatabaseURL == "" || cfg.RedisStreamURL == "" || cfg.ServiceToken == "" {
		return errors.New("缺少 DATABASE_URL、REDIS_STREAM_URL 或 SERVICE_TOKEN")
	}

	centralClient, err := centralclient.New(cmp.Or(cfg.CentralInternalURL, "http://127.0.0.1:8081"), cfg.ServiceToken)
	if err != nil {
		return err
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

	obTable := gwoutbox.TableGateway
	if err := obTable.Validate(ctx, db); err != nil {
		return err
	}

	collector, err := metrics.New("gateway", cfg.Version, []metrics.SchemaPool{{Schema: "wattharbor", DB: db}})
	if err != nil {
		return err
	}
	tcpLimit, err := tcp.NewConnectionLimit(cfg.DeviceMaxConnections)
	if err != nil {
		return err
	}

	registry := session.NewRegistry()
	latest := store.NewLatestSamples()
	scanners := diagnostics.NewScanners()

	tcpServer, err := tcp.NewSessionServer(tcpLimit, session.NewSessionHandler(session.Runtime{
		DB:       db,
		Outbox:   obTable,
		Latest:   latest,
		Registry: registry,
	}))
	if err != nil {
		return err
	}

	var stopping atomic.Bool
	httpApp, err := BuildApp(Deps{
		DB:           db,
		ServiceToken: cfg.ServiceToken,
		Metrics:      collector,
		TCPLimit:     tcpLimit,
		Latest:       latest,
		Registry:     registry,
		Central:      centralClient,
		Scanners:     scanners,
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

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()

	var bgWG sync.WaitGroup
	bgErrCh := make(chan error, 3)

	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		if err := gwoutbox.Run(bgCtx, db, obTable, stream, scanners); err != nil {
			bgErrCh <- err
		}
	}()
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		command.RetryStops(bgCtx, db, registry, scanners)
	}()
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		ops.MaintainSyncHistory(bgCtx, db, scanners, store.PurgeSyncHistory)
	}()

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
		bgCancel()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = httpSrv.Shutdown(shutCtx)
		cancel()
		bgWG.Wait()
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
	case err := <-bgErrCh:
		runErr = err
	}

	// 停机顺序：退出就绪 -> 停止内网 HTTP -> 收敛在途命令任务 -> 停止 gnet TCP（并等待会话审计写库）-> 退出后台任务 -> 释放连接池。
	stopping.Store(true)
	shutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutCtx); err != nil && runErr == nil {
		runErr = err
	}
	registry.CloseAndWaitTasks()
	if err := tcpServer.Shutdown(shutCtx); err != nil && runErr == nil {
		runErr = err
	}
	bgCancel()
	bgWG.Wait()
	return runErr
}
