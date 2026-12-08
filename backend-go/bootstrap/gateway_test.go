package bootstrap

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"wattharbor/internal/gateway/tcp"
	"wattharbor/internal/platform/httpapi"
	"wattharbor/internal/platform/metrics"
)

func TestGatewayLaravelInternalRoutesAndMetrics(t *testing.T) {
	collector, err := metrics.New("gateway", "0.1.0-test", nil)
	if err != nil {
		t.Fatalf("创建指标收集器失败: %v", err)
	}
	limit, err := tcp.NewConnectionLimit(100)
	if err != nil {
		t.Fatalf("创建连接控制器失败: %v", err)
	}
	var stopping atomic.Bool
	app, err := BuildGatewayApp(GatewayDeps{
		ServiceToken: "gw-secret-token",
		Metrics:      collector,
		TCPLimit:     limit,
		Stopping:     &stopping,
		Env:          testLaravelEnv(),
	})
	if err != nil {
		t.Fatalf("构造 Gateway 应用失败: %v", err)
	}
	defer func() { _ = app.Close() }()

	// 健康检查。
	recLive := httptest.NewRecorder()
	app.ServeHTTP(recLive, httptest.NewRequest(http.MethodGet, "/health/live", nil))
	if recLive.Code != http.StatusOK {
		t.Fatalf("/health/live 期望 200，实际 %d", recLive.Code)
	}

	// 内网 /metrics 应同时包含 wattharbor_service_info 与 gateway_tcp_connections。
	recMetrics := httptest.NewRecorder()
	app.ServeHTTP(recMetrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if recMetrics.Code != http.StatusOK {
		t.Fatalf("/metrics 期望 200，实际 %d", recMetrics.Code)
	}
	body := recMetrics.Body.String()
	for _, want := range []string{
		`wattharbor_service_info{service="gateway"} 1`,
		`gateway_tcp_connections 0`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("Gateway /metrics 缺少 %q:\n%s", want, body)
		}
	}

	// /api/v1/internal/* 服务令牌校验。
	recUnauth := httptest.NewRecorder()
	app.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/api/v1/internal/ping", nil))
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌期望 401，实际 %d", recUnauth.Code)
	}
	var env httpapi.Envelope
	if err := json.Unmarshal(recUnauth.Body.Bytes(), &env); err != nil || env.Code != 1001 {
		t.Fatalf("无令牌响应信封异常: err=%v body=%s", err, recUnauth.Body.String())
	}

	reqAuth := httptest.NewRequest(http.MethodGet, "/api/v1/internal/ping", nil)
	reqAuth.Header.Set("X-Service-Token", "gw-secret-token")
	recAuth := httptest.NewRecorder()
	app.ServeHTTP(recAuth, reqAuth)
	if recAuth.Code != http.StatusOK {
		t.Fatalf("合法令牌期望 200，实际 %d", recAuth.Code)
	}
}
