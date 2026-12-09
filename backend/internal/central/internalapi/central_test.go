package internalapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/middleware"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/platform/httpx"
)

func mountInternalApp(t *testing.T, token string, provider *paychannel.Provider) *laravel.App {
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
		Env:    env,
		Errors: httpx.LaravelErrorHandler(),
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				RegisterInternalRoutes(route, expected, svc)
			},
		},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Remove(
				middleware.TrustHosts{},
				middleware.TrimStrings{},
				middleware.ConvertEmptyStrings{},
			)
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

func TestInternalServiceTokenAndSimulateSuccessSwitch(t *testing.T) {
	const token = "internal-secret-token-for-test"
	simProvider, err := paychannel.OpenProvider(context.Background(), paychannel.ModeSimulation, "wx1234567890", paychannel.WechatConfig{})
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
		var env httpx.Envelope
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

	// 4. :8081 内网业务与运维路由均受 X-Service-Token 保护且不返回 404。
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

	// 5. scheduled-tasks 路由：无令牌返回 401/1001，携带令牌且未登记任务时返回业务 404/1004 信封。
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
		var env httpx.Envelope
		if err := json.Unmarshal(authRec.Body.Bytes(), &env); err != nil || env.Code != 1004 {
			t.Fatalf("%s %s 期望 404/1004 JSON 信封，实际 err=%v body=%s", tc.method, tc.path, err, authRec.Body.String())
		}
	}
}

func TestInternalValidationLimitsAndErrorContracts(t *testing.T) {
	const token = "internal-secret-token-for-test"
	simProvider, err := paychannel.OpenProvider(context.Background(), paychannel.ModeSimulation, "wx1234567890", paychannel.WechatConfig{})
	if err != nil {
		t.Fatalf("OpenProvider 失败: %v", err)
	}
	app := mountInternalApp(t, token, simProvider)

	postJSON := func(path string, body []byte) (*httptest.ResponseRecorder, httpx.Envelope) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("X-Service-Token", token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		var env httpx.Envelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("%s 解码响应信封失败: err=%v body=%s", path, err, rec.Body.String())
		}
		return rec, env
	}

	// 1. simulate-success 严格校验：缺失字段与未知字段均返回 400/1005。
	for _, body := range []string{`{}`, `{"merchant_order_no":"   "}`, `{"merchant_order_no":"ORD1","extra":1}`} {
		rec, env := postJSON("/api/v1/internal/payments/simulate-success", []byte(body))
		if rec.Code != http.StatusBadRequest || env.Code != 1005 {
			t.Fatalf("simulate-success body=%s 期望 400/1005，实际 %d/%d body=%s", body, rec.Code, env.Code, rec.Body.String())
		}
	}

	// 2. triggerTaskRequest 校验与 scheduled-tasks task_code 长度校验。
	recBadCode, envBadCode := postJSON("/api/v1/internal/scheduled-tasks/"+strings.Repeat("a", 65)+"/trigger", []byte(`{"trigger_reason":"manual"}`))
	if recBadCode.Code != http.StatusBadRequest || envBadCode.Code != 1005 {
		t.Fatalf("超长 task_code 期望 400/1005，实际 %d/%d", recBadCode.Code, envBadCode.Code)
	}

	// 3. 调度分发端点无 DB/依赖时返回 503/5003 且保留部分进度字段；refunds/dispatch 未配置 worker 时返回 200/0。
	for _, tc := range []struct {
		path      string
		dataField string
	}{
		{"/api/v1/internal/billing/dispatch", "completed"},
		{"/api/v1/internal/charge-orders/auto-stop", "stopped"},
		{"/api/v1/internal/device-alerts/sync", "raised"},
	} {
		rec, env := postJSON(tc.path, nil)
		if rec.Code != http.StatusServiceUnavailable || env.Code != 5003 {
			t.Fatalf("%s 期望 503/5003，实际 %d/%d body=%s", tc.path, rec.Code, env.Code, rec.Body.String())
		}
		m, ok := env.Data.(map[string]any)
		if !ok || m[tc.dataField] == nil {
			t.Fatalf("%s 期望 data.%s 字段，实际 data=%#v", tc.path, tc.dataField, env.Data)
		}
	}
	recRefund, envRefund := postJSON("/api/v1/internal/refunds/dispatch", nil)
	if recRefund.Code != http.StatusOK || envRefund.Code != 0 {
		t.Fatalf("refunds/dispatch 期望 200/0，实际 %d/%d body=%s", recRefund.Code, envRefund.Code, recRefund.Body.String())
	}

	// 4. end-result 放宽至 64 KiB，而默认组限制为 16 KiB。
	largePad := strings.Repeat("x", 20<<10)
	recSwipeBig, envSwipeBig := postJSON("/api/v1/internal/cards/swipe", []byte(`{"card_no":"`+largePad+`"}`))
	if (recSwipeBig.Code != http.StatusBadRequest && recSwipeBig.Code != http.StatusRequestEntityTooLarge) || envSwipeBig.Code != 1005 {
		t.Fatalf("cards/swipe >16KiB 期望 400或413/1005，实际 %d/%d body=%s", recSwipeBig.Code, envSwipeBig.Code, recSwipeBig.Body.String())
	}
	recEndMedium, envEndMedium := postJSON("/api/v1/internal/charge-orders/ORD1/end-result", []byte(`{"order_no":"ORD1","pad":"`+largePad+`"}`))
	if recEndMedium.Code != http.StatusServiceUnavailable || envEndMedium.Code != 5001 {
		t.Fatalf("end-result 20KiB 应穿过 64KiB 限流到达无 DB 503/5001，实际 %d/%d body=%s", recEndMedium.Code, envEndMedium.Code, recEndMedium.Body.String())
	}

	// 5. 校验 httpx.NewErrorWithData 在 LaravelErrorHandler 下的 409/2009、409/2010 与 triggerTaskRequest 校验渲染。
	errApp, err := laravel.New(laravel.Options{
		Env: config.NewEnv(map[string]string{
			"APP_ENV":     "testing",
			"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			"LOG_CHANNEL": "stderr",
		}),
		Errors: httpx.LaravelErrorHandler(),
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				route.Get("/err-swipe", func(_ *web.Request) *web.Response {
					return web.Fail(httpx.NewErrorWithData(http.StatusConflict, 2009, "余额不足", map[string]bool{
						"insufficient_balance": true,
					}))
				})
				route.Get("/err-sched", func(_ *web.Request) *web.Response {
					return web.Fail(httpx.NewError(http.StatusConflict, 2010, "任务已暂停"))
				})
				route.Post("/validate-trigger", func(r *web.Request) *web.Response {
					in, err := httpx.ValidateStrict[triggerTaskRequest](r, 16<<10, false)
					if err != nil {
						return web.Fail(err)
					}
					return httpx.OK(r, in)
				})
			},
		},
	})
	if err != nil {
		t.Fatalf("创建测试应用失败: %v", err)
	}
	defer func() { _ = errApp.Close() }()

	for _, body := range []string{`{}`, `{"trigger_reason":"   "}`, `{"trigger_reason":"ok","extra":1}`} {
		reqTrig := httptest.NewRequest(http.MethodPost, "/validate-trigger", bytes.NewBufferString(body))
		reqTrig.Header.Set("Content-Type", "application/json")
		recTrig := httptest.NewRecorder()
		errApp.ServeHTTP(recTrig, reqTrig)
		var trigEnv httpx.Envelope
		if err := json.Unmarshal(recTrig.Body.Bytes(), &trigEnv); err != nil || recTrig.Code != http.StatusBadRequest || trigEnv.Code != 1005 {
			t.Fatalf("validate-trigger body=%s 期望 400/1005，实际 %d/%d body=%s", body, recTrig.Code, trigEnv.Code, recTrig.Body.String())
		}
	}

	recErrSwipe := httptest.NewRecorder()
	errApp.ServeHTTP(recErrSwipe, httptest.NewRequest(http.MethodGet, "/err-swipe", nil))
	var swipeEnv httpx.Envelope
	if err := json.Unmarshal(recErrSwipe.Body.Bytes(), &swipeEnv); err != nil || recErrSwipe.Code != http.StatusConflict || swipeEnv.Code != 2009 {
		t.Fatalf("err-swipe 期望 409/2009，实际 %d/%d body=%s", recErrSwipe.Code, swipeEnv.Code, recErrSwipe.Body.String())
	}
	if m, ok := swipeEnv.Data.(map[string]any); !ok || m["insufficient_balance"] != true {
		t.Fatalf("err-swipe insufficient_balance 字段不符: %#v", swipeEnv.Data)
	}

	recErrSched := httptest.NewRecorder()
	errApp.ServeHTTP(recErrSched, httptest.NewRequest(http.MethodGet, "/err-sched", nil))
	var schedEnv httpx.Envelope
	if err := json.Unmarshal(recErrSched.Body.Bytes(), &schedEnv); err != nil || recErrSched.Code != http.StatusConflict || schedEnv.Code != 2010 {
		t.Fatalf("err-sched 期望 409/2010，实际 %d/%d body=%s", recErrSched.Code, schedEnv.Code, recErrSched.Body.String())
	}
}
