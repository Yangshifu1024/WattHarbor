package pricing

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"go.laravel.com/db"
	_ "modernc.org/sqlite"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/platform/mysql"
)

func openPricingTestDB(t *testing.T) (context.Context, *sql.DB, *identity.AdminProfile) {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	ddls := []string{
		`CREATE TABLE role (id INTEGER PRIMARY KEY AUTOINCREMENT, code TEXT NOT NULL, name TEXT NOT NULL, active_code TEXT NULL, deleted_at TEXT NULL)`,
		`CREATE TABLE admin_user (id INTEGER PRIMARY KEY AUTOINCREMENT, username TEXT NOT NULL, display_name TEXT NULL, role_id INTEGER NOT NULL, status TEXT NOT NULL DEFAULT 'active', mfa_enabled INTEGER NOT NULL DEFAULT 0, auth_version INTEGER NOT NULL DEFAULT 1, deleted_at TEXT NULL)`,
		`CREATE TABLE admin_data_scope (id INTEGER PRIMARY KEY AUTOINCREMENT, admin_user_id INTEGER NOT NULL, scope_type TEXT NOT NULL, scope_id INTEGER NOT NULL)`,
		`CREATE TABLE station (id INTEGER PRIMARY KEY, status TEXT NOT NULL DEFAULT 'active', deleted_at TEXT NULL)`,
		`CREATE TABLE device_meta (id INTEGER PRIMARY KEY AUTOINCREMENT, station_id INTEGER NOT NULL, device_id TEXT NOT NULL, live_device_id TEXT NOT NULL, vendor_id INTEGER NULL, protocol_adapter TEXT NOT NULL, deleted_at TEXT NULL)`,
		`CREATE TABLE pricing_template (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, remark TEXT NOT NULL DEFAULT '', spec_json TEXT NOT NULL, display_json TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'active', version INTEGER NOT NULL DEFAULT 1, deleted_at TEXT NULL)`,
		`CREATE TABLE pricing_rule (id INTEGER PRIMARY KEY AUTOINCREMENT, template_id INTEGER NULL, name TEXT NOT NULL, station_id INTEGER NOT NULL, device_id TEXT NULL, version INTEGER NOT NULL, status TEXT NOT NULL DEFAULT 'active', effective_from TEXT NULL, effective_to TEXT NULL, deleted_at TEXT NULL, spec_json TEXT NOT NULL, channel TEXT NOT NULL DEFAULT 'default')`,
		`CREATE TABLE pricing_publication (request_id TEXT PRIMARY KEY, actor_id INTEGER NOT NULL, payload_hash TEXT NOT NULL, rule_id INTEGER NOT NULL, version INTEGER NOT NULL)`,
		`CREATE TABLE audit_log (id INTEGER PRIMARY KEY AUTOINCREMENT, actor_id INTEGER NOT NULL, actor_name TEXT NULL, module TEXT NOT NULL, action TEXT NOT NULL, target_type TEXT NULL, target_id TEXT NULL, request_id TEXT NULL, before_json TEXT NULL, after_json TEXT NULL, client_ip TEXT NULL)`,
		`INSERT INTO role (id, code, name, active_code) VALUES (1, 'customer_admin', '管理员', 'customer_admin')`,
		`INSERT INTO admin_user (id, username, role_id, status, auth_version) VALUES (1, 'admin', 1, 'active', 1)`,
		`INSERT INTO station (id, status) VALUES (10, 'active')`,
		`INSERT INTO device_meta (station_id, device_id, live_device_id, protocol_adapter) VALUES (10, 'DEV00001', 'DEV00001', 'dc589')`,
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
	ctx := mysql.AttachContext(context.Background(), laraDB)
	prof := &identity.AdminProfile{
		ID:          1,
		AuthVersion: 1,
		RoleID:      1,
		Role:        string(rbac.CustomerAdmin),
		Username:    "admin",
		Permissions: rbac.PermissionCodes(rbac.CustomerAdmin),
	}
	return ctx, sqlDB, prof
}

func TestPricingTemplatePublishAndInherit(t *testing.T) {
	ctx, sqlDB, prof := openPricingTestDB(t)
	scheme := Scheme{
		Name: "标准方案",
		Packages: []Package{{
			ID:         1,
			Name:       "4小时",
			Mode:       "duration",
			PriceCents: 200,
			Minutes:    240,
		}},
		Card: CardPolicy{PackageID: 1, MaxMinutes: 240},
		Stop: TimeCharge{StopWhenFull: true, MaxMinutes: 240},
	}
	scheme.Normalize()
	if err := scheme.ValidateInput(); err != nil {
		t.Fatalf("测试方案校验失败: %v", err)
	}

	opCreate := AdminOperatorRequest{Profile: prof, Perm: rbac.PermPricingRuleCreate, ClientIP: "127.0.0.1", RequestID: "req-tpl-1"}
	tplID, ver, err := SaveAdminTemplate(ctx, sqlDB, opCreate, 0, AdminTemplateSaveRequest{Scheme: scheme})
	if err != nil || tplID == 0 || ver != 1 {
		t.Fatalf("SaveAdminTemplate 新建异常: id=%d ver=%d err=%v", tplID, ver, err)
	}

	list, err := ListAdminTemplates(ctx, sqlDB)
	if err != nil || len(list) != 1 || list[0].ID != tplID {
		t.Fatalf("ListAdminTemplates 异常: list=%+v err=%v", list, err)
	}

	pubReq := AdminPublicationRequest{
		RequestID:       "33333333-3333-3333-3333-333333333333",
		StationID:       10,
		TemplateID:      tplID,
		TemplateVersion: 1,
		ExpectedVersion: 0,
	}
	pub, err := PublishAdminRule(ctx, sqlDB, opCreate, pubReq)
	if err != nil || pub.Replayed || pub.Version != 1 {
		t.Fatalf("PublishAdminRule 整站发布异常: pub=%+v err=%v", pub, err)
	}
	pubReplay, err := PublishAdminRule(ctx, sqlDB, opCreate, pubReq)
	if err != nil || !pubReplay.Replayed || pubReplay.ID != pub.ID {
		t.Fatalf("PublishAdminRule 幂等重放异常: pub=%+v err=%v", pubReplay, err)
	}

	// 发布设备专属规则后恢复继承。
	devPub, err := PublishAdminRule(ctx, sqlDB, opCreate, AdminPublicationRequest{
		RequestID:       "44444444-4444-4444-4444-444444444444",
		StationID:       10,
		DeviceID:        "DEV00001",
		TemplateID:      tplID,
		TemplateVersion: 1,
		ExpectedVersion: 0,
	})
	if err != nil || devPub.Version != 1 {
		t.Fatalf("设备专属发布异常: pub=%+v err=%v", devPub, err)
	}
	activeDev, err := LoadActiveRuleCtx(ctx, 10, "DEV00001")
	if err != nil || activeDev.Device != "DEV00001" {
		t.Fatalf("LoadActiveRuleCtx 设备规则异常: rule=%+v err=%v", activeDev, err)
	}
	if err := CheckDeviceAdapterCtx(ctx, 10, "DEV00001"); err != nil {
		t.Fatalf("CheckDeviceAdapterCtx 异常: %v", err)
	}

	opUpdate := AdminOperatorRequest{Profile: prof, Perm: rbac.PermPricingRuleUpdate, ClientIP: "127.0.0.1", RequestID: "req-inh-1"}
	if err := InheritAdminStationRule(ctx, sqlDB, opUpdate, 10, AdminInheritanceRequest{
		DeviceID:        "DEV00001",
		ExpectedVersion: 1,
	}); err != nil {
		t.Fatalf("InheritAdminStationRule 异常: %v", err)
	}
	inherited, err := LoadActiveRuleCtx(ctx, 10, "DEV00001")
	if err != nil || inherited.Device != "" {
		t.Fatalf("恢复继承后应命中整站规则，实际 rule=%+v err=%v", inherited, err)
	}

	if err := ChangeAdminTemplateStatus(ctx, sqlDB, opUpdate, tplID, AdminTemplateStatusRequest{
		ExpectedVersion: 1,
		Status:          "disabled",
	}, true); err != nil {
		t.Fatalf("ChangeAdminTemplateStatus 软删除异常: %v", err)
	}
	listAfter, err := ListAdminTemplates(ctx, sqlDB)
	if err != nil || len(listAfter) != 0 {
		t.Fatalf("软删除后列表应为空: list=%+v err=%v", listAfter, err)
	}
	if err := ChangeAdminTemplateStatus(ctx, sqlDB, opUpdate, tplID, AdminTemplateStatusRequest{ExpectedVersion: 2}, true); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("重复删除应返回 sql.ErrNoRows，实际 %v", err)
	}
}
