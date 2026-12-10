package invoice

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"go.laravel.com/db"
	_ "modernc.org/sqlite"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

func TestApplicationRequiresInvoiceType(t *testing.T) {
	req := Application{RequestID: "f4b72c32-caca-4ed9-a5a9-a49a9403e92a", OrderNo: "C82", Title: "测试"}
	if got := req.Validate(); got != "发票类型无效" {
		t.Fatalf("未填写发票类型应在参数校验时失败，得到 %q", got)
	}
}

func openInvoiceTestDB(t *testing.T) (context.Context, *sql.DB) {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	ddls := []string{
		`CREATE TABLE role (id INTEGER PRIMARY KEY AUTOINCREMENT, code TEXT NOT NULL, name TEXT NOT NULL, deleted_at TEXT NULL)`,
		`CREATE TABLE admin_user (id INTEGER PRIMARY KEY AUTOINCREMENT, username TEXT NOT NULL, role_id INTEGER NOT NULL, status TEXT NOT NULL DEFAULT 'active', deleted_at TEXT NULL)`,
		`CREATE TABLE charge_order (id INTEGER PRIMARY KEY AUTOINCREMENT, order_no TEXT NOT NULL, user_id INTEGER NOT NULL, business_status TEXT NOT NULL, deleted_at TEXT NULL)`,
		`CREATE TABLE charge_fee_receipt (charge_order_id INTEGER PRIMARY KEY, result_json TEXT NOT NULL)`,
		`CREATE TABLE invoice_request (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			invoice_no TEXT NOT NULL UNIQUE,
			user_id INTEGER NOT NULL,
			biz_type TEXT NOT NULL,
			biz_id INTEGER NOT NULL,
			total_cents INTEGER NOT NULL,
			invoice_type TEXT NOT NULL,
			title TEXT NOT NULL,
			tax_no TEXT NULL,
			email TEXT NULL,
			review_status TEXT NOT NULL DEFAULT 'pending',
			reviewed_by INTEGER NULL,
			reviewed_at TEXT NULL,
			reject_reason TEXT NULL,
			invoice_url TEXT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			deleted_at DATETIME NULL,
			UNIQUE (biz_type, biz_id)
		)`,
		`CREATE TABLE invoice_admin_review (
			invoice_request_id INTEGER PRIMARY KEY,
			review_status TEXT NOT NULL,
			first_reviewer_id INTEGER NULL,
			second_reviewer_id INTEGER NULL,
			invoice_url TEXT NULL,
			reject_reason TEXT NULL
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
		`INSERT INTO role (id, code, name) VALUES (4, 'customer_finance', '财务')`,
		`INSERT INTO admin_user (id, username, role_id, status) VALUES (10, 'fin1', 4, 'active'), (11, 'fin2', 4, 'active')`,
		`INSERT INTO charge_order (id, order_no, user_id, business_status) VALUES (101, 'ORD-101', 501, 'completed')`,
		`INSERT INTO charge_fee_receipt (charge_order_id, result_json) VALUES (101, '{"total_cents":1200}')`,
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
	return mysql.AttachContext(context.Background(), laraDB), sqlDB
}

func TestApplyListAndDecideInvoice(t *testing.T) {
	ctx, sqlDB := openInvoiceTestDB(t)
	req := Application{
		RequestID:   "11111111-1111-1111-1111-111111111111",
		OrderNo:     "ORD-101",
		InvoiceType: "normal",
		Title:       "测试抬头",
	}
	applied, err := ApplyUser(ctx, sqlDB, 501, req)
	if err != nil || applied.TotalCents != 1200 || applied.ReviewStatus != "pending" {
		t.Fatalf("ApplyUser 异常: applied=%+v err=%v", applied, err)
	}
	// 幂等重放应返回同一发票 ID。
	replayed, err := ApplyUser(ctx, sqlDB, 501, req)
	if err != nil || replayed.ID != applied.ID {
		t.Fatalf("ApplyUser 幂等重放异常: replayed=%+v err=%v", replayed, err)
	}

	userList, total, err := ListUser(ctx, sqlDB, 501, paging.Page{Number: 1, Size: 10})
	if err != nil || total != 1 || len(userList) != 1 || userList[0].Title != "测试抬头" {
		t.Fatalf("ListUser 异常: list=%+v total=%d err=%v", userList, total, err)
	}

	// 一审批准 -> awaiting_second；同一人二审应冲突；第二名财务二审 -> approved。
	st1, err := DecideAdmin(ctx, sqlDB, audit.Actor{ID: 10, Username: "fin1"}, applied.ID, "req-1", Decision{
		Approve: true,
		URL:     "https://example.com/inv.pdf",
	})
	if err != nil || st1 != "awaiting_second" {
		t.Fatalf("一审异常: st=%q err=%v", st1, err)
	}
	if _, err := DecideAdmin(ctx, sqlDB, audit.Actor{ID: 10, Username: "fin1"}, applied.ID, "req-2", Decision{
		Approve: true,
		URL:     "https://example.com/inv.pdf",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("同一人二审应返回 ErrConflict，实际 %v", err)
	}
	st2, err := DecideAdmin(ctx, sqlDB, audit.Actor{ID: 11, Username: "fin2"}, applied.ID, "req-3", Decision{
		Approve: true,
		URL:     "https://example.com/inv.pdf",
	})
	if err != nil || st2 != "approved" {
		t.Fatalf("二审异常: st=%q err=%v", st2, err)
	}

	// 另建一笔申请测试驳回 UpsertSet 路径。
	if _, err := sqlDB.Exec(`INSERT INTO charge_order (id, order_no, user_id, business_status) VALUES (102, 'ORD-102', 501, 'completed')`); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.Exec(`INSERT INTO charge_fee_receipt (charge_order_id, result_json) VALUES (102, '{"total_cents":800}')`); err != nil {
		t.Fatal(err)
	}
	app2, err := ApplyUser(ctx, sqlDB, 501, Application{
		RequestID:   "22222222-2222-2222-2222-222222222222",
		OrderNo:     "ORD-102",
		InvoiceType: "vat_special",
		Title:       "驳回测试",
	})
	if err != nil {
		t.Fatal(err)
	}
	stRej, err := DecideAdmin(ctx, sqlDB, audit.Actor{ID: 10, Username: "fin1"}, app2.ID, "req-4", Decision{
		Approve: false,
		Reason:  "税号不符",
	})
	if err != nil || stRej != "rejected" {
		t.Fatalf("驳回异常: st=%q err=%v", stRej, err)
	}

	adminList, aTotal, err := ListAdmin(ctx, sqlDB, AdminListRequest{
		Page:         paging.Page{Number: 1, Size: 10},
		ReviewStatus: "rejected",
		Keyword:      "驳回",
	})
	if err != nil || aTotal != 1 || len(adminList) != 1 || adminList[0].InvoiceNo != app2.InvoiceNo {
		t.Fatalf("ListAdmin 异常: list=%+v total=%d err=%v", adminList, aTotal, err)
	}
}
