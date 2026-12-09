package adminapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"

	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/platform/httpx"
)

func TestBatch34RoutesAndParsers(t *testing.T) {
	jwtSvc, err := token.New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("JWT 初始化失败: %v", err)
	}
	svc, err := NewService(Dependencies{JWT: jwtSvc})
	if err != nil {
		t.Fatalf("NewService 失败: %v", err)
	}
	app, err := laravel.New(laravel.Options{
		Env: config.NewEnv(map[string]string{
			"APP_ENV":     "testing",
			"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			"LOG_CHANNEL": "stderr",
		}),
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
	defer func() { _ = app.Close() }()

	cases := []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/api/v1/admin/orders", nil},
		{http.MethodGet, "/api/v1/admin/orders/1", nil},
		{http.MethodGet, "/api/v1/admin/orders/1/timeline", nil},
		{http.MethodGet, "/api/v1/admin/orders/1/process", nil},
		{http.MethodGet, "/api/v1/admin/billing/meter-reviews", nil},
		{http.MethodPost, "/api/v1/admin/billing/meter-reviews/1/propose", []byte(`{}`)},
		{http.MethodPost, "/api/v1/admin/billing/meter-reviews/1/decide", []byte(`{}`)},
		{http.MethodPost, "/api/v1/admin/billing/meter-reviews/1/resolve-amount", []byte(`{}`)},
		{http.MethodGet, "/api/v1/admin/dashboard", nil},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code == http.StatusNotFound {
			t.Fatalf("路由 %s %s 返回 404，疑似未挂载", tc.method, tc.path)
		}
		if rec.Code != http.StatusServiceUnavailable && rec.Code != http.StatusUnauthorized {
			t.Fatalf("路由 %s %s 返回意外状态码: %d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	if _, bad := parseAdminOrderFilters("business_status=invalid"); bad == "" {
		t.Fatal("非法 business_status 应被拒绝")
	}
	if _, _, bad := parseAdminProcessQuery("limit=2001"); bad == "" {
		t.Fatal("process limit > 2000 应被拒绝")
	}
	if after, limit, bad := parseAdminProcessQuery("after_id=50&limit=200"); bad != "" || after != 50 || limit != 200 {
		t.Fatalf("合法 process 参数解析失败: after=%d limit=%d bad=%q", after, limit, bad)
	}
}
