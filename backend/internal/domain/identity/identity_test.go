package identity

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	grant "github.com/shipfastlabs/grant/src/go"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	_ "modernc.org/sqlite"

	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

func TestTOTPMatchesRFC6238VectorAndSkewWindow(t *testing.T) {
	// RFC 6238 SHA1 测试密钥 "12345678901234567890" 的 Base32 编码，t = 59 时应为 287082。
	const rfcSecret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	at59 := time.Unix(59, 0).UTC()
	code, ok := TOTPCode(rfcSecret, at59)
	if !ok || code != "287082" {
		t.Fatalf("RFC 6238 t=59 期望 287082，实际 %q ok=%v", code, ok)
	}
	step, ok := TOTPStep(rfcSecret, "287082", at59)
	if !ok || step != 1 {
		t.Fatalf("TOTPStep(t=59) 期望 step=1，实际 %d ok=%v", step, ok)
	}

	at89 := time.Unix(89, 0).UTC()
	step, ok = TOTPStep(rfcSecret, "287082", at89)
	if !ok || step != 1 {
		t.Fatalf("TOTPStep 漂移窗口期望 step=1，实际 %d ok=%v", step, ok)
	}
	if _, ok := TOTPStep(rfcSecret, "000000", at59); ok {
		t.Fatal("错误验证码不应通过")
	}

	gen, err := NewTOTPSecret()
	if err != nil || len(gen) != 32 {
		t.Fatalf("NewTOTPSecret 异常: err=%v len=%d", err, len(gen))
	}
	genCode, ok := TOTPCode(gen, at59)
	if !ok {
		t.Fatal("生成验证码失败")
	}
	if s, ok := TOTPStep(gen, genCode, at59); !ok || s != 1 {
		t.Fatalf("自生成密钥校验失败: s=%d ok=%v", s, ok)
	}
}

func TestOnlyTrustedProxyAddressesAffectClientIP(t *testing.T) {
	trusted, err := ParseTrustedNets([]string{"127.0.0.0/8"})
	if err != nil {
		t.Fatalf("ParseTrustedNets 失败: %v", err)
	}
	xff := "192.0.2.2, 198.51.100.9, 127.0.0.3"
	if got := ClientIP("127.0.0.1:48100", xff, "", nil); got.String() != "127.0.0.1" {
		t.Fatalf("无受信代理时应返回直连 IP，实际 %s", got)
	}
	if got := ClientIP("127.0.0.1:48100", xff, "", trusted); got.String() != "198.51.100.9" {
		t.Fatalf("期望提取 198.51.100.9，实际 %s", got)
	}
	if got := ClientIP("127.0.0.1:48100", "invalid", "203.0.113.7", trusted); got.String() != "203.0.113.7" {
		t.Fatalf("XFF 非法时应回退到 X-Real-IP 203.0.113.7，实际 %s", got)
	}
}

func openIdentityTestDB(t *testing.T, withApp bool) (context.Context, *sql.DB) {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	ddls := []string{
		`CREATE TABLE role (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			code TEXT NOT NULL,
			name TEXT NOT NULL,
			active_code TEXT NULL,
			deleted_at TEXT NULL
		)`,
		`CREATE TABLE admin_user (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			username TEXT NOT NULL,
			display_name TEXT NULL,
			password_hash TEXT NOT NULL,
			phone TEXT NULL,
			email TEXT NULL,
			role_id INTEGER NULL,
			mfa_secret TEXT NULL,
			mfa_enabled INTEGER NOT NULL DEFAULT 0,
			mfa_secret_version INTEGER NOT NULL DEFAULT 0,
			mfa_last_step INTEGER NULL,
			status TEXT NOT NULL DEFAULT 'active',
			last_login_at TEXT NULL,
			failed_login_count INTEGER NOT NULL DEFAULT 0,
			locked_until TEXT NULL,
			deleted_at TEXT NULL,
			deleted_by INTEGER NULL,
			auth_version INTEGER NOT NULL DEFAULT 1
		)`,
		`CREATE TABLE role_assignments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			role TEXT NOT NULL,
			scopeable_type TEXT NULL,
			scopeable_id INTEGER NULL
		)`,
		`CREATE TABLE audit_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			actor_id INTEGER NOT NULL,
			actor_name TEXT NULL,
			module TEXT NOT NULL,
			action TEXT NOT NULL,
			target_type TEXT NULL,
			target_id TEXT NULL,
			request_id TEXT NULL,
			before_json TEXT NULL,
			after_json TEXT NULL,
			client_ip TEXT NULL
		)`,
		`INSERT INTO role (id, code, name, active_code) VALUES
			(1, 'customer_admin', '客户管理员', 'customer_admin'),
			(2, 'customer_ops', '运营', 'customer_ops'),
			(4, 'customer_finance', '财务', 'customer_finance')`,
	}
	for _, ddl := range ddls {
		if _, err := sqlDB.Exec(ddl); err != nil {
			t.Fatalf("建表失败: %v", err)
		}
	}

	laraDB, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatalf("WrapLaravelDB 失败: %v", err)
	}
	if !withApp {
		return mysql.AttachContext(context.Background(), laraDB), sqlDB
	}
	app, err := laravel.New(laravel.Options{
		Env: config.NewEnv(map[string]string{
			"APP_ENV":     "testing",
			"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			"LOG_CHANNEL": "stderr",
		}),
		DB:       laraDB,
		Packages: []laravel.Package{grant.New(grant.Config{Roles: rbac.All()})},
	})
	if err != nil {
		t.Fatalf("创建 Laravel App 失败: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	return mysql.AttachContext(app.Context(context.Background()), laraDB), sqlDB
}

func TestAdminTargetPermissionCoversCurrentRole(t *testing.T) {
	ctx, _ := openIdentityTestDB(t, true)
	adminID, opsID := uint64(1), uint64(2)
	actor := &AdminProfile{
		Role: string(rbac.CustomerOps), Permissions: []string{string(rbac.PermAdminUserUpdate), string(rbac.PermAdminUserResetPassword)},
	}
	for _, target := range []*uint64{nil, &adminID, &opsID} {
		if err := authorizeAdminTargetCtx(ctx, actor, &AdminSnapshotEntity{RoleID: target}); !errors.Is(err, ErrAdminTargetExceeds) {
			t.Fatalf("目标权限超出操作者时应拒绝管理: %v", err)
		}
	}
	actor.Permissions = rbac.PermissionCodes(rbac.CustomerOps)
	if err := authorizeAdminTargetCtx(ctx, actor, &AdminSnapshotEntity{RoleID: &opsID}); err != nil {
		t.Fatalf("权限覆盖目标角色的管理应通过: %v", err)
	}
}

func TestIdentityBootstrapLoginLockoutMFAAndAccounts(t *testing.T) {
	ctx, sqlDB := openIdentityTestDB(t, true)
	pw := NewPasswords()

	if err := BootstrapAdmin(ctx, sqlDB, pw, "rootadmin", "SecretPass123!"); err != nil {
		t.Fatalf("BootstrapAdmin 失败: %v", err)
	}

	// 错误密码连续 5 次应触发锁定并持久化。
	for i := 1; i <= 4; i++ {
		if _, err := LoginAdmin(ctx, sqlDB, pw, "rootadmin", "WrongPass123!", "127.0.0.1"); !errors.Is(err, ErrCredentials) {
			t.Fatalf("第 %d 次错误登录期望 ErrCredentials，实际 %v", i, err)
		}
	}
	if _, err := LoginAdmin(ctx, sqlDB, pw, "rootadmin", "WrongPass123!", "127.0.0.1"); !errors.Is(err, ErrLocked) {
		t.Fatalf("第 5 次错误登录期望 ErrLocked，实际 %v", err)
	}
	if _, err := LoginAdmin(ctx, sqlDB, pw, "rootadmin", "SecretPass123!", "127.0.0.1"); !errors.Is(err, ErrLocked) {
		t.Fatalf("锁定期内正确密码应返回 ErrLocked，实际 %v", err)
	}

	// 解锁并校验 LoadAdminProfile / AuthorizePermission（不依赖 recover）。
	if _, err := sqlDB.Exec(`UPDATE admin_user SET status = 'active', locked_until = NULL, failed_login_count = 0 WHERE username = 'rootadmin'`); err != nil {
		t.Fatal(err)
	}
	loginRes, err := LoginAdmin(ctx, sqlDB, pw, "rootadmin", "SecretPass123!", "127.0.0.1")
	if err != nil || loginRes.MFARequired {
		t.Fatalf("正常登录失败: res=%+v err=%v", loginRes, err)
	}

	prof, err := LoadAdminProfile(ctx, sqlDB, uint64(loginRes.Identity.UID))
	if err != nil || prof.Role != "customer_admin" {
		t.Fatalf("LoadAdminProfile 异常: prof=%+v err=%v", prof, err)
	}
	if err := AuthorizePermission(ctx, prof, rbac.PermAdminUserCreate); err != nil {
		t.Fatalf("AuthorizePermission 异常: %v", err)
	}

	// 验证独立上下文（无 DB / 无 grant）下 AuthorizePermission 回退逻辑不 panic。
	if err := AuthorizePermission(context.Background(), prof, rbac.PermAdminUserCreate); err != nil {
		t.Fatalf("无 DB 上下文回退 AuthorizePermission 异常: %v", err)
	}

	// 创建运营账号并在 MutateAdminUserCtx 中更新、保护最后客户管理员、解锁、改密、MFA 与软删。
	opsHash, err := pw.Hash(ctx, "OpsPass123456!")
	if err != nil {
		t.Fatal(err)
	}
	opsID, err := CreateAdminUser(ctx, sqlDB, prof, CreateAdminUserRequest{
		Username:     "opsuser",
		DisplayName:  "运营专员",
		PasswordHash: opsHash,
		Phone:        "13800000000",
		RoleID:       2,
		ClientIP:     "127.0.0.1",
		RequestID:    "req-create-ops",
	})
	if err != nil || opsID == 0 {
		t.Fatalf("CreateAdminUser 异常: id=%d err=%v", opsID, err)
	}

	// 不能删除唯一客户管理员。
	if _, err := MutateAdminUserCtx(ctx, prof, prof.ID, rbac.PermAdminUserDelete, "127.0.0.1", "req-del-last",
		func(txCtx context.Context, _ *AdminProfile, before *AdminSnapshotEntity) (string, any, any, error) {
			return "delete", nil, nil, ProtectLastCustomerAdminCtx(txCtx, before)
		}); !errors.Is(err, ErrLastCustomerAdmin) {
		t.Fatalf("期望返回 ErrLastCustomerAdmin，实际 %v", err)
	}

	// 修改运营显示名并软删除。
	newDisp := "运营主管"
	if _, err := MutateAdminUserCtx(ctx, prof, uint64(opsID), rbac.PermAdminUserUpdate, "127.0.0.1", "req-upd-ops",
		func(txCtx context.Context, _ *AdminProfile, before *AdminSnapshotEntity) (string, any, any, error) {
			if err := UpdateAdminUserCtx(txCtx, before.ID, UpdateAdminUserRequest{DisplayName: &newDisp}); err != nil {
				return "", nil, nil, err
			}
			return "update", true, nil, nil
		}); err != nil {
		t.Fatalf("MutateAdminUserCtx 更新异常: %v", err)
	}

	users, total, err := ListAdminUsers(ctx, sqlDB, paging.Page{Number: 1, Size: 10}, "ops", "")
	if err != nil || total != 1 || len(users) != 1 || users[0].DisplayName == nil || *users[0].DisplayName != "运营主管" {
		t.Fatalf("ListAdminUsers 异常: users=%+v total=%d err=%v", users, total, err)
	}

	// MFA 启用与 CompleteAdminMFA 验证。
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	if err := RunAdminSettingsTxCtx(ctx, prof, func(txCtx context.Context, account *AdminAccount) error {
		return SetAdminMFACtx(txCtx, account, &secret, nil, "127.0.0.1")
	}); err != nil {
		t.Fatalf("启用 MFA 异常: %v", err)
	}
	prof, err = LoadAdminProfileCtx(ctx, prof.ID)
	if err != nil || !prof.MFAEnabled {
		t.Fatalf("MFA 启用后 LoadAdminProfileCtx 异常: prof=%+v err=%v", prof, err)
	}
	mfaLogin, err := LoginAdmin(ctx, sqlDB, pw, "rootadmin", "SecretPass123!", "127.0.0.1")
	if err != nil || !mfaLogin.MFARequired {
		t.Fatalf("MFA 登录期望 MFARequired=true: res=%+v err=%v", mfaLogin, err)
	}
	code, ok := TOTPCode(secret, time.Now().UTC())
	if !ok {
		t.Fatal("TOTPCode 失败")
	}
	if _, err := CompleteAdminMFA(ctx, sqlDB, mfaLogin.Identity, code, "127.0.0.1", func(context.Context) error { return nil }); err != nil {
		t.Fatalf("CompleteAdminMFA 失败: %v", err)
	}
	if _, err := CompleteAdminMFA(ctx, sqlDB, mfaLogin.Identity, code, "127.0.0.1", func(context.Context) error { return nil }); !errors.Is(err, ErrUsedTotp) {
		t.Fatalf("同时间步 TOTP 重放期望 ErrUsedTotp，实际 %v", err)
	}

	// 修改密码并验证旧密码错误区分。
	if err := ChangeAdminPassword(ctx, sqlDB, pw, prof, "WrongOld123!", "NewSecretPass123!", "127.0.0.1"); !errors.Is(err, ErrSettingsProof) {
		t.Fatalf("旧密码错误期望 ErrSettingsProof，实际 %v", err)
	}
	if err := ChangeAdminPassword(ctx, sqlDB, pw, prof, "SecretPass123!", "NewSecretPass123!", "127.0.0.1"); err != nil {
		t.Fatalf("ChangeAdminPassword 失败: %v", err)
	}

	usage, err := LoadRoleUsage(ctx, sqlDB)
	if err != nil || usage["customer_admin"].UserCount != 1 || usage["customer_ops"].UserCount != 1 {
		t.Fatalf("LoadRoleUsage 异常: usage=%+v err=%v", usage, err)
	}

	// 无 Laravel App 上下文的纯 *sql.DB 调用 LoadAdminProfile 应安全回退而不 panic。
	plainCtx, plainDB := openIdentityTestDB(t, false)
	if _, err := plainDB.Exec(`INSERT INTO admin_user (id, username, password_hash, role_id, status, auth_version) VALUES (1, 'plain', 'h', 4, 'active', 1)`); err != nil {
		t.Fatal(err)
	}
	finProf, err := LoadAdminProfile(context.Background(), plainDB, 1)
	if err != nil || finProf.Role != "customer_finance" {
		t.Fatalf("独立 *sql.DB LoadAdminProfile 异常: prof=%+v err=%v", finProf, err)
	}
	_ = plainCtx
}
