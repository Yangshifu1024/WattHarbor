package migrations

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.laravel.com/db"
	_ "modernc.org/sqlite"

	"wattharbor/internal/platform/mysql"
	repomigrations "wattharbor/migrations"
)

func TestAllSchemaMigrationsRegisteredAndUnique(t *testing.T) {
	seen := make(map[string]bool, len(repomigrations.All))
	for _, m := range repomigrations.All {
		if m.Name == "" || m.Run == nil {
			t.Fatalf("迁移注册项不完整: %+v", m)
		}
		if seen[m.Name] {
			t.Fatalf("重复的迁移名称: %s", m.Name)
		}
		seen[m.Name] = true
	}
	for _, name := range []string{
		"0001_identity_rbac",
		"0002_stations_pricing",
		"0003_device_gateway",
		"0004_charging_core",
		"0005_online_cards",
		"0006_payments_refunds_invoices",
		"0007_wallet_risk",
		"0008_coupons_ops",
		"0009_fee_outbox_scheduler",
		"0010_bootstrap_seeds",
		"0011_manual_refund_request_index",
		"0012_invoice_active_application",
		"0013_alert_recovery_scan",
		"0014_coupon_grant_user_quota",
		"0015_user_live_phone",
		"0016_device_live_port",
		"0017_reconcile_charge_bill_refunds",
		"0018_coupon_grant_activity_rule",
		"0019_fault_report_port",
		"0020_admin_data_scope_owner",
		"0021_wechat_payment_recovery",
		"0022_checkout_expiry_index",
		"0023_charge_insurance",
		"0024_device_config",
	} {
		if !seen[name] {
			t.Fatalf("缺少已登记迁移 %s", name)
		}
	}

	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	ldb, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatalf("WrapLaravelDB 失败: %v", err)
	}
	statuses, err := NewMigrator(ldb).Status(context.Background())
	if err != nil {
		t.Fatalf("Migrator.Status 失败: %v", err)
	}
	if len(statuses) != len(repomigrations.All) {
		t.Fatalf("Status 数量不匹配: got=%d want=%d", len(statuses), len(repomigrations.All))
	}
	for _, st := range statuses {
		if st.Batch != 0 || !st.Registered {
			t.Fatalf("期望未迁移且已注册状态，实际: %+v", st)
		}
	}
}

func TestSchemaMigrationsCoverAll88Tables(t *testing.T) {
	migDir := filepath.Clean(filepath.Join("..", "..", "..", "migrations"))
	entries, err := os.ReadDir(migDir)
	if err != nil {
		t.Fatalf("读取 migrations 目录失败: %v", err)
	}
	tableCount := 0
	var combined strings.Builder
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(migDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		tableCount += strings.Count(text, "schema.Create(ctx,")
		combined.WriteString(text)
	}
	if tableCount != 88 {
		t.Fatalf("期望 schema.Create 定义 88 张表，实际统计 %d 张", tableCount)
	}
	allText := combined.String()
	for _, token := range []string{
		`"event_outbox"`,
		`"gateway_event_outbox"`,
		`"admin_event_outbox"`,
		`"scheduled_task"`,
		`"role_assignments"`,
		`"insurance_setting"`,
		`"device_config_template"`,
		`"device_config_state"`,
		`"uk_invoice_active"`,
		`uk_payment_active_insurance_refund`,
		`"uk_coupon_grant_reserved_intent"`,
		`"uk_active_coupon_grant"`,
		`"uk_coupon_redemption_biz"`,
		`table.Enum("business_status", "pending_start", "charging", "completed", "failed", "cancelled")`,
	} {
		if !strings.Contains(allText, token) {
			t.Fatalf("Schema 迁移缺少预期定义: %s", token)
		}
	}
}
