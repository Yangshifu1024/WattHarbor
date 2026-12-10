package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"go.laravel.com/db"
	"go.laravel.com/web"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/platform/mysql"
)

func TestManagedMFAReplacementIntegration(t *testing.T) {
	mysqlURL, redisURL := os.Getenv("TEST_MYSQL_URL"), os.Getenv("TEST_REDIS_URL")
	if mysqlURL == "" || redisURL == "" {
		t.Skip("缺少测试 MySQL 或 Redis 连接，跳过管理员 MFA 真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sqlDB, err := mysql.Connect(ctx, mysqlURL, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlDB.Close() }()
	conn, err := mysql.WrapLaravelDB(sqlDB, db.MySQL)
	if err != nil {
		t.Fatal(err)
	}
	opts, err := goredis.ParseURL(redisURL)
	if err != nil {
		t.Fatal(err)
	}
	cache := goredis.NewClient(opts)
	defer func() { _ = cache.Close() }()
	svc, err := NewService(Dependencies{DB: sqlDB, Cache: cache})
	if err != nil {
		t.Fatal(err)
	}
	ctx = mysql.AttachContext(ctx, conn)
	prefix := uuid.NewString()
	rollback := errors.New("回滚管理员测试夹具")
	err = db.Transaction(ctx, func(ctx context.Context) error {
		oldSecret, err := identity.NewTOTPSecret()
		if err != nil {
			t.Fatal(err)
		}
		newAdmin := func(suffix string, role rbac.Role, secret string) *identity.AdminProfile {
			t.Helper()
			roleID, err := db.Table("role").WhereEq("active_code", string(role)).Value[uint64](ctx, "id")
			if err != nil {
				t.Fatal(err)
			}
			username := prefix + suffix
			values := db.Values{"username": username, "role_id": roleID, "password_hash": "本地测试占位符"}
			if secret != "" {
				values["mfa_enabled"] = true
				values["mfa_secret"] = secret
			}
			id, err := db.Table("admin_user").InsertGetID(ctx, values)
			if err != nil {
				t.Fatal(err)
			}
			return &identity.AdminProfile{ID: uint64(id), Role: string(role), RoleID: roleID, Username: username, Permissions: rbac.PermissionCodes(role)}
		}
		operator := newAdmin("-operator", rbac.CustomerAdmin, "")
		target := newAdmin("-target", rbac.CustomerAdmin, oldSecret)
		limited := newAdmin("-limited", rbac.CustomerOps, "")
		key := "admin:mfa-managed:pending:" + strconv.FormatUint(target.ID, 10)
		defer func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanCancel()
			if err := cache.Del(cleanCtx, key).Err(); err != nil {
				t.Errorf("清理 MFA 测试夹具失败: %v", err)
			}
		}()
		request := func(actor *identity.AdminProfile, payload string) *web.Request {
			authCtx := context.WithValue(ctx, adminAuthContextKey{}, adminAuthEntity{profile: actor})
			req := httptest.NewRequestWithContext(authCtx, http.MethodPost, "/accounts", strings.NewReader(payload))
			req.SetPathValue("id", strconv.FormatUint(target.ID, 10))
			return web.NewRequest(req)
		}
		for _, action := range []struct {
			handler func(*web.Request) *web.Response
			payload string
		}{
			{svc.handleAdminUserResetPassword, `{"new_password":"local-test-password"}`},
			{svc.handleAdminUserMFA, `{"action":"disable"}`},
			{svc.handleAdminUserDelete, ""},
		} {
			if status := action.handler(request(limited, action.payload)).Status; status != http.StatusForbidden {
				t.Fatalf("低权限账号修改客户管理员应返回 403，实际 %d", status)
			}
		}

		start := svc.handleAdminUserMFA(request(operator, `{"action":"enrol"}`))
		var result struct {
			Data struct {
				Secret  string  `json:"secret"`
				Code    *string `json:"code"`
				Enabled bool    `json:"enabled"`
			} `json:"data"`
		}
		if err := json.Unmarshal(start.Body, &result); start.Status != http.StatusOK || err != nil ||
			result.Data.Secret == "" || result.Data.Secret == oldSecret || result.Data.Code != nil || !result.Data.Enabled {
			t.Fatalf("登记新密钥应保留启用状态，并省略实时验证码，status=%d err=%v", start.Status, err)
		}
		live, err := identity.LockAdminAccountCtx(ctx, target.ID)
		if err != nil || !live.MFAEnabled || live.MFASecret == nil || *live.MFASecret != oldSecret || live.AuthVersion != target.AuthVersion {
			t.Fatal("确认前原验证器与认证版本必须保持有效")
		}

		confirm := func(secret string) int {
			t.Helper()
			code, ok := identity.TOTPCode(secret, time.Now().UTC())
			if !ok {
				t.Fatal("生成本地测试验证码失败")
			}
			payload, err := json.Marshal(map[string]string{"action": "confirm", "secret": secret, "code": code})
			if err != nil {
				t.Fatal(err)
			}
			return svc.handleAdminUserMFA(request(operator, string(payload))).Status
		}
		if got := confirm(oldSecret); got != http.StatusBadRequest {
			t.Fatalf("确认必须使用新登记的验证器，实际状态 %d", got)
		}
		if got := confirm(result.Data.Secret); got != http.StatusOK {
			t.Fatalf("新验证器确认失败，实际状态 %d", got)
		}
		live, err = identity.LockAdminAccountCtx(ctx, target.ID)
		if err != nil || !live.MFAEnabled || live.MFASecret == nil || *live.MFASecret != result.Data.Secret ||
			live.AuthVersion != target.AuthVersion+1 || live.MFALastStep == nil {
			t.Fatal("确认须同时替换密钥、撤销旧会话并记住已使用的时间步")
		}
		if got := confirm(result.Data.Secret); got != http.StatusBadRequest {
			t.Fatalf("重复确认已消耗的登记应被拒绝，实际状态 %d", got)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("管理员测试事务异常: %v", err)
	}
	count, err := db.Table("admin_user").WhereEq("username", prefix+"-target").Count(ctx)
	if err != nil || count != 0 {
		t.Fatalf("管理员测试夹具未回滚: count=%d err=%v", count, err)
	}
}
