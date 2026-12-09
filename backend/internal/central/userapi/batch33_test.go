package userapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"

	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/platform/httpx"
)

func mountUserApp(t *testing.T, provider *paychannel.Provider) *laravel.App {
	t.Helper()
	jwtSvc, err := token.New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("JWT 初始化失败: %v", err)
	}
	svc, err := NewService(Dependencies{
		JWT:             jwtSvc,
		PaymentProvider: provider,
		AppID:           "wx1234567890",
	})
	if err != nil {
		t.Fatalf("NewService 失败: %v", err)
	}
	env := config.NewEnv(map[string]string{
		"APP_ENV":     "testing",
		"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"LOG_CHANNEL": "stderr",
	})
	app, err := laravel.New(laravel.Options{
		Env:    env,
		Errors: httpx.LaravelErrorHandler(),
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				RegisterRoutes(route, svc)
			},
		},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Global.Append(
				httpx.LaravelRequestIDMiddleware{},
				httpx.LaravelMethodNotAllowedMiddleware{},
			)
		},
	})
	if err != nil {
		t.Fatalf("创建 Laravel App 失败: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	return app
}

func TestBatch33UserRoutesAndPaymentSurfaceSwitch(t *testing.T) {
	simProvider, err := paychannel.OpenProvider(context.Background(), paychannel.ModeSimulation, "wx1234567890", paychannel.WechatConfig{})
	if err != nil || simProvider == nil {
		t.Fatalf("初始化 simulation provider 失败: %v", err)
	}
	simApp := mountUserApp(t, simProvider)

	// 1. C 端路由全量挂载（无认证返回 401/503，绝非 404）。
	routes := []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodPost, "/api/v1/user/wallet/recharge", []byte(`{}`)},
		{http.MethodPost, "/api/v1/user/scan/start", []byte(`{}`)},
		{http.MethodPost, "/api/v1/user/scan/coupon-quote", []byte(`{}`)},
		{http.MethodGet, "/api/v1/user/wallet/balance", nil},
		{http.MethodGet, "/api/v1/user/wallet/txns", nil},
		{http.MethodGet, "/api/v1/user/wallet/recharges", nil},
		{http.MethodGet, "/api/v1/user/wallet/refunds", nil},
		{http.MethodPost, "/api/v1/user/wallet/refund", []byte(`{}`)},
		{http.MethodGet, "/api/v1/user/bills", nil},
		{http.MethodGet, "/api/v1/user/bills/100", nil},
		{http.MethodPost, "/api/v1/user/bills/100/read", nil},
		{http.MethodGet, "/api/v1/user/invoice/my", nil},
		{http.MethodPost, "/api/v1/user/invoice/apply", []byte(`{}`)},
		{http.MethodPost, "/api/v1/user/development/payments/confirm", []byte(`{}`)},
	}
	for _, tc := range routes {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
		rec := httptest.NewRecorder()
		simApp.ServeHTTP(rec, req)
		if rec.Code == http.StatusNotFound {
			t.Fatalf("simulation 模式下路由 %s %s 返回 404", tc.method, tc.path)
		}
	}

	// simulation 模式下不应挂载微信回调。
	cbReq := httptest.NewRequest(http.MethodPost, "/api/v1/public/payments/wechat/callback", bytes.NewReader([]byte(`{}`)))
	cbRec := httptest.NewRecorder()
	simApp.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusNotFound {
		t.Fatalf("simulation 模式期望微信回调返回 404，实际 %d", cbRec.Code)
	}

	// 2. wechat_direct 模式：挂载微信回调，不挂载 development/payments/confirm。
	wxProvider := paychannel.NewWechatProviderForTest(nil)
	wxApp := mountUserApp(t, wxProvider)

	cbReq2 := httptest.NewRequest(http.MethodPost, "/api/v1/public/payments/wechat/callback", bytes.NewReader([]byte(`{}`)))
	cbRec2 := httptest.NewRecorder()
	wxApp.ServeHTTP(cbRec2, cbReq2)
	if cbRec2.Code == http.StatusNotFound {
		t.Fatalf("wechat_direct 模式期望挂载微信回调，实际返回 404")
	}

	devReq := httptest.NewRequest(http.MethodPost, "/api/v1/user/development/payments/confirm", bytes.NewReader([]byte(`{}`)))
	devRec := httptest.NewRecorder()
	wxApp.ServeHTTP(devRec, devReq)
	if devRec.Code != http.StatusNotFound {
		t.Fatalf("wechat_direct 模式期望 development/payments/confirm 返回 404，实际 %d", devRec.Code)
	}
}
