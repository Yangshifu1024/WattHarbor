package bootstrap

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"go.laravel.com/config"

	"wattharbor/internal/platform/httpapi"
	"wattharbor/internal/platform/metrics"
)

func testLaravelEnv() *config.Env {
	return config.NewEnv(map[string]string{
		"APP_ENV":     "testing",
		"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"LOG_CHANNEL": "stderr",
	})
}

func TestCentralRejectsSamePublicAndInternalAddress(t *testing.T) {
	collector, err := metrics.New("central", "0.1.0-test", nil)
	if err != nil {
		t.Fatalf("创建指标收集器失败: %v", err)
	}
	_, err = BuildCentralApps(CentralDeps{
		PublicAddr:   "127.0.0.1:8080",
		InternalAddr: "127.0.0.1:8080",
		ServiceToken: "fixture-token",
		Metrics:      collector,
		Env:          testLaravelEnv(),
	})
	if err == nil {
		t.Fatal("公开与内网地址相同时必须报错")
	}
}

func TestCentralDualPortIsolationAndMetricsContract(t *testing.T) {
	collector, err := metrics.New("central", "0.1.0-test", nil)
	if err != nil {
		t.Fatalf("创建指标收集器失败: %v", err)
	}
	var stopping atomic.Bool
	apps, err := BuildCentralApps(CentralDeps{
		PublicAddr:   "0.0.0.0:8080",
		InternalAddr: "127.0.0.1:8081",
		ServiceToken: "fixture-internal-service-token",
		Metrics:      collector,
		Stopping:     &stopping,
		Env:          testLaravelEnv(),
	})
	if err != nil {
		t.Fatalf("构造 Central 应用失败: %v", err)
	}
	defer func() { _ = apps.Close() }()

	// 1. 公开端口：严禁暴露 /metrics* 与 /api/v1/internal/*；健康检查与业务装配面可访问。
	for _, blocked := range []string{
		"/metrics",
		"/metrics/gateway",
		"/metrics/admin",
		"/metrics/user",
		"/metrics/central",
		"/metrics/worker",
		"/api/v1/internal/ping",
	} {
		req := httptest.NewRequest(http.MethodGet, blocked, nil)
		rec := httptest.NewRecorder()
		apps.Public.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("公开端口不应暴露 %s，期望 404，实际 %d", blocked, rec.Code)
		}
	}

	for _, okPath := range []string{"/health/live", "/health/ready", "/api/v1/admin/ping", "/api/v1/user/ping"} {
		req := httptest.NewRequest(http.MethodGet, okPath, nil)
		req.Header.Set("X-Request-Id", "pub-trace-1")
		rec := httptest.NewRecorder()
		apps.Public.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("公开端口访问 %s 期望 200，实际 %d body=%s", okPath, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("X-Request-Id") != "pub-trace-1" {
			t.Fatalf("响应应回传 X-Request-Id，实际为 %q", rec.Header().Get("X-Request-Id"))
		}
	}

	// 2. 内网端口：/metrics 返回 200 及 Central 指标；/api/v1/internal/* 强制校验服务令牌。
	reqMetrics := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	recMetrics := httptest.NewRecorder()
	apps.Internal.ServeHTTP(recMetrics, reqMetrics)
	if recMetrics.Code != http.StatusOK {
		t.Fatalf("内网 /metrics 期望 200，实际 %d", recMetrics.Code)
	}
	if ct := recMetrics.Header().Get("Content-Type"); ct != metrics.ContentType {
		t.Fatalf("内网 /metrics Content-Type 不符: %q", ct)
	}
	if !strings.Contains(recMetrics.Body.String(), `wattharbor_service_info{service="central"} 1`) {
		t.Fatalf("内网 /metrics 缺少 service_info:\n%s", recMetrics.Body.String())
	}

	// 缺令牌访问内部接口 -> 401 + code=1001。
	reqUnauth := httptest.NewRequest(http.MethodGet, "/api/v1/internal/ping", nil)
	recUnauth := httptest.NewRecorder()
	apps.Internal.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌访问内部接口期望 401，实际 %d", recUnauth.Code)
	}
	var env httpapi.Envelope
	if err := json.Unmarshal(recUnauth.Body.Bytes(), &env); err != nil || env.Code != 1001 {
		t.Fatalf("无令牌响应信封不符: err=%v body=%s", err, recUnauth.Body.String())
	}

	// 持正确令牌访问内部接口 -> 200 + code=0。
	reqAuth := httptest.NewRequest(http.MethodGet, "/api/v1/internal/ping", nil)
	reqAuth.Header.Set("X-Service-Token", "fixture-internal-service-token")
	recAuth := httptest.NewRecorder()
	apps.Internal.ServeHTTP(recAuth, reqAuth)
	if recAuth.Code != http.StatusOK {
		t.Fatalf("持正确令牌访问内部接口期望 200，实际 %d body=%s", recAuth.Code, recAuth.Body.String())
	}

	// 3. 停机标志生效后，/health/ready 立即返回 503。
	stopping.Store(true)
	reqReady := httptest.NewRequest(http.MethodGet, "/health/ready", nil)
	recReady := httptest.NewRecorder()
	apps.Public.ServeHTTP(recReady, reqReady)
	if recReady.Code != http.StatusServiceUnavailable {
		t.Fatalf("停机阶段 /health/ready 期望 503，实际 %d", recReady.Code)
	}
}
