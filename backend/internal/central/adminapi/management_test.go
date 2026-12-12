package adminapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/routing"
	_ "modernc.org/sqlite"

	grant "github.com/shipfastlabs/grant/src/go"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/session"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

func TestChangePasswordFailureDetailDistinguishes400From401(t *testing.T) {
	d := changePasswordFailureDetail(identity.ErrSettingsProof)
	if d == nil || d.status != http.StatusBadRequest || d.code != 1002 {
		t.Fatalf("旧密码错误期望 400/1002，实际 %+v", d)
	}
	if d := changePasswordFailureDetail(identity.ErrCredentials); d != nil {
		t.Fatalf("凭据失效不应命中旧密码专用错误映射: %+v", d)
	}
}

func TestReadOnlyRolesAndGrantAuthorizationHTTP(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	for _, ddl := range []string{
		`CREATE TABLE role (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			code TEXT NOT NULL,
			name TEXT NOT NULL,
			description TEXT NULL,
			is_builtin INTEGER NOT NULL DEFAULT 1,
			deleted_at TEXT NULL
		)`,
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
		`CREATE TABLE role_assignments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			role TEXT NOT NULL,
			scopeable_type TEXT NULL,
			scopeable_id INTEGER NULL
		)`,
		`INSERT INTO role (id, code, name, is_builtin) VALUES
			(1, 'customer_admin', '客户管理员', 1),
			(2, 'customer_ops', '运营', 1),
			(3, 'customer_cs', '客服', 1),
			(4, 'customer_finance', '财务', 1)`,
		`INSERT INTO admin_user (id, username, display_name, password_hash, role_id, status, auth_version) VALUES
			(7, 'admin', '主管理员', 'unused-hash', 1, 'active', 1),
			(8, 'finance', '财务专员', 'unused-hash', 4, 'active', 1)`,
		`INSERT INTO role_assignments (user_id, role) VALUES (7, 'customer_admin'), (8, 'customer_finance')`,
	} {
		if _, err := sqlDB.Exec(ddl); err != nil {
			t.Fatalf("初始化夹具表失败 (%s): %v", ddl, err)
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
	svc, err := NewService(Dependencies{
		DB:  sqlDB,
		JWT: jwtSvc,
	})
	if err != nil {
		t.Fatalf("NewService 失败: %v", err)
	}

	// 验证管理员与财务账号的 Profile 装载及 grant Authorize 决策。
	env := config.NewEnv(map[string]string{
		"APP_ENV":     "testing",
		"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"LOG_CHANNEL": "stderr",
	})
	app, err := laravel.New(laravel.Options{
		Env:      env,
		DB:       laraDB,
		Packages: []laravel.Package{grant.New(grant.Config{Roles: rbac.All()})},
		Errors:   httpx.LaravelErrorHandler(),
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

	ctx := mysql.AttachContext(app.Context(context.Background()), laraDB)
	adminProf, err := identity.LoadAdminProfile(ctx, sqlDB, 7)
	if err != nil || adminProf.Role != "customer_admin" || !adminProf.Permits(string(rbac.PermAdminUserCreate)) {
		t.Fatalf("加载主管理员资料异常: prof=%+v err=%v", adminProf, err)
	}
	if err := identity.AuthorizePermission(ctx, adminProf, rbac.PermAdminUserRead); err != nil {
		t.Fatalf("期望主管理员通过 admin_user.read 授权: %v", err)
	}

	finProf, err := identity.LoadAdminProfile(ctx, sqlDB, 8)
	if err != nil || finProf.Role != "customer_finance" {
		t.Fatalf("加载财务资料异常: prof=%+v err=%v", finProf, err)
	}
	if err := identity.AuthorizePermission(ctx, finProf, rbac.PermAdminUserRead); err == nil {
		t.Fatal("财务角色不应拥有 admin_user.read")
	}

	// 验证动态角色写接口不可写：已注册路径 /roles 的 POST 返回 JSON 405；不存在的 /roles/{id} 返回 404（静态枚举角色模型）。
	reqPost := httptest.NewRequest(http.MethodPost, "/api/v1/admin/roles", nil)
	recPost := httptest.NewRecorder()
	app.ServeHTTP(recPost, reqPost)
	if recPost.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/v1/admin/roles 期望 405，实际 %d body=%s", recPost.Code, recPost.Body.String())
	}
	var envResp httpx.Envelope
	if err := json.Unmarshal(recPost.Body.Bytes(), &envResp); err != nil || envResp.Code != 1006 {
		t.Fatalf("405 JSON 信封不符: err=%v body=%s", err, recPost.Body.String())
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		req := httptest.NewRequest(method, "/api/v1/admin/roles/1", nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s /api/v1/admin/roles/1 期望 404，实际 %d", method, rec.Code)
		}
	}

	// 验证只读角色与权限目录长度（4 个内置角色、50 个现役权限）。
	staticRoles, err := svc.readStaticRoles(ctx)
	if err != nil || len(staticRoles) != 4 || staticRoles[0].UserCount != 1 || staticRoles[3].UserCount != 1 {
		t.Fatalf("readStaticRoles 异常: err=%v roles=%+v", err, staticRoles)
	}
	if got := len(rbac.PermissionCatalog()); got != 50 {
		t.Fatalf("PermissionCatalog 期望 50 项现役权限，实际 %d", got)
	}
	_ = session.TTL
}
