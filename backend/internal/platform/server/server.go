// Package server 提供 Central 与 Gateway 共用的 Laravel Go 应用构造、健康检查路由、监听地址校验与优雅停机。
package server

import (
	"cmp"
	"context"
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
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/metrics"
)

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

// NewLaravelApp 构造只挂裸路由的 Laravel Go 应用，统一追加请求编号、405 处理与 Prometheus 指标中间件。
func NewLaravelApp(env *config.Env, collector *metrics.Collector, register func(route *routing.Router, cfg *config.Config)) (*laravel.App, error) {
	if env == nil {
		env = config.NewEnv(map[string]string{
			"APP_ENV":     cmp.Or(os.Getenv("APP_ENV"), "production"),
			"APP_KEY":     cmp.Or(os.Getenv("APP_KEY"), "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="),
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
				httpx.LaravelRequestIDMiddleware{},
				httpx.LaravelMethodNotAllowedMiddleware{},
				metrics.LaravelMiddleware{Collector: collector},
			)
		},
	})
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
