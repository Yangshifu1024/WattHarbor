package migrations

import (
	"database/sql"
	"io/fs"
	"strings"
	"testing"

	_ "github.com/go-sql-driver/mysql"

	repomigrations "wattharbor/migrations"
)

func TestEmbeddedSQLParsedByGooseProvider(t *testing.T) {
	db, err := sql.Open("mysql", "wattharbor:pass@tcp(127.0.0.1:3306)/wattharbor")
	if err != nil {
		t.Fatalf("构造测试 sql.DB 失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	provider, err := NewProvider(db, nil)
	if err != nil {
		t.Fatalf("NewProvider 解析内嵌迁移失败: %v", err)
	}
	sources := provider.ListSources()
	if len(sources) != 1 || sources[0].Version != 1 {
		t.Fatalf("期望唯一初始迁移版本 1，实际: %+v", sources)
	}
}

func TestMergedInitSQLContainsUnifiedSchemaAndDropsLegacyStatus(t *testing.T) {
	raw, err := fs.ReadFile(repomigrations.FS, "0001_init.sql")
	if err != nil {
		t.Fatalf("读取内嵌 0001_init.sql 失败: %v", err)
	}
	text := string(raw)
	for _, token := range []string{
		"CREATE TABLE `event_outbox`",
		"CREATE TABLE `gateway_event_outbox`",
		"CREATE TABLE `admin_event_outbox`",
		"CREATE TABLE `scheduled_task`",
		"CREATE TABLE `role_assignments`",
		"UNIQUE KEY `uk_invoice_active`",
		"UNIQUE KEY `uk_coupon_grant_reserved_intent`",
		"UNIQUE KEY `uk_active_coupon_grant`",
		"UNIQUE KEY `uk_coupon_redemption_biz`",
		"`business_status` enum('pending_start','charging','completed','failed','cancelled')",
	} {
		if !strings.Contains(text, token) {
			t.Fatalf("0001_init.sql 缺少预期定义: %s", token)
		}
	}
	orderStart := strings.Index(text, "CREATE TABLE `charge_order`")
	orderEnd := strings.Index(text[orderStart:], ") ENGINE=InnoDB")
	orderDDL := text[orderStart : orderStart+orderEnd]
	if strings.Contains(orderDDL, "`status`") || strings.Contains(orderDDL, "GENERATED ALWAYS") {
		t.Fatalf("charge_order 不应保留旧混装 status 列或生成列")
	}
}
