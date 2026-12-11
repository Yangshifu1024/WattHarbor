package rbac

import (
	"errors"
	"testing"

	grant "github.com/shipfastlabs/grant/src/go"
	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
)

func TestRolePermissionMatrixIntegrity(t *testing.T) {
	allPerms := AllPermissions()
	seen := make(map[Permission]struct{}, len(allPerms))
	for _, p := range allPerms {
		if _, dup := seen[p]; dup {
			t.Fatalf("AllPermissions 存在重复权限码: %s", p)
		}
		seen[p] = struct{}{}
	}
	if len(allPerms) != 50 {
		t.Fatalf("期望 50 项现役权限码，实际 %d", len(allPerms))
	}

	for _, role := range All() {
		perms := role.Permissions()
		if len(perms) == 0 {
			t.Fatalf("角色 %v 权限列表不能为空", role)
		}
		roleSeen := make(map[grant.Permission]struct{}, len(perms))
		for _, p := range perms {
			if _, dup := roleSeen[p]; dup {
				t.Fatalf("角色 %v 存在重复权限 %v", role, p)
			}
			roleSeen[p] = struct{}{}
		}
	}

	// 核对四个内置角色的精确权限计数与财务权限分离。
	wantCounts := map[Role]int{
		CustomerAdmin:   50,
		CustomerOps:     24,
		CustomerCS:      10,
		CustomerFinance: 13,
	}
	for role, want := range wantCounts {
		if got := len(role.Permissions()); got != want {
			t.Fatalf("角色 %s 权限数不符: got=%d want=%d", role, got, want)
		}
	}

	// 核对财务专有权限不授予运营与客服，独立退保仅授予管理员、客服与财务。
	ops := grantSet(CustomerOps)
	if ops[PermOrderRefundReview] || ops[PermBillingMeterReview] || ops[PermInsurancePremiumRefund] {
		t.Fatal("customer_ops 不得持有财务复核或独立退保权限")
	}
	cs := grantSet(CustomerCS)
	if !cs[PermInsurancePremiumRefund] {
		t.Fatal("customer_cs 必须持有独立退保权限")
	}
	fin := grantSet(CustomerFinance)
	if !fin[PermOrderRefundReview] || !fin[PermInvoiceReview] || !fin[PermBillingMeterReview] || !fin[PermInsurancePremiumRefund] {
		t.Fatal("customer_finance 必须持有退款、发票、计量复核与独立退保权限")
	}
}

func grantSet(r Role) map[Permission]bool {
	out := make(map[Permission]bool)
	for _, p := range r.Permissions() {
		out[p.(Permission)] = true
	}
	return out
}

func TestGrantIntegrationWithLaravelTest(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{
		Drivers: []db.Driver{sqlite.Driver},
		Packages: []laravel.Package{
			grant.New(grant.Config{
				Roles: All(),
			}),
		},
		Configure: func(cfg *config.Config, _ *config.Env) {
			cfg.Database.URL = "sqlite::memory:"
		},
	}, laraveltest.RefreshDatabase)

	ctx := client.Context()
	if _, err := db.Exec(ctx, "CREATE TABLE IF NOT EXISTS users (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatalf("创建测试 users 表失败: %v", err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO users (id) VALUES (1001), (1002)"); err != nil {
		t.Fatalf("插入测试用户失败: %v", err)
	}
	finUser := grant.For(ctx, 1001)
	if err := finUser.Grant(CustomerFinance); err != nil {
		t.Fatalf("授予财务角色失败: %v", err)
	}
	allowed, err := finUser.Can(PermOrderRefundReview)
	if err != nil || !allowed {
		t.Fatalf("财务应持有退款审核权限: allowed=%v err=%v", allowed, err)
	}
	deniedErr := finUser.Authorize(PermDeviceOperate)
	var denial *auth.Denial
	if deniedErr == nil || !errors.As(deniedErr, &denial) {
		t.Fatalf("财务不应拥有设备启停权限，实际错误: %v", deniedErr)
	}

	csUser := grant.For(ctx, 1002)
	if err := csUser.Grant(CustomerCS); err != nil {
		t.Fatalf("授予客服角色失败: %v", err)
	}
	if ok, err := csUser.Can(PermUserRead); err != nil || !ok {
		t.Fatalf("客服应可查看充电用户: ok=%v err=%v", ok, err)
	}
}
