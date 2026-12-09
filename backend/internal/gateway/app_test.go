package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"go.laravel.com/config"

	"wattharbor/internal/gateway/tcp"
	"wattharbor/internal/platform/httpx"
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
	app, err := BuildApp(Deps{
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
	var env httpx.Envelope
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

	reqOnline := httptest.NewRequest(http.MethodGet, "/api/v1/internal/online-devices", nil)
	reqOnline.Header.Set("X-Service-Token", "gw-secret-token")
	recOnline := httptest.NewRecorder()
	app.ServeHTTP(recOnline, reqOnline)
	if recOnline.Code != http.StatusOK || !strings.Contains(recOnline.Body.String(), `"device_ids":[]`) {
		t.Fatalf("/api/v1/internal/online-devices 响应异常: code=%d body=%s", recOnline.Code, recOnline.Body.String())
	}

	// 已挂载网关内部路由（无数据库时也可验证路径参数解析与参数校验及响应信封）。
	reqBad := httptest.NewRequest(http.MethodGet, "/api/v1/internal/diagnostics", nil)
	reqBad.Header.Set("X-Service-Token", "gw-secret-token")
	recDiag := httptest.NewRecorder()
	app.ServeHTTP(recDiag, reqBad)
	if recDiag.Code != http.StatusOK {
		t.Fatalf("/api/v1/internal/diagnostics 期望 200，实际 %d", recDiag.Code)
	}

	badParamRoutes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/internal/charge-orders/ORD-1/process?limit=0", ""},
		{http.MethodGet, "/api/v1/internal/charge-orders/ORD-1/curve", ""},
		{http.MethodGet, "/api/v1/internal/devices/DEV-1/charging-samples", ""},
		{http.MethodGet, "/api/v1/internal/charge-commands/by-order/not-a-number", ""},
		{http.MethodPost, "/api/v1/internal/charge-orders/ORD-1/compensate", `{"command_id":"bad"}`},
		{http.MethodGet, "/api/v1/internal/vendors/0", ""},
		{http.MethodPut, "/api/v1/internal/vendors/0", `{}`},
		{http.MethodGet, "/api/v1/internal/devices/DEV-1/latest-heartbeat", ""},
		{http.MethodGet, "/api/v1/internal/devices/DEV-1/meter-samples", ""},
		{http.MethodPost, "/api/v1/internal/charge-orders/start", `{"order_no":""}`},
		{http.MethodPost, "/api/v1/internal/charge-orders/stop", `{"order_no":"A"}`},
		{http.MethodPost, "/api/v1/internal/devices/provision", `{"devices":[]}`},
	}
	for _, tc := range badParamRoutes {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		req.Header.Set("X-Service-Token", "gw-secret-token")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("路由 %s %s 参数错误期望 400，实际 %d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		var errEnv httpx.Envelope
		if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != 1005 {
			t.Fatalf("路由 %s %s 错误信封不符: err=%v body=%s", tc.method, tc.path, err, rec.Body.String())
		}
	}

	// 未知路径返回 404/1004 统一信封。
	recNotFound := httptest.NewRecorder()
	reqNF := httptest.NewRequest(http.MethodGet, "/api/v1/internal/unknown-endpoint", nil)
	reqNF.Header.Set("X-Service-Token", "gw-secret-token")
	app.ServeHTTP(recNotFound, reqNF)
	if recNotFound.Code != http.StatusNotFound {
		t.Fatalf("未知路由期望 404，实际 %d", recNotFound.Code)
	}

	// 方法不匹配返回 405/1006 统一信封。
	recMethod := httptest.NewRecorder()
	reqM := httptest.NewRequest(http.MethodPost, "/api/v1/internal/diagnostics", nil)
	reqM.Header.Set("X-Service-Token", "gw-secret-token")
	app.ServeHTTP(recMethod, reqM)
	if recMethod.Code != http.StatusMethodNotAllowed {
		t.Fatalf("方法不匹配期望 405，实际 %d body=%s", recMethod.Code, recMethod.Body.String())
	}
	var mEnv httpx.Envelope
	if err := json.Unmarshal(recMethod.Body.Bytes(), &mEnv); err != nil || mEnv.Code != 1006 {
		t.Fatalf("405 响应信封不符: err=%v body=%s", err, recMethod.Body.String())
	}
}

func testLaravelEnv() *config.Env {
	return config.NewEnv(map[string]string{
		"APP_ENV":     "testing",
		"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"LOG_CHANNEL": "stderr",
	})
}
