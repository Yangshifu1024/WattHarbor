package adminapi

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/routing"
	_ "modernc.org/sqlite"

	grant "github.com/shipfastlabs/grant/src/go"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/domain/refund"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

func TestBatch33RoutesMountedAndValidators(t *testing.T) {
	jwtSvc, err := token.New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("JWT 初始化失败: %v", err)
	}
	svc, err := NewService(Dependencies{JWT: jwtSvc})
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

	cases := []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/api/v1/admin/payment-orders", nil},
		{http.MethodGet, "/api/v1/admin/orders/1/refunds", nil},
		{http.MethodPost, "/api/v1/admin/orders/1/refunds", []byte(`{}`)},
		{http.MethodGet, "/api/v1/admin/billing/refunds", nil},
		{http.MethodPost, "/api/v1/admin/billing/refunds/RF202601010001/approve", []byte(`{}`)},
		{http.MethodPost, "/api/v1/admin/billing/refunds/RF202601010001/reject", []byte(`{}`)},
		{http.MethodPost, "/api/v1/admin/billing/refunds/RF202601010001/retry", []byte(`{}`)},
		{http.MethodGet, "/api/v1/admin/billing/wallet-risks", nil},
		{http.MethodPost, "/api/v1/admin/billing/wallet-risks/req-1/review", []byte(`{}`)},
		{http.MethodPost, "/api/v1/admin/billing/wallet-risks/req-1/release", []byte(`{}`)},
		{http.MethodGet, "/api/v1/admin/billing/invoices", nil},
		{http.MethodPost, "/api/v1/admin/billing/invoices/1/approve", []byte(`{}`)},
		{http.MethodPost, "/api/v1/admin/billing/invoices/1/reject", []byte(`{}`)},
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

	// 风控备注与退款原因校验。
	if validRiskComment("") || validRiskComment("  \n\t") || validRiskComment("ok\x00bad") || validRiskComment(strings.Repeat("a", 256)) {
		t.Fatalf("非法风控备注应被拒绝")
	}
	if !validRiskComment("已核对流水无异常") {
		t.Fatalf("合法风控备注应通过")
	}
	if refund.ValidReason("") || refund.ValidReason("   ") || refund.ValidReason(strings.Repeat("a", 256)) || !refund.ValidReason("用户申请原路退回") {
		t.Fatalf("退款原因校验行为不符合预期")
	}
}

func TestBatch33FinanceAndCSRBCARoles(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	for _, ddl := range []string{
		`CREATE TABLE role (id INTEGER PRIMARY KEY AUTOINCREMENT, code TEXT NOT NULL, name TEXT NOT NULL, description TEXT NULL, is_builtin INTEGER NOT NULL DEFAULT 1, deleted_at TEXT NULL)`,
		`CREATE TABLE admin_user (id INTEGER PRIMARY KEY AUTOINCREMENT, username TEXT NOT NULL, display_name TEXT NULL, password_hash TEXT NOT NULL, role_id INTEGER NOT NULL, status TEXT NOT NULL DEFAULT 'active', mfa_enabled INTEGER NOT NULL DEFAULT 0, auth_version INTEGER NOT NULL DEFAULT 1, deleted_at TEXT NULL)`,
		`CREATE TABLE role_assignments (id INTEGER PRIMARY KEY AUTOINCREMENT, user_id INTEGER NOT NULL, role TEXT NOT NULL, scopeable_type TEXT NULL, scopeable_id INTEGER NULL)`,
		`INSERT INTO role (id, code, name, is_builtin) VALUES
			(1, 'customer_admin', '管理员', 1),
			(2, 'customer_ops', '运营', 1),
			(3, 'customer_cs', '客服', 1),
			(4, 'customer_finance', '财务', 1)`,
		`INSERT INTO admin_user (id, username, display_name, password_hash, role_id, status, auth_version) VALUES
			(10, 'fin', '财务', 'x', 4, 'active', 1),
			(11, 'cs', '客服', 'x', 3, 'active', 1),
			(12, 'ops', '运营', 'x', 2, 'active', 1)`,
		`INSERT INTO role_assignments (user_id, role) VALUES (10, 'customer_finance'), (11, 'customer_cs'), (12, 'customer_ops')`,
	} {
		if _, err := sqlDB.Exec(ddl); err != nil {
			t.Fatalf("初始化夹具表失败: %v", err)
		}
	}

	laraDB, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatalf("WrapLaravelDB 失败: %v", err)
	}
	env := config.NewEnv(map[string]string{
		"APP_ENV":     "testing",
		"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"LOG_CHANNEL": "stderr",
	})
	app, err := laravel.New(laravel.Options{
		Env:      env,
		DB:       laraDB,
		Packages: []laravel.Package{grant.New(grant.Config{Roles: rbac.All()})},
	})
	if err != nil {
		t.Fatalf("创建 Laravel App 失败: %v", err)
	}
	defer func() { _ = app.Close() }()

	ctx := mysql.AttachContext(app.Context(context.Background()), laraDB)
	fin, err := identity.LoadAdminProfile(ctx, sqlDB, 10)
	if err != nil {
		t.Fatalf("加载财务资料失败: %v", err)
	}
	cs, err := identity.LoadAdminProfile(ctx, sqlDB, 11)
	if err != nil {
		t.Fatalf("加载客服资料失败: %v", err)
	}
	ops, err := identity.LoadAdminProfile(ctx, sqlDB, 12)
	if err != nil {
		t.Fatalf("加载运营资料失败: %v", err)
	}

	// 财务持有双签退款审核、风控审核、解冻与发票审核权限。
	for _, perm := range []rbac.Permission{
		rbac.PermOrderRefundReview,
		rbac.PermFinanceWalletRiskReview,
		rbac.PermFinanceWalletRiskRelease,
		rbac.PermInvoiceReview,
	} {
		if err := identity.AuthorizePermission(ctx, fin, perm); err != nil {
			t.Fatalf("财务应拥有权限 %s: %v", perm, err)
		}
	}
	// 客服仅不持有退款双签与发票审核（除显式授权限外，此处校验内置角色隔离）。
	if err := identity.AuthorizePermission(ctx, cs, rbac.PermOrderRefundReview); err == nil {
		t.Fatal("客服不应拥有 order.refund.review")
	}
	if err := identity.AuthorizePermission(ctx, ops, rbac.PermInvoiceReview); err == nil {
		t.Fatal("运营不应拥有 invoice.review")
	}
}
