package adminapi

import (
	"context"
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"

	"wattharbor/internal/domain/alert"
	"wattharbor/internal/domain/announcement"
	"wattharbor/internal/domain/card"
	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/invoice"
	"wattharbor/internal/domain/marketing"
	"wattharbor/internal/kit/paging"
)

func TestBatch36ParseStrictListQuery(t *testing.T) {
	pg, filters, bad := parseStrictListQuery("page=2&page_size=15&status=active&keyword=100%25_%E4%BC%98%E6%83%A0", 20, "status", "keyword")
	if bad != "" {
		t.Fatalf("合法查询不应失败: %s", bad)
	}
	if pg.Number != 2 || pg.Size != 15 || filters["status"] != "active" || filters["keyword"] != "100%_优惠" {
		t.Fatalf("解析结果不符合预期: page=%+v filters=%+v", pg, filters)
	}

	invalidCases := []string{
		"page=1;foo=bar",
		"keyword=%ZZ",
		"unknown=1",
		"status=a&status=b",
		"page=1&page=2",
		"page=0",
		"page_size=101",
		"status",
	}
	for _, raw := range invalidCases {
		if _, _, errMsg := parseStrictListQuery(raw, 20, "status", "keyword"); errMsg == "" {
			t.Fatalf("非法查询 %q 必须被拒绝", raw)
		}
	}
}

func TestBatch36PaginatedDomainStores(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	ddls := []string{
		`CREATE TABLE alert_event (id INTEGER PRIMARY KEY AUTOINCREMENT, device_id TEXT NOT NULL, severity TEXT NOT NULL, metric TEXT NOT NULL, status TEXT NOT NULL, created_at DATETIME NOT NULL)`,
		`CREATE TABLE invoice_request (id INTEGER PRIMARY KEY AUTOINCREMENT, invoice_no TEXT NOT NULL, user_id INTEGER NOT NULL, biz_type TEXT NOT NULL, biz_id INTEGER NOT NULL, total_cents INTEGER NOT NULL, invoice_type TEXT NOT NULL, title TEXT NOT NULL, tax_no TEXT NULL, email TEXT NULL, review_status TEXT NOT NULL, reject_reason TEXT NULL, invoice_url TEXT NULL, created_at DATETIME NOT NULL, deleted_at DATETIME NULL)`,
		`CREATE TABLE invoice_admin_review (invoice_request_id INTEGER PRIMARY KEY, review_status TEXT NOT NULL, reject_reason TEXT NULL, first_reviewer_id INTEGER NULL, second_reviewer_id INTEGER NULL, invoice_url TEXT NULL)`,
		`CREATE TABLE online_card (id INTEGER PRIMARY KEY AUTOINCREMENT, card_no TEXT NOT NULL, user_id INTEGER NOT NULL, status TEXT NOT NULL)`,
		`CREATE TABLE announcement (id INTEGER PRIMARY KEY AUTOINCREMENT, title TEXT NOT NULL, content TEXT NOT NULL, scope TEXT NOT NULL, target_ids TEXT NULL, status TEXT NOT NULL, start_at DATETIME NOT NULL, end_at DATETIME NULL, deleted_at DATETIME NULL)`,
		`CREATE TABLE coupon (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, discount_type TEXT NOT NULL, discount_value_cents INTEGER NULL, discount_percent TEXT NULL, free_minutes INTEGER NULL, min_charge_cents INTEGER NOT NULL, valid_hours INTEGER NOT NULL, total_quota INTEGER NOT NULL, per_user_quota INTEGER NOT NULL, status TEXT NOT NULL, start_at DATETIME NULL, end_at DATETIME NULL, deleted_at DATETIME NULL)`,
		`CREATE TABLE device_import (import_id TEXT PRIMARY KEY, actor_id INTEGER NOT NULL, status TEXT NOT NULL, last_error TEXT NULL, attempts INTEGER NOT NULL, created_at DATETIME NOT NULL)`,
	}
	for _, ddl := range ddls {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatalf("建表失败: %v", err)
		}
	}

	ctx := context.Background()

	// 1. alert.ListAdmin
	for _, stmt := range []string{
		`INSERT INTO alert_event (device_id, severity, metric, status, created_at) VALUES ('DEV-100%', 'critical', 'smoke', 'active', '2026-10-01 00:00:00')`,
		`INSERT INTO alert_event (device_id, severity, metric, status, created_at) VALUES ('DEV-100A', 'warning', 'power_w', 'active', '2026-10-02 00:00:00')`,
		`INSERT INTO alert_event (device_id, severity, metric, status, created_at) VALUES ('DEV-200', 'fatal', 'smoke', 'resolved', '2026-10-03 00:00:00')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	alerts, aTotal, err := alert.ListAdmin(ctx, db, scope.DataScope{Unrestricted: true}, alert.AdminListRequest{
		Page: paging.Page{Number: 1, Size: 10}, Status: "active", DeviceID: "100%",
	})
	if err != nil || aTotal != 1 || len(alerts) != 1 || alerts[0].DeviceID != "DEV-100%" {
		t.Fatalf("alert.ListAdmin 筛选失败: items=%+v total=%d err=%v", alerts, aTotal, err)
	}

	// 2. invoice.ListAdmin
	if _, err := db.Exec(`INSERT INTO invoice_request (id, invoice_no, user_id, biz_type, biz_id, total_cents, invoice_type, title, review_status, created_at) VALUES (1, 'INV-1', 1001, 'charge', 11, 500, 'normal', '测试企业A', 'pending', '2026-10-01 00:00:00'), (2, 'INV-2', 1002, 'charge', 12, 800, 'vat_special', '测试企业B', 'pending', '2026-10-02 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO invoice_admin_review (invoice_request_id, review_status, first_reviewer_id) VALUES (2, 'awaiting_second', 9)`); err != nil {
		t.Fatal(err)
	}
	invs, iTotal, err := invoice.ListAdmin(ctx, db, invoice.AdminListRequest{
		Page: paging.Page{Number: 1, Size: 10}, ReviewStatus: "awaiting_second", Keyword: "企业B",
	})
	if err != nil || iTotal != 1 || len(invs) != 1 || invs[0].InvoiceNo != "INV-2" {
		t.Fatalf("invoice.ListAdmin 筛选失败: items=%+v total=%d err=%v", invs, iTotal, err)
	}

	// 3. card.ListAdmin
	if _, err := db.Exec(`INSERT INTO online_card (card_no, user_id, status) VALUES ('100001', 42, 'active'), ('100002', 42, 'lost'), ('200001', 99, 'active')`); err != nil {
		t.Fatal(err)
	}
	uid := uint64(42)
	cards, cTotal, err := card.ListAdmin(ctx, db, card.AdminListRequest{
		Page: paging.Page{Number: 1, Size: 1}, CardNo: "1000", UserID: &uid, Status: "active",
	})
	if err != nil || cTotal != 1 || len(cards) != 1 || cards[0].CardNo != "100001" {
		t.Fatalf("card.ListAdmin 筛选失败: items=%+v total=%d err=%v", cards, cTotal, err)
	}

	// 4. announcement.ListAdmin
	if _, err := db.Exec(`INSERT INTO announcement (title, content, scope, status, start_at) VALUES ('A1', 'C1', 'global', 'published', '2026-10-01 00:00:00'), ('A2', 'C2', 'station', 'draft', '2026-10-02 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	anns, annTotal, err := announcement.ListAdmin(ctx, db, announcement.AdminListRequest{
		Page: paging.Page{Number: 1, Size: 10}, Status: "published", Scope: "global",
	})
	if err != nil || annTotal != 1 || len(anns) != 1 || anns[0].Title != "A1" {
		t.Fatalf("announcement.ListAdmin 筛选失败: items=%+v total=%d err=%v", anns, annTotal, err)
	}

	// 5. marketing.ListAdminCoupons
	if _, err := db.Exec(`INSERT INTO coupon (name, discount_type, discount_value_cents, min_charge_cents, valid_hours, total_quota, per_user_quota, status) VALUES ('满减_100%', 'amount', 100, 500, 24, 10, 1, 'active'), ('停用券', 'amount', 100, 500, 24, 10, 1, 'disabled')`); err != nil {
		t.Fatal(err)
	}
	coupons, cpTotal, err := marketing.ListAdminCoupons(ctx, db, paging.Page{Number: 1, Size: 10}, "active", "_100%")
	if err != nil || cpTotal != 1 || len(coupons) != 1 || coupons[0].Name != "满减_100%" {
		t.Fatalf("marketing.ListAdminCoupons 筛选失败: items=%+v total=%d err=%v", coupons, cpTotal, err)
	}

	// 6. device.ListImports
	if _, err := db.Exec(`INSERT INTO device_import (import_id, actor_id, status, attempts, created_at) VALUES ('imp-1', 1, 'completed', 1, '2026-10-01 00:00:00'), ('imp-2', 1, 'failed', 2, '2026-10-02 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	imps, impTotal, err := device.ListImports(ctx, db, paging.Page{Number: 1, Size: 10}, "failed", scope.DataScope{Unrestricted: true})
	if err != nil || impTotal != 1 || len(imps) != 1 || imps[0].ImportID != "imp-2" {
		t.Fatalf("device.ListImports 筛选失败: items=%+v total=%d err=%v", imps, impTotal, err)
	}
}
