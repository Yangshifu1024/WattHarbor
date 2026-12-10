package invoice

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"

	"wattharbor/internal/platform/mysql"
)

func TestApplyUserInvoiceMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过发票真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sqlDB, err := mysql.Connect(ctx, dsn, mysql.DefaultPoolLimits(), mysql.IsolationRepeatableRead)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	orderNo := "I74-O-" + uuid.NewString()
	key := "I74-" + uuid.NewString()
	const userID uint64 = 918507155613548774
	exec := func(statement string, args ...any) int64 {
		t.Helper()
		res, err := sqlDB.ExecContext(ctx, statement, args...)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	orderID := exec(`INSERT INTO charge_order
		(order_no,user_id,device_id,port_no,business_status,payment_status,discount_cents)
		VALUES (?,?,'I74-DEVICE',1,'completed','partial_refunded',100)`, orderNo, userID)

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// 用本次新建的订单主键定位其全部夹具，清理后逐表核对残留。
		primaryKeys := []struct {
			table string
			where string
		}{
			{"invoice_request", "biz_type='charge' AND biz_id=?"},
			{"refund_record", "biz_type='charge' AND biz_id=?"},
			{"payment_order", "biz_type='charge' AND biz_id=?"},
			{"charge_fee_receipt", "charge_order_id=?"},
			{"charge_order", "id=?"},
		}
		for _, entry := range primaryKeys {
			if _, err := sqlDB.ExecContext(cleanCtx, "DELETE FROM "+entry.table+" WHERE "+entry.where, orderID); err != nil {
				t.Errorf("清理 %s 失败: %v", entry.table, err)
			}
			var count int
			if err := sqlDB.QueryRowContext(cleanCtx, "SELECT COUNT(*) FROM "+entry.table+" WHERE "+entry.where, orderID).Scan(&count); err != nil || count != 0 {
				t.Errorf("%s 残留 %d 行，读取错误 %v", entry.table, count, err)
			}
		}
	})

	payID := exec(`INSERT INTO payment_order (order_no,biz_type,biz_id,user_id,pay_method,total_cents,paid_cents,refunded_cents,status)
		VALUES (?,'charge',?,?,'wechat',1400,1400,250,'partial_refunded')`, key, orderID, userID)
	exec(`UPDATE charge_order SET payment_order_id=? WHERE id=?`, payID, orderID)
	exec(`INSERT INTO charge_fee_receipt (charge_order_id,calculation_no,result_json)
		VALUES (?,?,'{"total_cents":1200}')`, orderID, key)
	exec(`INSERT INTO refund_record
		(refund_no,payment_order_id,user_id,biz_type,biz_id,refund_cents,status,deleted_at)
		VALUES (?, ?, ?, 'charge', ?, 100, 'pending', NULL),
		       (?, ?, ?, 'charge', ?, 150, 'processing', NULL),
		       (?, ?, ?, 'charge', ?, 300, 'rejected', NULL),
		       (?, ?, ?, 'charge', ?, 250, 'success', NULL),
		       (?, ?, ?, 'charge', ?, 400, 'pending', UTC_TIMESTAMP(3))`,
		key+"-P", payID, userID, orderID,
		key+"-Q", payID, userID, orderID,
		key+"-R", payID, userID, orderID,
		key+"-S", payID, userID, orderID,
		key+"-D", payID, userID, orderID)
	req := Application{RequestID: uuid.NewString(), OrderNo: orderNo, Title: "原申请", InvoiceType: "normal"}
	exec(`UPDATE charge_order SET business_status='pending_start' WHERE id=?`, orderID)
	t.Run("未完成申请不等待支付锁", func(t *testing.T) {
		lock, err := sqlDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Rollback() }()
		var lockedID int64
		if err := lock.QueryRowContext(ctx, "SELECT id FROM payment_order WHERE id=? FOR UPDATE", payID).Scan(&lockedID); err != nil {
			t.Fatal(err)
		}
		unlocked, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if _, err := ApplyUser(unlocked, sqlDB, userID, req); !errors.Is(err, ErrOrderUnfinished) {
			t.Fatalf("未完成订单应直接返回未完成，实际 %v", err)
		}
	})
	exec(`UPDATE charge_order SET business_status='completed' WHERE id=?`, orderID)
	first, err := ApplyUser(ctx, sqlDB, userID, req)
	if err != nil || first.TotalCents != 900 {
		t.Fatalf("应扣除已退 250 分与在途 250 分，得到 900 分，实际 %+v，错误 %v", first, err)
	}

	exec(`UPDATE invoice_request SET review_status='rejected' WHERE id=?`, first.ID)
	replay, err := ApplyUser(ctx, sqlDB, userID, req)
	if err != nil || replay.ID != first.ID || replay.TotalCents != first.TotalCents || replay.ReviewStatus != "rejected" {
		t.Fatalf("驳回后应重放原申请，实际 %+v，错误 %v", replay, err)
	}

	exec(`UPDATE refund_record SET status='failed' WHERE refund_no IN (?,?)`, key+"-P", key+"-Q")
	retry := Application{RequestID: uuid.NewString(), OrderNo: orderNo, Title: "修正抬头", InvoiceType: "normal"}
	second, err := ApplyUser(ctx, sqlDB, userID, retry)
	if err != nil || second.ID == first.ID || second.TotalCents != 1100 {
		t.Fatalf("重提应按扣除优惠后的费用上限 1100 分开票，实际 %+v，错误 %v", second, err)
	}
	third := Application{RequestID: uuid.NewString(), OrderNo: orderNo, Title: "另一申请", InvoiceType: "normal"}
	if _, err := ApplyUser(ctx, sqlDB, userID, third); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("待审申请占用唯一约束，实际 %v", err)
	}
	exec(`UPDATE invoice_request SET deleted_at=UTC_TIMESTAMP(3) WHERE id=?`, second.ID)
	thirdApplied, err := ApplyUser(ctx, sqlDB, userID, third)
	if err != nil || thirdApplied.ID == second.ID {
		t.Fatalf("软删除后应可重新申请，实际 %+v，错误 %v", thirdApplied, err)
	}
	t.Run("并发新申请等待支付锁且仅保留一条有效申请", func(t *testing.T) {
		testInvoicePaymentSerialization(t, ctx, sqlDB, userID, orderNo, payID, thirdApplied.ID)
	})
	// 并发用例会驳回上述申请以释放唯一键，所以用仍有原凭据的申请核对开票重放。
	exec(`UPDATE invoice_request SET review_status='issued' WHERE id=?`, thirdApplied.ID)
	exec(`UPDATE payment_order SET refunded_cents=paid_cents,status='refunded' WHERE id=?`, payID)
	exec(`UPDATE charge_order SET payment_status='refunded' WHERE id=?`, orderID)
	replay, err = ApplyUser(ctx, sqlDB, userID, third)
	if err != nil || replay.ID != thirdApplied.ID || replay.TotalCents != 1100 || replay.ReviewStatus != "issued" {
		t.Fatalf("全退后重放仍返回已开具的原金额与状态，实际 %+v，错误 %v", replay, err)
	}
	another := Application{RequestID: uuid.NewString(), OrderNo: orderNo, Title: "全退后尝试新申请", InvoiceType: "normal"}
	if _, err := ApplyUser(ctx, sqlDB, userID, another); !errors.Is(err, ErrOrderZero) {
		t.Fatalf("全退后新申请应返回无可开票金额，实际 %v", err)
	}
}

func testInvoicePaymentSerialization(t *testing.T, ctx context.Context, sqlDB *sql.DB, userID uint64, orderNo string, payID int64, existingID uint64) {
	t.Helper()
	const waits = `SELECT COUNT(DISTINCT w.REQUESTING_THREAD_ID)
		FROM performance_schema.data_lock_waits w
		JOIN performance_schema.data_locks l ON l.ENGINE_LOCK_ID = w.REQUESTING_ENGINE_LOCK_ID
		JOIN performance_schema.threads t ON t.THREAD_ID = w.REQUESTING_THREAD_ID
		WHERE l.OBJECT_SCHEMA = DATABASE() AND l.OBJECT_NAME = 'payment_order' AND l.INDEX_NAME = 'PRIMARY'
		  AND l.LOCK_TYPE = 'RECORD' AND l.LOCK_DATA = ?
		  AND REPLACE(t.PROCESSLIST_INFO, CHAR(96), '') REGEXP 'FROM payment_order[[:space:]]'`
	var waiting int
	if err := sqlDB.QueryRowContext(ctx, waits, payID).Scan(&waiting); err != nil {
		var denied *mysqldriver.MySQLError
		if errors.As(err, &denied) && denied.Number == 1142 {
			t.Skip("当前隔离库账号未获 performance_schema 锁观测权限")
		}
		t.Fatal(err)
	}

	lock, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	defer func() {
		_ = lock.Rollback()
		workers.Wait()
	}()
	var id int64
	if err := lock.QueryRowContext(ctx, "SELECT id FROM payment_order WHERE id=? FOR UPDATE", payID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.ExecContext(ctx, "UPDATE invoice_request SET review_status='rejected' WHERE id=?", existingID); err != nil {
		t.Fatal(err)
	}

	// 每个 ApplyUser 使用独立事务及连接。确认两个事务均等待同一支付主键后再提交闸门。
	results := make(chan error, 2)
	for range 2 {
		workers.Go(func() {
			req := Application{RequestID: uuid.NewString(), OrderNo: orderNo, Title: "并发重提", InvoiceType: "normal"}
			_, err := ApplyUser(ctx, sqlDB, userID, req)
			results <- err
		})
	}
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for waiting < 2 {
		select {
		case <-deadline.C:
			t.Fatalf("未观察到两次发票申请等待支付单主键，观察到 %d 个", waiting)
		case <-ticker.C:
			if err := sqlDB.QueryRowContext(ctx, waits, payID).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := lock.Commit(); err != nil {
		t.Fatal(err)
	}
	var applied, conflicts int
	for range 2 {
		switch err := <-results; {
		case err == nil:
			applied++
		case errors.Is(err, ErrDuplicate):
			conflicts++
		default:
			t.Fatal(err)
		}
	}
	if applied != 1 || conflicts != 1 {
		t.Fatalf("应恰有一次成功和一次冲突，实际成功 %d 次，冲突 %d 次", applied, conflicts)
	}
	// 恢复本测试后续开票重放依赖的唯一有效申请位置。
	if _, err := sqlDB.ExecContext(ctx, `UPDATE invoice_request SET review_status='rejected'
		WHERE id<>? AND biz_type='charge' AND biz_id=(SELECT id FROM charge_order WHERE order_no=?)
		  AND deleted_at IS NULL AND review_status='pending'`, existingID, orderNo); err != nil {
		t.Fatal(err)
	}
}
