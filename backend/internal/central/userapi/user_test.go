package userapi

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	_ "modernc.org/sqlite"

	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/serviceclient"
)

func TestUserScanResolvePortAndRoutes(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	if _, err := sqlDB.Exec(`CREATE TABLE device_meta (live_device_id TEXT PRIMARY KEY, status TEXT NOT NULL)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	if _, err := sqlDB.Exec(`INSERT INTO device_meta (live_device_id, status) VALUES ('dev001', 'disabled')`); err != nil {
		t.Fatalf("插数失败: %v", err)
	}

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/internal/scan/resolve" {
			http.NotFound(w, r)
			return
		}
		code := r.URL.Query().Get("code")
		if code == "missing" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    0,
			"message": "ok",
			"data": map[string]any{
				"kind":       "port",
				"device_id":  "dev001",
				"station_id": 1,
				"port": map[string]any{
					"port_id":     code,
					"device_id":   "dev001",
					"port_no":     1,
					"port_status": "idle",
					"online":      true,
					"available":   true,
				},
			},
		})
	}))
	defer gwSrv.Close()

	gwClient, err := serviceclient.New(gwSrv.URL, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("Gateway 客户端创建失败: %v", err)
	}
	jwtSvc, err := token.New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("JWT 初始化失败: %v", err)
	}
	svc, err := NewService(Dependencies{
		DB:      sqlDB,
		JWT:     jwtSvc,
		Gateway: gwClient,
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
		Env: env,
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

	// 1. 二维码链接提取并结合 Central device_meta 运营状态将 disabled 设备的 available 收敛为 false。
	req := httptest.NewRequest(http.MethodPost, "/api/v1/user/scan/resolve", bytes.NewBufferString(`{"code":"https://wh.example.com/q?code=P001_1"}`))
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("扫码解析期望 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var resEnv struct {
		Code int `json:"code"`
		Data struct {
			DeviceStatus string `json:"device_status"`
			Port         struct {
				PortID    string `json:"port_id"`
				Available bool   `json:"available"`
			} `json:"port"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resEnv); err != nil {
		t.Fatalf("解码扫码响应失败: %v", err)
	}
	if resEnv.Data.DeviceStatus != "disabled" || resEnv.Data.Port.Available || resEnv.Data.Port.PortID != "P001_1" {
		t.Fatalf("停用设备端口应返回 available=false: %+v", resEnv.Data)
	}

	// 2. 拒绝带用户信息段的恶意二维码 URL。
	badReq := httptest.NewRequest(http.MethodPost, "/api/v1/user/scan/resolve", bytes.NewBufferString(`{"code":"https://@evil.com/?code=P001_1"}`))
	badRec := httptest.NewRecorder()
	app.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("非法二维码链接期望 400，实际 %d", badRec.Code)
	}

	// 3. scan/port 找不到端口编码返回 404/1004。
	missReq := httptest.NewRequest(http.MethodPost, "/api/v1/user/scan/port", bytes.NewBufferString(`{"port_id":"missing"}`))
	missRec := httptest.NewRecorder()
	app.ServeHTTP(missRec, missReq)
	if missRec.Code != http.StatusNotFound {
		t.Fatalf("缺失端口期望 404，实际 %d: %s", missRec.Code, missRec.Body.String())
	}

	// 4. auth/login 空 code 返回 400/1005。
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/user/auth/login", bytes.NewBufferString(`{"code":""}`))
	loginRec := httptest.NewRecorder()
	app.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusBadRequest {
		t.Fatalf("空登录 code 期望 400，实际 %d", loginRec.Code)
	}
}
