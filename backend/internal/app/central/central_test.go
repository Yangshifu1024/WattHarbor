package central

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"

	"wattharbor/internal/core/paymentchannel"
	"wattharbor/internal/platform/httpapi"
)

func mountInternalApp(t *testing.T, token string, provider *paymentchannel.Provider) *laravel.App {
	t.Helper()
	expected := sha256.Sum256([]byte(token))
	svc := NewService(Dependencies{
		PaymentProvider: provider,
		AppID:           "wx1234567890",
	})
	env := config.NewEnv(map[string]string{
		"APP_ENV":     "testing",
		"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"LOG_CHANNEL": "stderr",
	})
	app, err := laravel.New(laravel.Options{
		Env: env,
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				RegisterInternalRoutes(route, expected, svc)
			},
		},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Global.Append(
				httpapi.LaravelRequestIDMiddleware{},
				httpapi.LaravelMethodNotAllowedMiddleware{},
			)
		},
	})
	if err != nil {
		t.Fatalf("创建 Laravel App 失败: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	return app
}

func TestInternalServiceTokenAndSimulateSuccessSwitch(t *testing.T) {
	const token = "internal-secret-token-for-test"
	simProvider, err := paymentchannel.OpenProvider(context.Background(), paymentchannel.ModeSimulation, "wx1234567890", paymentchannel.WechatConfig{})
	if err != nil {
		t.Fatalf("OpenProvider 失败: %v", err)
	}
	simApp := mountInternalApp(t, token, simProvider)

	// 1. 无令牌或错误令牌必须返回 401/1001。
	for _, path := range []string{"/api/v1/internal/refunds/dispatch", "/api/v1/internal/payments/simulate-success"} {
		reqNoTok := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(`{}`))
		recNoTok := httptest.NewRecorder()
		simApp.ServeHTTP(recNoTok, reqNoTok)
		if recNoTok.Code != http.StatusUnauthorized {
			t.Fatalf("%s 无令牌期望 401，实际 %d", path, recNoTok.Code)
		}
		var env httpapi.Envelope
		if err := json.Unmarshal(recNoTok.Body.Bytes(), &env); err != nil || env.Code != 1001 {
			t.Fatalf("%s 401 信封不符: err=%v body=%s", path, err, recNoTok.Body.String())
		}

		reqBadTok := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(`{}`))
		reqBadTok.Header.Set("X-Service-Token", "wrong-token")
		recBadTok := httptest.NewRecorder()
		simApp.ServeHTTP(recBadTok, reqBadTok)
		if recBadTok.Code != http.StatusUnauthorized {
			t.Fatalf("%s 错误令牌期望 401，实际 %d", path, recBadTok.Code)
		}
	}

	// 2. 合法令牌可到达 simulate-success（无 DB 返回 503）与 refunds/dispatch。
	reqSim := httptest.NewRequest(http.MethodPost, "/api/v1/internal/payments/simulate-success", bytes.NewBufferString(`{"merchant_order_no":"ORD1"}`))
	reqSim.Header.Set("X-Service-Token", token)
	recSim := httptest.NewRecorder()
	simApp.ServeHTTP(recSim, reqSim)
	if recSim.Code != http.StatusServiceUnavailable {
		t.Fatalf("simulate-success 无 DB 期望 503，实际 %d body=%s", recSim.Code, recSim.Body.String())
	}

	reqDisp := httptest.NewRequest(http.MethodPost, "/api/v1/internal/refunds/dispatch", nil)
	reqDisp.Header.Set("X-Service-Token", token)
	recDisp := httptest.NewRecorder()
	simApp.ServeHTTP(recDisp, reqDisp)
	if recDisp.Code == http.StatusNotFound || recDisp.Code == http.StatusUnauthorized {
		t.Fatalf("refunds/dispatch 合法令牌不应返回 404/401，实际 %d body=%s", recDisp.Code, recDisp.Body.String())
	}

	// 3. disabled（nil provider）模式下，simulate-success 不得挂载（返回 404）。
	disabledApp := mountInternalApp(t, token, nil)
	reqDis := httptest.NewRequest(http.MethodPost, "/api/v1/internal/payments/simulate-success", bytes.NewBufferString(`{"merchant_order_no":"ORD1"}`))
	reqDis.Header.Set("X-Service-Token", token)
	recDis := httptest.NewRecorder()
	disabledApp.ServeHTTP(recDis, reqDis)
	if recDis.Code != http.StatusNotFound {
		t.Fatalf("disabled 模式期望 simulate-success 返回 404，实际 %d", recDis.Code)
	}

	// 4. Batch 3.4 新增 :8081 内网业务与运维路由均受 X-Service-Token 保护且不返回 404。
	batch34Paths := []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/api/v1/internal/cards/balance?card_no=123456", nil},
		{http.MethodPost, "/api/v1/internal/cards/swipe", []byte(`{}`)},
		{http.MethodGet, "/api/v1/internal/charge-orders/paid-starts", nil},
		{http.MethodPost, "/api/v1/internal/charge-orders/auto-stop", nil},
		{http.MethodGet, "/api/v1/internal/charge-orders/ORD1/start-authorization", nil},
		{http.MethodGet, "/api/v1/internal/charge-orders/ORD1/stop-authorization?user_id=1", nil},
		{http.MethodPost, "/api/v1/internal/charge-orders/ORD1/start-result", []byte(`{}`)},
		{http.MethodPost, "/api/v1/internal/charge-orders/ORD1/end-result", []byte(`{}`)},
		{http.MethodPost, "/api/v1/internal/billing/dispatch", nil},
		{http.MethodPost, "/api/v1/internal/device-alerts/sync", nil},
		{http.MethodGet, "/api/v1/internal/diagnostics", nil},
		{http.MethodGet, "/api/v1/internal/worker/ops/streams", nil},
	}
	for _, tc := range batch34Paths {
		unauthReq := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
		unauthRec := httptest.NewRecorder()
		disabledApp.ServeHTTP(unauthRec, unauthReq)
		if unauthRec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s 无令牌期望 401，实际 %d", tc.method, tc.path, unauthRec.Code)
		}

		authReq := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
		authReq.Header.Set("X-Service-Token", token)
		authRec := httptest.NewRecorder()
		disabledApp.ServeHTTP(authRec, authReq)
		if authRec.Code == http.StatusNotFound || authRec.Code == http.StatusUnauthorized {
			t.Fatalf("%s %s 携带有效令牌返回意外 %d body=%s", tc.method, tc.path, authRec.Code, authRec.Body.String())
		}
	}

	// 5. Batch 3.5 scheduled-tasks 路由：无令牌返回 401/1001，携带令牌且未登记任务时返回业务 404/1004 信封。
	for _, tc := range []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/api/v1/internal/scheduled-tasks/demo_job/last-run", nil},
		{http.MethodPost, "/api/v1/internal/scheduled-tasks/demo_job/trigger", []byte(`{"trigger_reason":"manual"}`)},
	} {
		unauthReq := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
		unauthRec := httptest.NewRecorder()
		disabledApp.ServeHTTP(unauthRec, unauthReq)
		if unauthRec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s 无令牌期望 401，实际 %d", tc.method, tc.path, unauthRec.Code)
		}

		authReq := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
		authReq.Header.Set("X-Service-Token", token)
		authRec := httptest.NewRecorder()
		disabledApp.ServeHTTP(authRec, authReq)
		if authRec.Code != http.StatusNotFound {
			t.Fatalf("%s %s 未登记任务期望业务 404，实际 %d body=%s", tc.method, tc.path, authRec.Code, authRec.Body.String())
		}
		var env httpapi.Envelope
		if err := json.Unmarshal(authRec.Body.Bytes(), &env); err != nil || env.Code != 1004 {
			t.Fatalf("%s %s 期望 404/1004 JSON 信封，实际 err=%v body=%s", tc.method, tc.path, err, authRec.Body.String())
		}
	}
}
