// Package server 提供 Central 与 Gateway 共用的 Laravel Go 应用构造、健康检查路由、监听地址校验与优雅停机。
package server

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/middleware"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/metrics"
	"wattharbor/internal/platform/mysql"
)

// AppOptions 描述基于 Laravel Go 构造进程 HTTP 应用的可选底座与路由配置。
type AppOptions struct {
	// Env 为可选配置环境注入（离线测试传入 config.NewEnv，生产留 nil 读取进程环境）。
	Env *config.Env
	// Collector 为 Prometheus 指标收集器。
	Collector *metrics.Collector
	// DB 与 RCDB 为可选的 REPEATABLE READ 主连接池与 READ COMMITTED 命名连接池。
	DB      *sql.DB
	RCDB    *sql.DB
	Dialect db.Dialect
	// Packages 为附加的 Laravel Go 生态扩展包（如 shipfastlabs/grant）。
	Packages []laravel.Package
	// Cache 为可选的分布式缓存实现（如基于 REDIS_CACHE_URL 的 Redis Store）。
	Cache cache.Store
	// TrustedProxies 为受信任反向代理 IP 或 CIDR 字符串列表。
	TrustedProxies []string
	// QueryListener 为可选的慢查询或 SQL 执行监听器。
	QueryListener db.Listener
	// BareRoutes 注册裸路由（健康检查、/metrics、静态资源、非标准路径）。
	BareRoutes func(route *routing.Router, cfg *config.Config)
	// APIRoutes 注册 API 路由（挂载在 APIMiddleware 与 ExpectsJSON 栈上）。
	APIRoutes func(route *routing.Router, cfg *config.Config)
	// APIPrefix 指定 APIRoutes 的前缀（默认 "/"，由业务接口自行声明 /api/v1/...）。
	APIPrefix string
	// EnableErrorHandler 为 true 时启用 httpx.LaravelErrorHandler 统一转换 Envelope 响应。
	EnableErrorHandler bool
}

// NormalizeListenAddr 接受完整 host:port 或 `:port` 形式（如 ":8080" -> "0.0.0.0:8080"），并校验地址合法性。
func NormalizeListenAddr(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("监听地址不能为空")
	}
	if strings.HasPrefix(trimmed, ":") {
		trimmed = "0.0.0.0" + trimmed
	}
	if _, _, err := net.SplitHostPort(trimmed); err != nil {
		return "", fmt.Errorf("监听地址 %q 格式无效: %w", raw, err)
	}
	return trimmed, nil
}

// NewApp 使用完整 Laravel Go 能力构造应用，按需装配双隔离级别 DB 连接池、Redis Cache、可信代理、API 路由栈与统一错误渲染。
func NewApp(opts AppOptions) (*laravel.App, error) {
	env := opts.Env
	if env == nil {
		appKey := cmp.Or(os.Getenv("APP_KEY"), "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
		env = config.NewEnv(map[string]string{
			"APP_ENV":     cmp.Or(os.Getenv("APP_ENV"), "production"),
			"APP_KEY":     appKey,
			"LOG_CHANNEL": cmp.Or(os.Getenv("LOG_CHANNEL"), "stderr"),
		})
	}

	var errHandler web.Errors
	if opts.EnableErrorHandler {
		errHandler = httpx.LaravelErrorHandler()
	}

	laravelOpts := laravel.Options{
		Env:           env,
		Packages:      opts.Packages,
		Cache:         opts.Cache,
		Errors:        errHandler,
		QueryListener: opts.QueryListener,
		Routes: laravel.Routes{
			Bare:      opts.BareRoutes,
			API:       opts.APIRoutes,
			APIPrefix: cmp.Or(opts.APIPrefix, "/"),
		},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			// 移除会与现有契约/反代冲突的默认中间件：
			// - TrustHosts 在生产模式会拒绝未列在 APP_URL 的 Host；
			// - TrimStrings/ConvertEmptyStrings 会隐式篡改密码及严格空白校验契约。
			m.Remove(
				middleware.TrustHosts{},
				middleware.TrimStrings{},
				middleware.ConvertEmptyStrings{},
			)
			if len(opts.TrustedProxies) > 0 {
				m.Proxies = opts.TrustedProxies
			}
			m.Global.Append(
				httpx.LaravelRequestIDMiddleware{},
				httpx.LaravelMethodNotAllowedMiddleware{},
				metrics.LaravelMiddleware{Collector: opts.Collector},
			)
		},
	}

	if opts.DB != nil {
		dialect := opts.Dialect
		if dialect == 0 {
			dialect = db.MySQL
		}
		scheme := "mysql://wattharbor"
		rcScheme := "mysql://wattharbor-rc"
		if dialect == db.SQLite {
			scheme = "sqlite::memory:"
			rcScheme = "sqlite:wattharbor-rc"
		}
		laravelOpts.Drivers = []db.Driver{mysql.NewPreopenedDriver(opts.DB, opts.RCDB, dialect)}
		laravelOpts.Configure = func(cfg *config.Config, _ *config.Env) {
			cfg.Database.URL = scheme
			cfg.Database.TimePrecision = time.Millisecond
			if opts.RCDB != nil {
				cfg.Database.Connections = map[string]config.Connection{
					mysql.RCConnectionName: {
						URL:           rcScheme,
						TimePrecision: time.Millisecond,
					},
				}
			}
		}
	}

	return laravel.New(laravelOpts)
}

// HealthRoutes 注册 /health/live 与 /health/ready；停机标志置位或 readyCheck 失败（2 秒超时）时返回 503。
func HealthRoutes(stopping *atomic.Bool, readyCheck func(ctx context.Context) error) func(route *routing.Router) {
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
			if stopping != nil && stopping.Load() {
				return web.Text("degraded").WithStatus(http.StatusServiceUnavailable)
			}
			return web.Text("ok").WithStatus(http.StatusOK)
		})
	}
}

// Serve 并行监听全部 HTTP 服务，收到 SIGINT/SIGTERM 或任一监听失败后置停机标志、调用 onStop，并在 20 秒内优雅关闭。
func Serve(ctx context.Context, stopping *atomic.Bool, onStop func(), servers ...*http.Server) error {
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
	if onStop != nil {
		onStop()
	}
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
