package migrations

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"

	"wattharbor/internal/platform/mysql"
)

func TestInsuranceSchemaAndConstraintsMySQL(t *testing.T) {
	hasInsuranceMigration := false
	for _, m := range All {
		if m.Name == "0023_charge_insurance" {
			hasInsuranceMigration = true
			break
		}
	}
	if !hasInsuranceMigration {
		t.Fatal("migrations.All 中缺少 0023_charge_insurance")
	}

	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过充电保险迁移与约束真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := mysql.Connect(ctx, dsn, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()

	// 核对全局配置种子行与默认值。
	var enabled bool
	var payoutCents int64
	if err := pool.QueryRowContext(ctx, "SELECT enabled, payout_cents FROM insurance_setting WHERE id = 1").Scan(&enabled, &payoutCents); err != nil {
		t.Fatalf("读取 insurance_setting 默认行失败: %v", err)
	}
	if !enabled || payoutCents != 200_000 {
		t.Fatalf("期望默认 enabled=true payout_cents=200000，实际 enabled=%v payout_cents=%d", enabled, payoutCents)
	}

	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	// 校验 station.insurance_enabled 默认为 TRUE。
	resStation, err := tx.ExecContext(ctx, "INSERT INTO station (name, longitude, latitude, status) VALUES (?, 121.4, 31.2, 'active')", "INS-ST-"+uuid.NewString()[:8])
	if err != nil {
		t.Fatal(err)
	}
	stationID, _ := resStation.LastInsertId()
	var stIns bool
	if err := tx.QueryRowContext(ctx, "SELECT insurance_enabled FROM station WHERE id = ?", stationID).Scan(&stIns); err != nil || !stIns {
		t.Fatalf("station.insurance_enabled 默认应为 true，实际 %v err=%v", stIns, err)
	}

	key := uuid.NewString()[:12]
	resPay, err := tx.ExecContext(ctx, `INSERT INTO payment_order (order_no, biz_type, biz_id, user_id, pay_method, total_cents, paid_cents, status)
		VALUES (?, 'charge', 1, 901, 'wechat', 100, 100, 'paid')`, "PINSM-"+key)
	if err != nil {
		t.Fatal(err)
	}
	payID, _ := resPay.LastInsertId()

	// 验证 chk_refund_insurance_fee：负数与超出 refund_cents 必须被 MySQL CHECK 拦截。
	for _, bad := range []struct {
		name  string
		ins   int64
		total int64
	}{
		{"负数保费", -1, 100},
		{"超出退款总额", 101, 100},
	} {
		_, err := tx.ExecContext(ctx, `INSERT INTO refund_record (refund_no, payment_order_id, user_id, biz_type, biz_id, refund_cents, insurance_fee_cents, status, execution_policy)
			VALUES (?, ?, 901, 'charge', 1, ?, ?, 'pending', 'manual_review')`,
			"RBAD-"+bad.name+key, payID, bad.total, bad.ins)
		var mysqlErr *driver.MySQLError
		if !errors.As(err, &mysqlErr) || mysqlErr.Number != 3819 {
			t.Fatalf("%s 应触发 MySQL CHECK 约束 3819，实际 err=%v", bad.name, err)
		}
	}

	// 验证 uk_payment_active_insurance_refund：同一支付单活跃含退保仅允许一条，驳回/失败后释放。
	resRef1, err := tx.ExecContext(ctx, `INSERT INTO refund_record (refund_no, payment_order_id, user_id, biz_type, biz_id, refund_cents, insurance_fee_cents, status, execution_policy)
		VALUES (?, ?, 901, 'charge', 1, 10, 10, 'pending', 'manual_review')`, "R1-"+key, payID)
	if err != nil {
		t.Fatalf("写入首条待审退保失败: %v", err)
	}
	ref1ID, _ := resRef1.LastInsertId()

	_, err = tx.ExecContext(ctx, `INSERT INTO refund_record (refund_no, payment_order_id, user_id, biz_type, biz_id, refund_cents, insurance_fee_cents, status, execution_policy)
		VALUES (?, ?, 901, 'charge', 1, 10, 10, 'pending', 'manual_review')`, "R2-"+key, payID)
	var dupErr *driver.MySQLError
	if !errors.As(err, &dupErr) || dupErr.Number != 1062 {
		t.Fatalf("重复在途含退保必须触发唯一索引 1062，实际 %v", err)
	}

	if _, err := tx.ExecContext(ctx, "UPDATE refund_record SET status = 'rejected' WHERE id = ?", ref1ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO refund_record (refund_no, payment_order_id, user_id, biz_type, biz_id, refund_cents, insurance_fee_cents, status, execution_policy)
		VALUES (?, ?, 901, 'charge', 1, 10, 10, 'success', 'automatic')`, "R3-"+key, payID); err != nil {
		t.Fatalf("前单驳回后应允许重新插入退保: %v", err)
	}
}
