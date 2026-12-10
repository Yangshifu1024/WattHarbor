package adminapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"

	"strings"
	"testing"

	grant "github.com/shipfastlabs/grant/src/go"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	_ "modernc.org/sqlite"

	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/export"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

func testEnv() *config.Env {
	return config.NewEnv(map[string]string{
		"APP_ENV":     "testing",
		"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"LOG_CHANNEL": "stderr",
	})
}

func decodeEnvelope(t *testing.T, rec *httptest.ResponseRecorder) httpx.Envelope {
	t.Helper()
	var env httpx.Envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应信封失败: err=%v body=%s", err, rec.Body.String())
	}
	return env
}

func TestRateLimitingWithGoLaravelRateAndMemoryFallback(t *testing.T) {
	jwtSvc, err := token.New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("JWT 初始化失败: %v", err)
	}
	svc, err := NewService(Dependencies{JWT: jwtSvc})
	if err != nil {
		t.Fatalf("NewService 失败: %v", err)
	}

	// 1. 无 Laravel App 上下文时，sessionRepo 必须回退至服务级 MemoryStore 并稳定限流。
	bgCtx := context.Background()
	for i := 0; i < 5; i++ {
		if err := svc.sessionRepo.CheckRate(bgCtx, "198.51.100.10"); err != nil {
			t.Fatalf("第 %d 次检查不应限流: %v", i+1, err)
		}
		svc.sessionRepo.HitRate(bgCtx, "198.51.100.10")
	}
	if err := svc.sessionRepo.CheckRate(bgCtx, "198.51.100.10"); !errors.Is(err, errAuthRateLimited) {
		t.Fatalf("第 6 次检查期望 errAuthRateLimited，实际 %v", err)
	}
	svc.sessionRepo.ClearRate(bgCtx, "198.51.100.10")
	if err := svc.sessionRepo.CheckRate(bgCtx, "198.51.100.10"); err != nil {
		t.Fatalf("ClearRate 后应放行，实际 %v", err)
	}

	// 安全设置限流也使用 MemoryStore 回退。
	for i := 0; i < 5; i++ {
		if err := svc.sessionRepo.AttemptSettingsRate(bgCtx, 42); err != nil {
			t.Fatalf("安全设置第 %d 次不应限流: %v", i+1, err)
		}
	}
	if err := svc.sessionRepo.AttemptSettingsRate(bgCtx, 42); !errors.Is(err, errSettingsRate) {
		t.Fatalf("安全设置第 6 次期望 errSettingsRate，实际 %v", err)
	}

	// 2. 通过无 Redis 的 Laravel App 测试 /auth/login 的 429/4291 + Retry-After: 60 契约。
	app, err := laravel.New(laravel.Options{
		Env:    testEnv(),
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

	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/auth/login", bytes.NewBufferString(`{}`))
		req.RemoteAddr = "198.51.100.88:5000"
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("前 5 次无效登录期望 400，实际 %d body=%s", rec.Code, rec.Body.String())
		}
	}

	req6 := httptest.NewRequest(http.MethodPost, "/api/v1/admin/auth/login", bytes.NewBufferString(`{}`))
	req6.RemoteAddr = "198.51.100.88:5000"
	rec6 := httptest.NewRecorder()
	app.ServeHTTP(rec6, req6)
	if rec6.Code != http.StatusTooManyRequests {
		t.Fatalf("第 6 次登录期望 429，实际 %d body=%s", rec6.Code, rec6.Body.String())
	}
	if rec6.Header().Get("Retry-After") != "60" {
		t.Fatalf("期望 Retry-After=60，实际 %q", rec6.Header().Get("Retry-After"))
	}
	env6 := decodeEnvelope(t, rec6)
	if env6.Code != 4291 || env6.Message != "登录过于频繁，请稍后重试" {
		t.Fatalf("429 信封不符合契约: %+v", env6)
	}
}

func TestClientIPAndStrictValidationAndMiddleware(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	for _, ddl := range []string{
		`CREATE TABLE admin_user (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			username TEXT NOT NULL,
			display_name TEXT NULL,
			password_hash TEXT NOT NULL,
			role_id INTEGER NOT NULL,
			status TEXT NOT NULL DEFAULT 'active',
			mfa_enabled INTEGER NOT NULL DEFAULT 0,
			auth_version INTEGER NOT NULL DEFAULT 1,
			deleted_at TEXT NULL
		)`,
		`CREATE TABLE role (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			code TEXT NOT NULL,
			active_code TEXT NULL,
			name TEXT NOT NULL,
			description TEXT NULL,
			is_builtin INTEGER NOT NULL DEFAULT 1,
			deleted_at TEXT NULL
		)`,
		`CREATE TABLE role_assignments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			role TEXT NOT NULL,
			scopeable_type TEXT NULL,
			scopeable_id INTEGER NULL
		)`,
		`CREATE TABLE admin_data_scope (admin_user_id INTEGER NOT NULL, scope_type TEXT NOT NULL, scope_id INTEGER NOT NULL)`,
		`CREATE TABLE charge_bill (id INTEGER PRIMARY KEY, bill_no TEXT, charge_order_id INTEGER, user_id INTEGER,
			payment_order_id INTEGER, total_cents INTEGER, prepaid_cents INTEGER, refund_cents INTEGER, shortfall_cents INTEGER, issued_at DATETIME)`,
		`CREATE TABLE charge_order (id INTEGER PRIMARY KEY, user_id INTEGER, device_id TEXT, order_no TEXT, discount_cents INTEGER)`,
		`CREATE TABLE charge_payment_intent (charge_order_id INTEGER, user_id INTEGER, device_id TEXT, station_id INTEGER)`,
		`CREATE TABLE payment_order (id INTEGER PRIMARY KEY, user_id INTEGER, biz_id INTEGER, biz_type TEXT, deleted_at DATETIME, refunded_cents INTEGER)`,
		`CREATE TABLE announcement (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			title TEXT NOT NULL,
			content TEXT NOT NULL,
			scope TEXT NOT NULL,
			target_ids TEXT NULL,
			start_at DATETIME NOT NULL,
			end_at DATETIME NULL,
			status TEXT NOT NULL,
			created_by INTEGER NOT NULL,
			deleted_at DATETIME NULL
		)`,
		`CREATE TABLE audit_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			actor_id INTEGER NOT NULL,
			actor_name TEXT NOT NULL,
			module TEXT NOT NULL,
			action TEXT NOT NULL,
			target_type TEXT NOT NULL,
			target_id TEXT NOT NULL,
			request_id TEXT NOT NULL,
			before_json TEXT NULL,
			after_json TEXT NULL,
			client_ip TEXT NOT NULL
		)`,
		`INSERT INTO role (id, code, active_code, name, is_builtin) VALUES (1, 'customer_admin', 'customer_admin', '主管理员', 1), (4, 'customer_finance', 'customer_finance', '财务', 1)`,
		`INSERT INTO admin_user (id, username, display_name, password_hash, role_id, status, auth_version) VALUES (7, 'admin', '主管理员', 'h', 1, 'active', 1), (8, 'fin', '财务', 'h', 4, 'active', 1)`,
		`INSERT INTO role_assignments (user_id, role) VALUES (7, 'customer_admin'), (8, 'customer_finance')`,
	} {
		if _, err := sqlDB.Exec(ddl); err != nil {
			t.Fatalf("建表失败: %v", err)
		}
	}

	laraDB, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatalf("WrapLaravelDB 失败: %v", err)
	}
	jwtSvc, err := token.New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("JWT 初始化失败: %v", err)
	}
	svc, err := NewService(Dependencies{DB: sqlDB, JWT: jwtSvc})
	if err != nil {
		t.Fatalf("NewService 失败: %v", err)
	}

	var capturedIP string
	// 构造受控认证测试路由器：模拟通过 AdminAuthMiddleware 注入的身份与权限中间件。
	app, err := laravel.New(laravel.Options{
		Env:      testEnv(),
		DB:       laraDB,
		Packages: []laravel.Package{grant.New(grant.Config{Roles: rbac.All()})},
		Errors:   httpx.LaravelErrorHandler(),
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				RegisterRoutes(route, svc)
				route.Get("/_test/ip", func(r *web.Request) *web.Response {
					capturedIP = svc.clientIP(r)
					return httpx.OK(r, map[string]string{"ip": capturedIP})
				})
				// 模拟已认证用户的路由组以验证 RequirePerm 与 db.Transaction 写库。
				injectActor := func(actorID uint64) web.MiddlewareFunc {
					return func(r *web.Request, next web.Next) *web.Response {
						prof, err := identity.LoadAdminProfile(r.Context(), sqlDB, actorID)
						if err != nil {
							return respondAuthFailure(r, err)
						}
						ctx := context.WithValue(r.Context(), adminAuthContextKey{}, adminAuthEntity{
							profile: prof,
							sid:     "sid-test",
						})
						return next(r.WithContext(ctx))
					}
				}
				route.Middleware(injectActor(8), RequirePerm{Service: svc, Perm: rbac.PermAnnouncementCreate}).
					Post("/_test/finance-announcement", svc.handleAnnouncementCreate)
				route.Middleware(injectActor(7), RequirePerm{Service: svc, Perm: rbac.PermAnnouncementCreate}).
					Post("/_test/admin-announcement", svc.handleAnnouncementCreate)
				route.Middleware(injectActor(7), RequirePerm{Service: svc, Perm: rbac.PermAnnouncementCreate}).
					Put("/_test/admin-announcement/{id}", svc.handleAnnouncementUpdate)
				route.Middleware(injectActor(7), RequirePerm{Service: svc, Perm: rbac.PermAnnouncementCreate}).
					Post("/_test/admin-announcement/{id}/withdraw", svc.handleAnnouncementWithdraw)
				route.Middleware(injectActor(8), RequirePerm{Service: svc, Perm: rbac.PermFinanceRead}).
					Get("/_test/bills", svc.handleBillsList)
			},
		},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Proxies = []string{"127.0.0.1"}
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

	// 1. 验证 r.IP() 与 m.Proxies 联动。
	reqTrusted := httptest.NewRequest(http.MethodGet, "/_test/ip", nil)
	reqTrusted.RemoteAddr = "127.0.0.1:4000"
	reqTrusted.Header.Set("X-Forwarded-For", "203.0.113.9")
	recTrusted := httptest.NewRecorder()
	app.ServeHTTP(recTrusted, reqTrusted)
	if recTrusted.Code != http.StatusOK || capturedIP != "203.0.113.9" {
		t.Fatalf("受信任代理应解析 XFF，实际 status=%d ip=%q", recTrusted.Code, capturedIP)
	}

	reqUntrusted := httptest.NewRequest(http.MethodGet, "/_test/ip", nil)
	reqUntrusted.RemoteAddr = "198.51.100.77:4000"
	reqUntrusted.Header.Set("X-Forwarded-For", "203.0.113.9")
	recUntrusted := httptest.NewRecorder()
	app.ServeHTTP(recUntrusted, reqUntrusted)
	if recUntrusted.Code != http.StatusOK || capturedIP != "198.51.100.77" {
		t.Fatalf("非受信任代理应忽略 XFF，实际 status=%d ip=%q", recUntrusted.Code, capturedIP)
	}

	// 2. 验证 ValidateStrict 拒绝未知字段与多 JSON 对象。
	reqUnknown := httptest.NewRequest(http.MethodPost, "/api/v1/admin/auth/login", bytes.NewBufferString(`{"username":"a","password":"b","extra":1}`))
	reqUnknown.RemoteAddr = "198.51.100.78:4000"
	recUnknown := httptest.NewRecorder()
	app.ServeHTTP(recUnknown, reqUnknown)
	envUnknown := decodeEnvelope(t, recUnknown)
	if recUnknown.Code != http.StatusBadRequest || envUnknown.Code != 1005 {
		t.Fatalf("未知字段期望 400/1005，实际 %d env=%+v", recUnknown.Code, envUnknown)
	}

	reqMulti := httptest.NewRequest(http.MethodPost, "/api/v1/admin/auth/login", bytes.NewBufferString(`{"username":"a","password":"b"}{"username":"c"}`))
	reqMulti.RemoteAddr = "198.51.100.79:4000"
	recMulti := httptest.NewRecorder()
	app.ServeHTTP(recMulti, reqMulti)
	envMulti := decodeEnvelope(t, recMulti)
	if recMulti.Code != http.StatusBadRequest || envMulti.Code != 1005 || !strings.Contains(envMulti.Message, "一个 JSON 对象") {
		t.Fatalf("多 JSON 对象期望 400/1005，实际 %d env=%+v", recMulti.Code, envMulti)
	}

	// 3. 验证 RequirePerm 中间件拦截无权限角色（财务无 announcement.create -> 403/1003）。
	reqDenied := httptest.NewRequest(http.MethodPost, "/_test/finance-announcement", bytes.NewBufferString(`{"title":"t","content":"c","scope":"global"}`))
	recDenied := httptest.NewRecorder()
	app.ServeHTTP(recDenied, reqDenied)
	envDenied := decodeEnvelope(t, recDenied)
	if recDenied.Code != http.StatusForbidden || envDenied.Code != 1003 {
		t.Fatalf("财务越权期望 403/1003，实际 %d env=%+v", recDenied.Code, envDenied)
	}

	// 4. 验证主管理员经 db.Transaction + *Ctx 助手提交公告与审计写入。
	reqOK := httptest.NewRequest(http.MethodPost, "/_test/admin-announcement", bytes.NewBufferString(`{"title":"系统维护","content":"凌晨停机","scope":"global","start_at":"2026-10-01T00:00:00Z"}`))
	reqOK.RemoteAddr = "127.0.0.1:4000"
	reqOK.Header.Set("X-Forwarded-For", "203.0.113.55")
	recOK := httptest.NewRecorder()
	app.ServeHTTP(recOK, reqOK)
	envOK := decodeEnvelope(t, recOK)
	if recOK.Code != http.StatusOK || envOK.Code != 0 {
		t.Fatalf("主管理员发布公告期望 200/0，实际 %d env=%+v body=%s", recOK.Code, envOK, recOK.Body.String())
	}

	var annCount, auditCount int
	var auditIP string
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM announcement WHERE title = '系统维护'`).Scan(&annCount); err != nil || annCount != 1 {
		t.Fatalf("公告未写入: count=%d err=%v", annCount, err)
	}
	if err := sqlDB.QueryRow(`SELECT COUNT(*), MAX(client_ip) FROM audit_log WHERE module = 'announcement' AND action = 'create'`).Scan(&auditCount, &auditIP); err != nil || auditCount != 1 || auditIP != "203.0.113.55" {
		t.Fatalf("审计记录异常: count=%d ip=%q err=%v", auditCount, auditIP, err)
	}
	if _, err := sqlDB.Exec("UPDATE announcement SET created_by=8 WHERE id=1"); err != nil {
		t.Fatal(err)
	}

	for _, step := range []struct {
		method, path, body string
	}{
		{http.MethodPut, "/_test/admin-announcement/1", `{"title":"维护时间调整","content":"延后两小时","scope":"global","start_at":"2026-10-01T02:00:00Z"}`},
		{http.MethodPost, "/_test/admin-announcement/1/withdraw", ""},
	} {
		reply := httptest.NewRecorder()
		app.ServeHTTP(reply, httptest.NewRequest(step.method, step.path, strings.NewReader(step.body)))
		if reply.Code != http.StatusOK {
			t.Fatalf("公告操作应成功: %s %s 响应 %d %s", step.method, step.path, reply.Code, reply.Body)
		}
	}
	var title, status string
	if err := sqlDB.QueryRow("SELECT title,status FROM announcement WHERE id=1").Scan(&title, &status); err != nil ||
		title != "维护时间调整" || status != "expired" {
		t.Fatalf("公告更新后应下线，实际 %q %q 错误 %v", title, status, err)
	}
	if err := sqlDB.QueryRow("SELECT COUNT(*) FROM audit_log WHERE module='announcement' AND action IN ('update','withdraw')").
		Scan(&auditCount); err != nil || auditCount != 2 {
		t.Fatalf("编辑和下线均应留审计，实际 %d 错误 %v", auditCount, err)
	}
	for _, action := range []string{"update", "withdraw"} {
		var creator, auditActor int
		if err := sqlDB.QueryRow("SELECT json_extract(after_json,'$.created_by'),actor_id FROM audit_log WHERE module='announcement' AND action=?", action).
			Scan(&creator, &auditActor); err != nil || creator != 8 || auditActor != 7 {
			t.Fatalf("%s 应保留创建人 8 和实际操作者 7，得到 %d %d，错误 %v", action, creator, auditActor, err)
		}
	}
	query := url.Values{"number": {"B-40"}, "station_id": {"40"},
		"issued_from": {"2026-12-29T00:00:00+08:00"}, "issued_to": {"2027-01-01T00:00:00+08:00"}}
	bills := httptest.NewRecorder()
	app.ServeHTTP(bills, httptest.NewRequest(http.MethodGet, "/_test/bills?"+query.Encode(), nil))
	if bills.Code != http.StatusOK {
		t.Fatalf("账单查询失败: %d %s", bills.Code, bills.Body)
	}
	var number, from, to string
	var site uint64
	if err := sqlDB.QueryRow(`SELECT json_extract(after_json,'$.number'),json_extract(after_json,'$.issued_from'),
		json_extract(after_json,'$.issued_to'),json_extract(after_json,'$.station_id')
		FROM audit_log WHERE module='billing' AND action='list_bills' AND actor_id=8`).Scan(&number, &from, &to, &site); err != nil ||
		number != query.Get("number") || from != query.Get("issued_from") || to != query.Get("issued_to") || site != 40 {
		t.Fatalf("账单审计应保留单号、站点和签发时间范围，实际 %s %d %s %s，错误 %v", number, site, from, to, err)
	}

}

func TestPreservedErrorContracts(t *testing.T) {
	app, err := laravel.New(laravel.Options{
		Env:    testEnv(),
		Errors: httpx.LaravelErrorHandler(),
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				route.Get("/locked", func(r *web.Request) *web.Response {
					return respondAuthFailure(r, identity.ErrLocked)
				})
				route.Get("/mfa-proof", func(r *web.Request) *web.Response {
					return respondMFASettingsFailure(r, identity.ErrSettingsProof)
				})
				route.Get("/import-pricing", func(r *web.Request) *web.Response {
					return respondImportError(r, &device.ImportError{Kind: device.ImportPricingConflict, Message: "计费规则不兼容"})
				})
				route.Get("/export-expired", func(r *web.Request) *web.Response {
					return respondExportError(r, export.ErrExpired)
				})
				route.Get("/vendor-remote", func(r *web.Request) *web.Response {
					return (&gatewayRemoteError{status: http.StatusConflict, code: 3001, message: "厂商编码冲突"}).respond(r)
				})
			},
		},
	})
	if err != nil {
		t.Fatalf("创建 Laravel App 失败: %v", err)
	}
	defer func() { _ = app.Close() }()

	cases := []struct {
		path       string
		wantStatus int
		wantCode   uint16
	}{
		{"/locked", http.StatusLocked, 2006},
		{"/mfa-proof", http.StatusBadRequest, 1002},
		{"/import-pricing", http.StatusConflict, 1009},
		{"/export-expired", http.StatusGone, 1007},
		{"/vendor-remote", http.StatusConflict, 3001},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		env := decodeEnvelope(t, rec)
		if rec.Code != tc.wantStatus || env.Code != tc.wantCode {
			t.Fatalf("%s 期望 %d/%d，实际 %d/%d body=%s", tc.path, tc.wantStatus, tc.wantCode, rec.Code, env.Code, rec.Body.String())
		}
	}
}
