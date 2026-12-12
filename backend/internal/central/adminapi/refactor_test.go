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
			locked_until DATETIME NULL,
			failed_login_count INTEGER NOT NULL DEFAULT 0,
			mfa_secret TEXT NULL,
			mfa_secret_version INTEGER NOT NULL DEFAULT 0,
			mfa_last_step INTEGER NULL,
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
		`CREATE TABLE coupon_activity_rule (
			id INTEGER PRIMARY KEY, name TEXT NOT NULL, trigger_type TEXT NOT NULL, coupon_id INTEGER NOT NULL,
			inviter_coupon_id INTEGER NULL, threshold_cents INTEGER NOT NULL, max_grants INTEGER NOT NULL,
			per_user_limit INTEGER NOT NULL, status TEXT NOT NULL, start_at DATETIME NOT NULL, end_at DATETIME NOT NULL,
			created_at DATETIME NOT NULL, deleted_at DATETIME NULL
		)`,
		`INSERT INTO coupon_activity_rule (
			id, name, trigger_type, coupon_id, threshold_cents, max_grants, per_user_limit, status, start_at, end_at, created_at
		) VALUES (1, '旧邀请活动', 'invite_reward', 99, 20, 7, 2, 'active',
			'2026-01-01 00:00:00', '2036-01-01 00:00:00', '2026-01-01 00:00:00')`,
		`CREATE TABLE charge_bill (id INTEGER PRIMARY KEY, bill_no TEXT, charge_order_id INTEGER, user_id INTEGER,
			payment_order_id INTEGER, electric_cents INTEGER NOT NULL DEFAULT 0, service_cents INTEGER NOT NULL DEFAULT 0,
			insurance_fee_cents INTEGER NOT NULL DEFAULT 0, total_cents INTEGER, prepaid_cents INTEGER, refund_cents INTEGER,
			shortfall_cents INTEGER, issued_at DATETIME)`,
		`CREATE TABLE charge_order (id INTEGER PRIMARY KEY, user_id INTEGER, device_id TEXT, order_no TEXT,
			discount_cents INTEGER, insurance_fee_cents INTEGER NOT NULL DEFAULT 0, insurance_payout_cents INTEGER NOT NULL DEFAULT 0)`,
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
			request_id TEXT NULL,
			before_json TEXT NULL,
			after_json TEXT NULL,
			client_ip TEXT NOT NULL
		)`,
		`CREATE TABLE admin_data_scope (admin_user_id INTEGER, scope_type TEXT, scope_id INTEGER)`,
		`CREATE TABLE station (id INTEGER PRIMARY KEY, name TEXT, address TEXT, longitude REAL, latitude REAL,
			status TEXT, contact_phone TEXT, deleted_at DATETIME)`,
		`CREATE TABLE device_meta (station_id INTEGER, vendor_id INTEGER, deleted_at DATETIME)`,
		`INSERT INTO station (id,name,longitude,latitude,status) VALUES (1,'可见',0,0,'active'), (2,'范围外',0,0,'active')`,
		`INSERT INTO device_meta (station_id,vendor_id) VALUES (1,101), (2,102)`,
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
	passwords := identity.NewPasswords()
	hash, err := passwords.Hash(context.Background(), "before-password-87")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.Exec("UPDATE admin_user SET password_hash=? WHERE id IN (7,8)", hash); err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(Dependencies{DB: sqlDB, JWT: jwtSvc, Passwords: passwords})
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
				route.Middleware(injectActor(7), RequirePerm{Service: svc, Perm: rbac.PermCouponActivityManage}).
					Post("/_test/admin-coupon-activity", svc.handleCouponActivityCreate)
				route.Middleware(injectActor(7), RequirePerm{Service: svc, Perm: rbac.PermCouponActivityManage}).
					Put("/_test/admin-coupon-activity/{id}", svc.handleCouponActivityUpdate)
				route.Middleware(injectActor(7)).Post("/_test/change-password", svc.handleChangePassword)
				route.Middleware(injectActor(8)).Post("/_test/finance-password", svc.handleChangePassword)
				route.Middleware(injectActor(7)).Post("/_test/mfa-rate", func(r *web.Request) *web.Response {
					if err := svc.sessionRepo.AttemptSettingsRate(r.Context(), 7); err != nil {
						return respondMFASettingsFailure(r, err)
					}
					return httpx.OK(r, nil)
				})
				route.Middleware(injectActor(7), RequirePerm{Service: svc, Perm: rbac.PermStationUpdate}).
					Put("/_test/stations/{id}", svc.handleStationUpdate)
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
	// 夹具刻意没有券模板表，且旧邀请规则缺少邀请人券。停用只允许改状态。
	for _, step := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodPost, "/_test/admin-coupon-activity", `{"trigger_type":"invite_reward","status":"disabled"}`, http.StatusBadRequest},
		{http.MethodPut, "/_test/admin-coupon-activity/1", `{"trigger_type":"invite_reward","status":"active"}`, http.StatusBadRequest},
		{http.MethodPut, "/_test/admin-coupon-activity/1", `{"trigger_type":"invite_reward","status":"disabled"}`, http.StatusOK},
		{http.MethodPut, "/_test/admin-coupon-activity/1", `{"trigger_type":"invite_reward","status":"active"}`, http.StatusBadRequest},
	} {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(step.method, step.path, strings.NewReader(step.body)))
		if rec.Code != step.want {
			t.Fatalf("邀请活动操作状态 %d，预期 %d，响应 %s", rec.Code, step.want, rec.Body)
		}
	}
	var name, activityStatus string
	var couponID, maxGrants int
	if err := sqlDB.QueryRow("SELECT name,coupon_id,max_grants,status FROM coupon_activity_rule WHERE id=1").
		Scan(&name, &couponID, &maxGrants, &activityStatus); err != nil ||
		name != "旧邀请活动" || couponID != 99 || maxGrants != 7 || activityStatus != "disabled" {
		t.Fatalf("停用应保留邀请配置，得到 %q %d %d %q，错误 %v", name, couponID, maxGrants, activityStatus, err)
	}
	if err := sqlDB.QueryRow("SELECT COUNT(*) FROM audit_log WHERE module='coupon_activity' AND action='update'").
		Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("成功停用应写一条审计，实际 %d，错误 %v", auditCount, err)
	}

	changePassword := func() *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/_test/change-password",
			strings.NewReader(`{"old_password":"wrong-password-87","new_password":"after-password-87"}`))
		app.ServeHTTP(response, request)
		return response
	}
	wrongPassword := changePassword()
	if wrongPassword.Code != http.StatusBadRequest || decodeEnvelope(t, wrongPassword).Code != 1002 {
		t.Fatalf("错误旧密码应返回 400/1002，实际 %d %s", wrongPassword.Code, wrongPassword.Body)
	}
	// 用同一缓存上下文填满限流窗口，避免密码哈希耗时影响限流断言。
	rateCtx := app.Context(context.Background())
	for range adminRateBurstLimit {
		err := svc.sessionRepo.attemptAccountRate(rateCtx, "admin:change-password:rate:7")
		if errors.Is(err, errSettingsRate) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	blocked := changePassword()
	if blocked.Code != http.StatusTooManyRequests || decodeEnvelope(t, blocked).Code != 4291 {
		t.Fatalf("达到改密限流后应返回 429/4291，实际 %d %s", blocked.Code, blocked.Body)
	}
	mfa := httptest.NewRecorder()
	app.ServeHTTP(mfa, httptest.NewRequest(http.MethodPost, "/_test/mfa-rate", nil))
	if mfa.Code != http.StatusOK {
		t.Fatalf("改密与 MFA 限流独立: %d %s", mfa.Code, mfa.Body)
	}
	response := httptest.NewRecorder()
	app.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/_test/finance-password",
		strings.NewReader(`{"old_password":"before-password-87","new_password":"after-password-87"}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("正确旧密码应成功修改: %d %s", response.Code, response.Body)
	}
	for _, expected := range []struct {
		action string
		actor  uint64
		count  int
	}{{"change_password_failed", 7, 1}, {"change_password_rate_limited", 7, 1}, {"change_password", 8, 1}} {
		if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE module='auth' AND action=? AND actor_id=?`, expected.action, expected.actor).
			Scan(&auditCount); err != nil || auditCount != expected.count {
			t.Fatalf("%s 应留下 %d 条审计，实际 %d %v", expected.action, expected.count, auditCount, err)
		}
	}

	if _, err := sqlDB.Exec("INSERT INTO admin_data_scope VALUES (7,'vendor',101)"); err != nil {
		t.Fatal(err)
	}
	var notFound string
	for _, test := range []struct {
		path   string
		status int
		code   uint16
	}{{"/_test/stations/1", http.StatusForbidden, 1003}, {"/_test/stations/2", http.StatusNotFound, 1004}, {"/_test/stations/3", http.StatusNotFound, 1004}} {
		reply := httptest.NewRecorder()
		body := `{"name":"不应改写","longitude":0,"latitude":0,"status":"active"}`
		app.ServeHTTP(reply, httptest.NewRequest(http.MethodPut, test.path, strings.NewReader(body)))
		envelope := decodeEnvelope(t, reply)
		if reply.Code != test.status || envelope.Code != test.code {
			t.Fatalf("%s 响应 %d/%d，期望 %d/%d", test.path, reply.Code, envelope.Code, test.status, test.code)
		}
		if test.status == http.StatusNotFound {
			if notFound != "" && notFound != envelope.Message {
				t.Fatal("范围外与不存在的站点必须返回同一文案")
			}
			notFound = envelope.Message
		}
	}

	if _, err := sqlDB.Exec("DELETE FROM admin_data_scope WHERE admin_user_id=7"); err != nil {
		t.Fatal(err)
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
