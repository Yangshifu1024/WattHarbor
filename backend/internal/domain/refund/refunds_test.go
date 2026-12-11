package refund

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"

	"go.laravel.com/db"
	_ "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite"

	"wattharbor/internal/platform/mysql"
)

func init() {
	sqlite3.MustRegisterScalarFunction("utc_timestamp", 1, func(_ *sqlite3.FunctionContext, _ []driver.Value) (driver.Value, error) {
		return "2099-01-01 00:00:00.000", nil
	})
}

func TestLockedRefundReadSkipsSoftDeleted(t *testing.T) {
	ctx := openRefundSQLite(t)
	if _, err := db.From(ctx).Exec(ctx, `INSERT INTO refund_record
		(id, refund_no, payment_order_id, user_id, biz_type, biz_id, refund_cents, status, retry_count, execution_policy, next_attempt_at, deleted_at)
		VALUES
		(1, 'R-live', 10, 20, 'charge', 30, 100, 'pending', 0, 'automatic', '2020-01-01 00:00:00.000', NULL),
		(2, 'R-gone', 10, 20, 'charge', 30, 100, 'processing', 0, 'automatic', '2020-01-01 00:00:00.000', '2024-01-01 00:00:00.000')`); err != nil {
		t.Fatalf("插入退款失败: %v", err)
	}

	for _, lock := range []bool{false, true} {
		if _, err := loadRefundRowCtx(ctx, 2, lock); !db.IsNotFound(err) {
			t.Fatalf("软删退款 lock=%v 应找不到: %v", lock, err)
		}
		row, err := loadRefundRowCtx(ctx, 1, lock)
		if err != nil {
			t.Fatalf("未删除退款 lock=%v 应可读: %v", lock, err)
		}
		if row.status != "pending" || row.identity.number != "R-live" || row.identity.cents != 100 {
			t.Fatalf("未删除退款内容异常: %+v", row.identity)
		}
	}

	ids, err := dueRefundIDsCtx(ctx)
	if err != nil {
		t.Fatalf("扫描到期退款失败: %v", err)
	}
	if len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("到期扫描应只包含未删除退款，实际 %v", ids)
	}
}

func openRefundSQLite(t *testing.T) context.Context {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if _, err := sqlDB.Exec(`CREATE TABLE refund_record (
		id INTEGER PRIMARY KEY,
		refund_no TEXT NOT NULL,
		payment_order_id INTEGER NOT NULL,
		user_id INTEGER NOT NULL,
		biz_type TEXT NOT NULL,
		biz_id INTEGER NOT NULL,
		refund_cents INTEGER NOT NULL,
		insurance_fee_cents INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL,
		retry_count INTEGER NOT NULL,
		execution_policy TEXT NOT NULL,
		next_attempt_at TEXT NOT NULL,
		deleted_at TEXT NULL
	)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	ldb, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatalf("包装连接失败: %v", err)
	}
	return mysql.AttachContext(context.Background(), ldb)
}
