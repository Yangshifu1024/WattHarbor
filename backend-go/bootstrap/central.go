package bootstrap

import (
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

	goredis "github.com/redis/go-redis/v9"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/app/central"
	"wattharbor/internal/app/management"
	"wattharbor/internal/app/user"
	"wattharbor/internal/platform/httpapi"
	"wattharbor/internal/platform/metrics"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/redis"
)

// CentralConfig 描述 Central 服务启动所需的环境变量与网络监听配置。
type CentralConfig struct {
	// PublicAddr 为公开 HTTP 监听地址（默认 0.0.0.0:8080）。
	PublicAddr string
	// InternalAddr 为受控内网 HTTP 监听地址（默认 127.0.0.1:8081）。
	InternalAddr string
	// DatabaseURL 为 central_db 或生产单库连接串。
	DatabaseURL string
	// WorkerURL 为可选的 worker_db 连接串。
	WorkerURL string
	// MySQLCAPath 为 MySQL CA 证书路径。
	MySQLCAPath string
	// DBMaxOpenConns 为单个数据库连接池最大连接数。
	DBMaxOpenConns int
	// RedisCacheURL 为会话与缓存 Redis 连接串。
	RedisCacheURL string
	// RedisStreamURL 为可选的 Outbox Stream Redis 连接串。
	RedisStreamURL string
	// ServiceToken 为与 Gateway 约定的内网服务令牌。
	ServiceToken string
	// Version 为当前二进制版本号，写入指标与日志。
	Version string
}

// DefaultCentralConfigFromEnv 从当前进程环境变量加载 Central 配置并应用安全默认值。
func DefaultCentralConfigFromEnv(version string) CentralConfig {
	publicAddr := firstNonEmpty(os.Getenv("APP_HTTP_ADDR"), "0.0.0.0:8080")
	internalAddr := firstNonEmpty(os.Getenv("CENTRAL_INTERNAL_ADDR"), "127.0.0.1:8081")
	maxConns := 20
	if raw := os.Getenv("DB_MAX_OPEN_CONNS"); raw != "" {
		var parsed int
		if _, err := fmt.Sscanf(raw, "%d", &parsed); err == nil && parsed > 0 {
			maxConns = parsed
		}
	}
	return CentralConfig{
		PublicAddr:     publicAddr,
		InternalAddr:   internalAddr,
		DatabaseURL:    os.Getenv("DATABASE_URL_CENTRAL"),
		WorkerURL:      os.Getenv("DATABASE_URL_WORKER"),
		MySQLCAPath:    os.Getenv("MYSQL_CA_PATH"),
		DBMaxOpenConns: maxConns,
		RedisCacheURL:  os.Getenv("REDIS_CACHE_URL"),
		RedisStreamURL: os.Getenv("REDIS_STREAM_URL"),
		ServiceToken:   os.Getenv("SERVICE_TOKEN"),
		Version:        version,
	}
}

// CentralDeps 定义构建 Central 公开与内网两套 Laravel Go 应用所需的运行期依赖。
type CentralDeps struct {
	// PublicAddr 与 InternalAddr 用于核对双端口隔离配置不可重合。
	PublicAddr   string
	InternalAddr string
	// ServiceToken 为内部路由 X-Service-Token 明文，构建期会立即转为 SHA-256 摘要。
	ServiceToken string
	// Metrics 为两套路由器共用的 Prometheus 指标收集器。
	Metrics *metrics.Collector
	// ReadyCheck 为 /health/ready 的实际探测回调；为 nil 时仅检查 Stopping 标志。
	ReadyCheck func(ctx context.Context) error
	// Stopping 在收到停机信号后置为 true，使就绪检查立即返回 503。
	Stopping *atomic.Bool
	// Env 为可选配置环境注入（离线测试传入 config.NewEnv，生产留 nil）。
	Env *config.Env
}

// CentralApps 持有分别面向公网与受控内网的两套独立 Laravel Go 应用实例。
type CentralApps struct {
	// Public 为公开端口 HTTP 处理器（不含 /metrics 与 /api/v1/internal/*）。
	Public *laravel.App
	// Internal 为受控内网端口 HTTP 处理器（暴露 /metrics 与服务令牌保护的内部接口）。
	Internal *laravel.App
}

// Close 释放两套 Laravel Go 应用持有的内部资源。
func (a *CentralApps) Close() error {
	var errPub, errInt error
	if a.Public != nil {
		errPub = a.Public.Close()
	}
	if a.Internal != nil {
		errInt = a.Internal.Close()
	}
	return errors.Join(errPub, errInt)
}

// BuildCentralApps 使用 Laravel Go 分别构造 Central 的公开与受控内网应用。
// 强制校验 PublicAddr != InternalAddr 与非空 ServiceToken，防止指标或内部接口意外暴露至公开端口。
func BuildCentralApps(deps CentralDeps) (*CentralApps, error) {
	pubAddr, err := NormalizeListenAddr(deps.PublicAddr)
	if err != nil {
		return nil, fmt.Errorf("Central 公开端口配置错误: %w", err)
	}
	intAddr, err := NormalizeListenAddr(deps.InternalAddr)
	if err != nil {
		return nil, fmt.Errorf("Central 内网端口配置错误: %w", err)
	}
	if pubAddr == intAddr {
		return nil, errors.New("Central 公开和内网 HTTP 需要独立监听地址")
	}
	if deps.ServiceToken == "" {
		return nil, errors.New("必须提供非空 SERVICE_TOKEN")
	}
	if deps.Metrics == nil {
		return nil, errors.New("Metrics 收集器不能为空")
	}

	tokenDigest := httpapi.TokenDigest(deps.ServiceToken)
	healthCheck := registerHealthRoutes(deps.Stopping, deps.ReadyCheck)

	publicApp, err := newBareLaravelApp(deps.Env, deps.Metrics, func(route *routing.Router, _ *config.Config) {
		healthCheck(route)
		management.RegisterRoutes(route)
		user.RegisterRoutes(route)
	})
	if err != nil {
		return nil, fmt.Errorf("构造 Central 公开应用失败: %w", err)
	}

	internalApp, err := newBareLaravelApp(deps.Env, deps.Metrics, func(route *routing.Router, _ *config.Config) {
		healthCheck(route)
		route.Handle("/metrics", deps.Metrics.Handler(nil))
		central.RegisterInternalRoutes(route, tokenDigest)
	})
	if err != nil {
		_ = publicApp.Close()
		return nil, fmt.Errorf("构造 Central 内网应用失败: %w", err)
	}

	return &CentralApps{
		Public:   publicApp,
		Internal: internalApp,
	}, nil
}

func newBareLaravelApp(env *config.Env, collector *metrics.Collector, register func(route *routing.Router, cfg *config.Config)) (*laravel.App, error) {
	if env == nil {
		env = config.NewEnv(map[string]string{
			"APP_ENV":     firstNonEmpty(os.Getenv("APP_ENV"), "production"),
			"APP_KEY":     firstNonEmpty(os.Getenv("APP_KEY"), "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="),
			"LOG_CHANNEL": "stderr",
		})
	}
	return laravel.New(laravel.Options{
		Env: env,
		Routes: laravel.Routes{
			Bare: register,
		},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Global.Append(
				httpapi.LaravelRequestIDMiddleware{},
				httpapi.LaravelMethodNotAllowedMiddleware{},
				metrics.LaravelMiddleware{Collector: collector},
			)
		},
	})
}

func registerHealthRoutes(stopping *atomic.Bool, readyCheck func(ctx context.Context) error) func(route *routing.Router) {
	return func(route *routing.Router) {
		route.Get("/health/live", func(_ *web.Request) *web.Response {
			return web.Text("ok").WithStatus(http.StatusOK)
		})
		route.Get("/health/ready", func(r *web.Request) *web.Response {
			if stopping != nil && stopping.Load() {
				return web.Text("degraded").WithStatus(http.StatusServiceUnavailable)
			}
			if readyCheck != nil {
				ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
				defer cancel()
				if err := readyCheck(ctx); err != nil {
					return web.Text("degraded").WithStatus(http.StatusServiceUnavailable)
				}
			}
			return web.Text("ok").WithStatus(http.StatusOK)
		})
	}
}

// RunCentral 初始化数据库与 Redis 连接池，启动公开与内网两个 HTTP 服务并响应 SIGINT/SIGTERM 优雅退出。
func RunCentral(ctx context.Context, cfg CentralConfig) error {
	pubAddr, err := NormalizeListenAddr(cfg.PublicAddr)
	if err != nil {
		return err
	}
	intAddr, err := NormalizeListenAddr(cfg.InternalAddr)
	if err != nil {
		return err
	}
	if pubAddr == intAddr {
		return errors.New("Central 公开和内网 HTTP 需要独立监听地址")
	}
	if cfg.DatabaseURL == "" || cfg.RedisCacheURL == "" || cfg.ServiceToken == "" {
		return errors.New("缺少 DATABASE_URL_CENTRAL、REDIS_CACHE_URL 或 SERVICE_TOKEN")
	}

	limits := mysql.DefaultPoolLimits()
	if cfg.DBMaxOpenConns > 0 {
		limits.MaxConnections = cfg.DBMaxOpenConns
	}
	db, err := mysql.Connect(ctx, cfg.DatabaseURL, cfg.MySQLCAPath, limits, mysql.IsolationRepeatableRead)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	unified := cfg.WorkerURL != "" && cfg.WorkerURL == cfg.DatabaseURL
	var workerDB *sql.DB
	if cfg.WorkerURL != "" && !unified {
		workerDB, err = mysql.Connect(ctx, cfg.WorkerURL, cfg.MySQLCAPath, limits, mysql.IsolationReadCommitted)
		if err != nil {
			return fmt.Errorf("连接定时任务数据库失败: %w", err)
		}
		defer func() { _ = workerDB.Close() }()
	}

	cache, err := redis.Connect(ctx, cfg.RedisCacheURL)
	if err != nil {
		return err
	}
	defer func() { _ = cache.Close() }()

	var stream *goredis.Client
	if cfg.RedisStreamURL != "" {
		stream, err = redis.Connect(ctx, cfg.RedisStreamURL)
		if err != nil {
			return fmt.Errorf("连接业务事件流失败: %w", err)
		}
		defer func() { _ = stream.Close() }()
	}

	schema := "central_db"
	if unified {
		schema = "wattharbor"
	}
	pools := []metrics.SchemaPool{{Schema: schema, DB: db}}
	if workerDB != nil {
		pools = append(pools, metrics.SchemaPool{Schema: "worker_db", DB: workerDB})
	}
	collector, err := metrics.New("central", cfg.Version, pools)
	if err != nil {
		return err
	}

	var stopping atomic.Bool
	apps, err := BuildCentralApps(CentralDeps{
		PublicAddr:   pubAddr,
		InternalAddr: intAddr,
		ServiceToken: cfg.ServiceToken,
		Metrics:      collector,
		Stopping:     &stopping,
		ReadyCheck: func(checkCtx context.Context) error {
			if err := mysql.Ping(checkCtx, db); err != nil {
				return err
			}
			if workerDB != nil {
				if err := mysql.Ping(checkCtx, workerDB); err != nil {
					return err
				}
			}
			if err := redis.Ping(checkCtx, cache); err != nil {
				return err
			}
			if stream != nil {
				if err := redis.Ping(checkCtx, stream); err != nil {
					return err
				}
			}
			return nil
		},
	})
	if err != nil {
		return err
	}
	defer func() { _ = apps.Close() }()

	pubSrv := &http.Server{Addr: pubAddr, Handler: apps.Public, ReadHeaderTimeout: 10 * time.Second}
	intSrv := &http.Server{Addr: intAddr, Handler: apps.Internal, ReadHeaderTimeout: 10 * time.Second}

	slog.Info("Central 开始监听", "http", pubAddr, "internal", intAddr)
	return serveDualHTTP(ctx, &stopping, pubSrv, intSrv)
}

func serveDualHTTP(ctx context.Context, stopping *atomic.Bool, servers ...*http.Server) error {
	sigCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	errCh := make(chan error, len(servers))
	for _, srv := range servers {
		go func(s *http.Server) {
			if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			} else {
				errCh <- nil
			}
		}(srv)
	}

	var runErr error
	select {
	case <-sigCtx.Done():
	case err := <-errCh:
		runErr = err
	}

	stopping.Store(true)
	shutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, srv := range servers {
		wg.Add(1)
		go func(s *http.Server) {
			defer wg.Done()
			if err := s.Shutdown(shutCtx); err != nil && runErr == nil {
				runErr = err
			}
		}(srv)
	}
	wg.Wait()
	return runErr
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
