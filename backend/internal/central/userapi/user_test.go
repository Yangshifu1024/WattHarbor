package userapi

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	_ "modernc.org/sqlite"

	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/feedback"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/integration/wechat"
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

// startStubRedis 启动处理 GET/PING/QUIT 的最小 RESP2 服务，供离线验证 UserAuthMiddleware。
// sessionExists 为假时 GET 返回空，表示会话已失效；为真时按 sid 返回 uid 与令牌一致的会话体。
func startStubRedis(t *testing.T, sessionExists *atomic.Bool) *goredis.Client {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动 RESP2 stub 失败: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				rd := bufio.NewReader(c)
				for {
					args, err := readRESPArray(rd)
					if err != nil || len(args) == 0 {
						return
					}
					switch strings.ToUpper(args[0]) {
					case "HELLO":
						_, _ = io.WriteString(c, "-ERR unknown command 'HELLO'\r\n")
					case "PING":
						_, _ = io.WriteString(c, "+PONG\r\n")
					case "GET":
						if !sessionExists.Load() || len(args) < 2 {
							_, _ = io.WriteString(c, "$-1\r\n")
							continue
						}
						uid := "1001"
						if strings.HasSuffix(args[1], "sid-1002") {
							uid = "1002"
						}
						body := `{"uid":"` + uid + `","openid":"oid-` + uid + `"}`
						_, _ = io.WriteString(c, "$"+strconv.Itoa(len(body))+"\r\n"+body+"\r\n")
					case "QUIT":
						_, _ = io.WriteString(c, "+OK\r\n")
						return
					default:
						_, _ = io.WriteString(c, "+OK\r\n")
					}
				}
			}(conn)
		}
	}()

	cli := goredis.NewClient(&goredis.Options{
		Addr:            ln.Addr().String(),
		Protocol:        2,
		DisableIdentity: true,
	})
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

func readRESPArray(rd *bufio.Reader) ([]string, error) {
	line, err := rd.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("unexpected RESP prefix: %q", line)
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, fmt.Errorf("invalid RESP array len: %q", line)
	}
	args := make([]string, 0, n)
	for range n {
		hdr, err := rd.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimSuffix(strings.TrimSuffix(hdr, "\n"), "\r")
		if !strings.HasPrefix(hdr, "$") {
			return nil, fmt.Errorf("unexpected bulk header: %q", hdr)
		}
		size, err := strconv.Atoi(hdr[1:])
		if err != nil || size < 0 {
			return nil, fmt.Errorf("invalid bulk size: %q", hdr)
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(rd, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}

func TestUserAPIAuthMiddlewareLimitsAndContracts(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()
	if _, err := sqlDB.Exec(`CREATE TABLE user (id INTEGER PRIMARY KEY, status TEXT NOT NULL, deleted_at TEXT NULL)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	if _, err := sqlDB.Exec(`INSERT INTO user (id, status) VALUES (1001, 'active'), (1002, 'frozen')`); err != nil {
		t.Fatalf("插数失败: %v", err)
	}

	var sessionExists atomic.Bool
	sessionExists.Store(true)
	redisCli := startStubRedis(t, &sessionExists)

	jwtSvc, err := token.New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("JWT 初始化失败: %v", err)
	}
	wxProvider := paychannel.NewWechatProviderForTest(nil)
	svc, err := NewService(Dependencies{
		DB:              sqlDB,
		Cache:           redisCli,
		JWT:             jwtSvc,
		PaymentProvider: wxProvider,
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
	defer func() { _ = app.Close() }()

	activeToken, err := jwtSvc.SignUser(1001, "oid-1001", "sid-1001")
	if err != nil {
		t.Fatalf("签发活跃用户 JWT 失败: %v", err)
	}
	frozenToken, err := jwtSvc.SignUser(1002, "oid-1002", "sid-1002")
	if err != nil {
		t.Fatalf("签发冻结用户 JWT 失败: %v", err)
	}

	decodeEnv := func(rec *httptest.ResponseRecorder) httpx.Envelope {
		t.Helper()
		var out httpx.Envelope
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("解码 Envelope 失败: %v body=%s", err, rec.Body.String())
		}
		return out
	}

	// 1. 英文 vs 中文认证错误消息契约（无效令牌、会话过期、账号冻结）。
	for _, tc := range []struct {
		name       string
		method     string
		path       string
		token      string
		exists     bool
		wantStatus int
		wantCode   uint16
		wantMsg    string
	}{
		{"profile invalid token", http.MethodGet, "/api/v1/user/profile", "", true, http.StatusUnauthorized, 1001, "access token invalid"},
		{"charge stop invalid token", http.MethodPost, "/api/v1/user/charge/stop", "", true, http.StatusUnauthorized, 1001, "access token invalid"},
		{"profile expired session", http.MethodGet, "/api/v1/user/profile", activeToken, false, http.StatusUnauthorized, 1001, "session expired"},
		{"charge stop frozen", http.MethodPost, "/api/v1/user/charge/stop", frozenToken, true, http.StatusForbidden, 1003, "account frozen"},
		{"wallet balance invalid token", http.MethodGet, "/api/v1/user/wallet/balance", "", true, http.StatusUnauthorized, 1001, "登录已失效，请重新登录"},
		{"wallet balance expired", http.MethodGet, "/api/v1/user/wallet/balance", activeToken, false, http.StatusUnauthorized, 1001, "登录已失效，请重新登录"},
		{"nickname frozen", http.MethodPost, "/api/v1/user/profile/nickname", frozenToken, true, http.StatusForbidden, 1003, "账号已冻结"},
	} {
		sessionExists.Store(tc.exists)
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(`{}`))
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != tc.wantStatus {
			t.Fatalf("%s 期望 HTTP %d，实际 %d: %s", tc.name, tc.wantStatus, rec.Code, rec.Body.String())
		}
		envOut := decodeEnv(rec)
		if envOut.Code != tc.wantCode || envOut.Message != tc.wantMsg {
			t.Fatalf("%s 期望 code=%d msg=%q，实际 code=%d msg=%q", tc.name, tc.wantCode, tc.wantMsg, envOut.Code, envOut.Message)
		}
	}
	sessionExists.Store(true)

	// 2. wallet/recharge 与 wallet/refund 参数不合法返回 400/1005，且字段明细落在 Envelope.Data（而非 Envelope.Errors）。
	for _, path := range []string{"/api/v1/user/wallet/recharge", "/api/v1/user/wallet/refund"} {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(`{"request_id":"not-a-uuid","amount_cents":0}`))
		req.Header.Set("Authorization", "Bearer "+activeToken)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s 期望 400，实际 %d: %s", path, rec.Code, rec.Body.String())
		}
		envOut := decodeEnv(rec)
		if envOut.Code != 1005 || len(envOut.Errors) != 0 {
			t.Fatalf("%s 期望 code=1005 且 Errors 为空，实际 %+v", path, envOut)
		}
		items, ok := envOut.Data.([]any)
		if !ok || len(items) != 2 {
			t.Fatalf("%s 期望 Envelope.Data 包含 2 条字段错误，实际 %#v", path, envOut.Data)
		}
	}

	// 3. 路由组默认 16 KiB 上限与路由级 4 KiB 覆盖上限生效。
	oversizeNick := fmt.Sprintf(`{"nickname":%q}`, strings.Repeat("a", 5<<10))
	nickReq := httptest.NewRequest(http.MethodPost, "/api/v1/user/profile/nickname", bytes.NewBufferString(oversizeNick))
	nickReq.Header.Set("Authorization", "Bearer "+activeToken)
	nickRec := httptest.NewRecorder()
	app.ServeHTTP(nickRec, nickReq)
	if nickRec.Code != http.StatusBadRequest {
		t.Fatalf("超过 4 KiB 的昵称请求期望 400，实际 %d: %s", nickRec.Code, nickRec.Body.String())
	}

	// 4. 微信支付回调验签失败返回 400/3001。
	cbReq := httptest.NewRequest(http.MethodPost, "/api/v1/public/payments/wechat/callback", bytes.NewBufferString(`{"bad":true}`))
	cbRec := httptest.NewRecorder()
	app.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusBadRequest {
		t.Fatalf("非法微信回调期望 400，实际 %d: %s", cbRec.Code, cbRec.Body.String())
	}
	cbEnv := decodeEnv(cbRec)
	if cbEnv.Code != 3001 {
		t.Fatalf("非法微信回调期望 code=3001，实际 %d", cbEnv.Code)
	}
}

func TestUserRuntimeConfig(t *testing.T) {
	ctx := t.Context()
	jwtSvc, err := token.New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("JWT 初始化失败: %v", err)
	}
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	simPay, err := paychannel.OpenProvider(ctx, paychannel.ModeSimulation, "", paychannel.WechatConfig{})
	if err != nil {
		t.Fatalf("初始化模拟支付失败: %v", err)
	}
	wechatLogin, err := wechat.NewLoginChannel(wechat.LoginModeWechat, "wx_app", "wx_secret")
	if err != nil {
		t.Fatalf("初始化微信登录渠道失败: %v", err)
	}

	for _, tc := range []struct {
		name        string
		login       *wechat.LoginChannel
		pay         *paychannel.Provider
		wantLogin   string
		wantPayment string
	}{
		{"default development + disabled", nil, nil, "development", "disabled"},
		{"development + simulation", nil, simPay, "development", "simulation"},
		{"wechat + disabled", wechatLogin, nil, "wechat", "disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, err := NewService(Dependencies{
				DB:              sqlDB,
				JWT:             jwtSvc,
				LoginChannel:    tc.login,
				PaymentProvider: tc.pay,
			})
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
			})
			if err != nil {
				t.Fatalf("创建 Laravel App 失败: %v", err)
			}
			defer func() { _ = app.Close() }()

			req := httptest.NewRequest(http.MethodGet, "/api/v1/user/runtime", nil)
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
			}
			var out struct {
				Code int `json:"code"`
				Data struct {
					LoginMode   string `json:"login_mode"`
					PaymentMode string `json:"payment_mode"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("解析响应失败: %v", err)
			}
			if out.Code != 0 || out.Data.LoginMode != tc.wantLogin || out.Data.PaymentMode != tc.wantPayment {
				t.Fatalf("期望 login=%s payment=%s，实际 %+v", tc.wantLogin, tc.wantPayment, out)
			}
		})
	}
}

func TestUserScanOffersMissingPricing(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	stmts := []string{
		`CREATE TABLE device_meta (live_device_id TEXT PRIMARY KEY, status TEXT NOT NULL)`,
		`CREATE TABLE station (id INTEGER PRIMARY KEY, status TEXT NOT NULL, deleted_at TEXT)`,
		`CREATE TABLE pricing_rule (
			id INTEGER PRIMARY KEY,
			station_id INTEGER NOT NULL,
			device_id TEXT,
			version INTEGER NOT NULL,
			channel TEXT NOT NULL,
			spec_json TEXT NOT NULL,
			status TEXT NOT NULL,
			deleted_at TEXT,
			effective_from TEXT,
			effective_to TEXT
		)`,
		`INSERT INTO device_meta (live_device_id, status) VALUES ('dev001', 'enabled')`,
		`INSERT INTO station (id, status, deleted_at) VALUES (1, 'active', NULL)`,
	}
	for _, stmt := range stmts {
		if _, err := sqlDB.Exec(stmt); err != nil {
			t.Fatalf("初始化表失败: %v", err)
		}
	}

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/internal/scan/resolve" {
			http.NotFound(w, r)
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
					"port_id":     "P001_1",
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
	})
	if err != nil {
		t.Fatalf("创建 Laravel App 失败: %v", err)
	}
	defer func() { _ = app.Close() }()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/user/scan/offers", bytes.NewBufferString(`{"port_id":"P001_1"}`))
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("未发布方案期望 HTTP 409，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var out httpx.Envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解码 Envelope 失败: %v", err)
	}
	if out.Code != 2004 || out.Message != "当前站点暂未发布充电方案" {
		t.Fatalf("未发布方案期望 code=2004 msg=%q，实际 code=%d msg=%q", "当前站点暂未发布充电方案", out.Code, out.Message)
	}
}

func TestUserOrderFeedbackAndList(t *testing.T) {
	ctx := t.Context()
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	for _, stmt := range []string{
		`CREATE TABLE user (id INTEGER PRIMARY KEY, status TEXT NOT NULL, deleted_at TEXT NULL)`,
		`CREATE TABLE charge_order (id INTEGER PRIMARY KEY, user_id INTEGER NOT NULL, order_no TEXT NOT NULL, deleted_at TEXT NULL)`,
		`CREATE TABLE feedback (
			id INTEGER PRIMARY KEY,
			user_id INTEGER NOT NULL,
			order_id INTEGER NOT NULL,
			device_id TEXT NULL,
			rating INTEGER NULL,
			category TEXT NOT NULL,
			content TEXT NULL,
			status TEXT NOT NULL,
			replied_by INTEGER NULL,
			replied_at DATETIME NULL,
			reply_content TEXT NULL,
			created_at DATETIME NOT NULL,
			deleted_at TEXT NULL
		)`,
		`INSERT INTO user (id, status) VALUES (1001, 'active'), (1002, 'active')`,
		`INSERT INTO charge_order (id, user_id, order_no, deleted_at) VALUES (42, 1001, 'C202612090042', NULL), (43, 1001, 'C202612090043', NULL), (44, 1002, 'C202612090044', NULL)`,
		// 订单 42：一条软删除记录 + 一条已回复的有效记录；订单 43：待处理记录；订单 44：他人记录（应隔离）
		`INSERT INTO feedback (id, user_id, order_id, device_id, rating, category, content, status, replied_by, replied_at, reply_content, created_at, deleted_at) VALUES
			(1, 1001, 42, 'DEV-1', 4, 'rating', '已删除反馈', 'pending', NULL, NULL, NULL, '2026-12-09 08:00:00', '2026-12-09 09:00:00'),
			(2, 1001, 42, 'DEV-1', 5, 'suggestion', '希望夜间灯再亮一点', 'processed', 9, '2026-12-09 11:30:00', '已安排运维巡检照明，感谢建议。', '2026-12-09 10:00:00', NULL),
			(3, 1001, 43, 'DEV-2', 3, 'complaint', '端口松动', 'pending', NULL, NULL, NULL, '2026-12-09 12:00:00', NULL),
			(4, 1002, 44, 'DEV-3', 5, 'rating', '他人评价', 'processed', 9, '2026-12-09 13:00:00', '他人回复', '2026-12-09 12:30:00', NULL)`,
	} {
		if _, err := sqlDB.Exec(stmt); err != nil {
			t.Fatalf("初始化测试数据失败: %v (%s)", err, stmt)
		}
	}

	if got, err := feedback.GetUserOrderFeedback(ctx, sqlDB, 0, 42); err != nil || got != nil {
		t.Fatalf("userID=0 期望 nil/nil，实际 got=%v err=%v", got, err)
	}
	if got, err := feedback.GetUserOrderFeedback(ctx, sqlDB, 1001, 0); err != nil || got != nil {
		t.Fatalf("orderID=0 期望 nil/nil，实际 got=%v err=%v", got, err)
	}
	if got, err := feedback.GetUserOrderFeedback(ctx, sqlDB, 1001, 44); err != nil || got != nil {
		t.Fatalf("他人订单期望 nil/nil，实际 got=%v err=%v", got, err)
	}

	fb, err := feedback.GetUserOrderFeedback(ctx, sqlDB, 1001, 42)
	if err != nil || fb == nil {
		t.Fatalf("已评价订单期望返回摘要，实际 fb=%v err=%v", fb, err)
	}
	if fb.Status != "processed" || fb.ReplyContent == nil || *fb.ReplyContent != "已安排运维巡检照明，感谢建议。" || fb.RepliedAt == nil {
		t.Fatalf("订单评价回复摘要异常: %+v", fb)
	}

	// 验证 UserOrderDetailReply JSON 序列化（未评价 vs 已回复）
	emptyRaw, err := json.Marshal(charging.UserOrderDetailReply{OrderID: 42, FeedbackSubmitted: false})
	if err != nil {
		t.Fatalf("序列化未评价订单失败: %v", err)
	}
	var emptyPayload map[string]any
	if err := json.Unmarshal(emptyRaw, &emptyPayload); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	if _, hasFeedback := emptyPayload["feedback"]; hasFeedback || emptyPayload["feedback_submitted"] != false {
		t.Fatalf("未评价订单不应返回 feedback 字段: %s", emptyRaw)
	}

	couponName := "满 1 元减 5 毛"
	detailRaw, err := json.Marshal(charging.UserOrderDetailReply{
		OrderID:           42,
		DiscountCents:     50,
		CouponName:        &couponName,
		FeedbackSubmitted: true,
		Feedback: &charging.UserFeedbackReply{
			ID:           fb.ID,
			Rating:       fb.Rating,
			Category:     fb.Category,
			Content:      fb.Content,
			Status:       fb.Status,
			ReplyContent: fb.ReplyContent,
			RepliedAt:    fb.RepliedAt,
			CreatedAt:    fb.CreatedAt,
		},
	})
	if err != nil {
		t.Fatalf("序列化 UserOrderDetailReply 失败: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(detailRaw, &payload); err != nil {
		t.Fatalf("反序列化 JSON 失败: %v", err)
	}
	if payload["feedback_submitted"] != true || payload["discount_cents"] != float64(50) || payload["coupon_name"] != couponName {
		t.Fatalf("期望 feedback_submitted=true 及优惠券字段，实际 %v", payload)
	}
	fbJSON, ok := payload["feedback"].(map[string]any)
	if !ok || fbJSON["reply_content"] != "已安排运维巡检照明，感谢建议。" || fbJSON["status"] != "processed" || fbJSON["replied_at"] == nil {
		t.Fatalf("订单详情 feedback 字段异常: %s", detailRaw)
	}
	if _, leaked := payload["OrderID"]; leaked {
		t.Fatalf("内部 OrderID 不应暴露在 JSON 响应中: %s", detailRaw)
	}

	// 端到端验证 GET /api/v1/user/feedback 鉴权、状态校验、数据隔离与分页。
	var sessionExists atomic.Bool
	sessionExists.Store(true)
	redisCli := startStubRedis(t, &sessionExists)
	jwtSvc, err := token.New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("JWT 初始化失败: %v", err)
	}
	userToken, err := jwtSvc.SignUser(1001, "oid-1001", "sid-1001")
	if err != nil {
		t.Fatalf("签发用户 JWT 失败: %v", err)
	}
	svc, err := NewService(Dependencies{DB: sqlDB, Cache: redisCli, JWT: jwtSvc})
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
	})
	if err != nil {
		t.Fatalf("创建 Laravel App 失败: %v", err)
	}
	defer func() { _ = app.Close() }()

	// 1) 未登录 401
	unauthRec := httptest.NewRecorder()
	app.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/api/v1/user/feedback", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录期望 401，实际 %d: %s", unauthRec.Code, unauthRec.Body.String())
	}

	// 2) 非法 status 400
	badReq := httptest.NewRequest(http.MethodGet, "/api/v1/user/feedback?status=invalid", nil)
	badReq.Header.Set("Authorization", "Bearer "+userToken)
	badRec := httptest.NewRecorder()
	app.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("非法 status 期望 400，实际 %d: %s", badRec.Code, badRec.Body.String())
	}

	// 3) 默认全量列表：仅本人未删除两条，按 id 倒序，含 order_no 与 reply_content，不泄露他人或 replied_by
	allReq := httptest.NewRequest(http.MethodGet, "/api/v1/user/feedback?page=1&page_size=20", nil)
	allReq.Header.Set("Authorization", "Bearer "+userToken)
	allRec := httptest.NewRecorder()
	app.ServeHTTP(allRec, allReq)
	if allRec.Code != http.StatusOK {
		t.Fatalf("查询全部反馈期望 200，实际 %d: %s", allRec.Code, allRec.Body.String())
	}
	var listResp struct {
		Code int `json:"code"`
		Data struct {
			Items    []map[string]any `json:"items"`
			Total    int64            `json:"total"`
			Page     uint             `json:"page"`
			PageSize uint             `json:"page_size"`
		} `json:"data"`
	}
	if err := json.Unmarshal(allRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("解析列表响应失败: %v", err)
	}
	if listResp.Code != 0 || listResp.Data.Total != 2 || len(listResp.Data.Items) != 2 || listResp.Data.Page != 1 || listResp.Data.PageSize != 20 {
		t.Fatalf("全部反馈列表统计异常: %s", allRec.Body.String())
	}
	if listResp.Data.Items[0]["order_no"] != "C202612090043" || listResp.Data.Items[1]["order_no"] != "C202612090042" {
		t.Fatalf("排序或关联订单号异常: %+v", listResp.Data.Items)
	}
	if _, leaked := listResp.Data.Items[1]["replied_by"]; leaked {
		t.Fatalf("不应向用户端暴露 replied_by: %s", allRec.Body.String())
	}
	if listResp.Data.Items[1]["reply_content"] != "已安排运维巡检照明，感谢建议。" {
		t.Fatalf("官方回复字段缺失: %+v", listResp.Data.Items[1])
	}

	// 4) 按 status=processed 过滤仅返回已回复记录
	filteredReq := httptest.NewRequest(http.MethodGet, "/api/v1/user/feedback?status=processed&page=1&page_size=10", nil)
	filteredReq.Header.Set("Authorization", "Bearer "+userToken)
	filteredRec := httptest.NewRecorder()
	app.ServeHTTP(filteredRec, filteredReq)
	if filteredRec.Code != http.StatusOK {
		t.Fatalf("按状态筛选期望 200，实际 %d: %s", filteredRec.Code, filteredRec.Body.String())
	}
	if err := json.Unmarshal(filteredRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("解析筛选响应失败: %v", err)
	}
	if listResp.Data.Total != 1 || len(listResp.Data.Items) != 1 || listResp.Data.Items[0]["id"] != "2" {
		t.Fatalf("按 processed 筛选结果异常: %s", filteredRec.Body.String())
	}

	// 5) 扫码启动支付方式校验：非法 pay_method 返回 400/1005
	badPayReq := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/user/scan/start",
		bytes.NewBufferString(`{"client_request_id":"11111111-1111-4111-8111-111111111111","port_id":"DEV00001:1","offer_id":1,"pay_method":"alipay"}`),
	)
	badPayReq.Header.Set("Authorization", "Bearer "+userToken)
	badPayRec := httptest.NewRecorder()
	app.ServeHTTP(badPayRec, badPayReq)
	if badPayRec.Code != http.StatusBadRequest {
		t.Fatalf("非法 pay_method 期望 400，实际 %d: %s", badPayRec.Code, badPayRec.Body.String())
	}
	var badPayEnv struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(badPayRec.Body.Bytes(), &badPayEnv); err != nil {
		t.Fatalf("解析非法 pay_method 响应失败: %v", err)
	}
	if badPayEnv.Code != 1005 {
		t.Fatalf("非法 pay_method 期望 code=1005，实际 %d: %s", badPayEnv.Code, badPayRec.Body.String())
	}
}
