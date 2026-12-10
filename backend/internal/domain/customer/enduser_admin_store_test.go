package customer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

func TestPaymentOrderReplyJSONContract(t *testing.T) {
	paidAt := time.Date(2026, 12, 10, 3, 4, 5, 0, time.UTC)
	createdAt := time.Date(2026, 12, 10, 3, 4, 0, 0, time.UTC)
	raw, err := json.Marshal(PaymentOrderReply{
		PaymentOrderID: 1001,
		OrderNo:        "P202612100001",
		UserID:         "918507155613548544",
		BizType:        "wallet_recharge",
		PayMethod:      "wechat",
		Status:         "partial_refunded",
		PaymentStatus:  "partial_refunded",
		TotalCents:     5000,
		PaidCents:      5000,
		RefundedCents:  1000,
		PaidAt:         &paidAt,
		CreatedAt:      createdAt,
	})
	if err != nil {
		t.Fatalf("序列化 PaymentOrderReply 失败: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("反序列化 PaymentOrderReply 失败: %v", err)
	}
	expectedKeys := []string{
		"payment_order_id",
		"order_no",
		"user_id",
		"biz_type",
		"pay_method",
		"status",
		"payment_status",
		"total_cents",
		"paid_cents",
		"refunded_cents",
		"paid_at",
		"created_at",
	}
	if len(got) != len(expectedKeys) {
		t.Fatalf("PaymentOrderReply JSON 键数量不符: got=%d want=%d raw=%s", len(got), len(expectedKeys), string(raw))
	}
	for _, key := range expectedKeys {
		if _, ok := got[key]; !ok {
			t.Fatalf("PaymentOrderReply JSON 缺少键 %q: %s", key, string(raw))
		}
	}
	if got["user_id"] != "918507155613548544" {
		t.Fatalf("user_id 必须为十进制字符串，实际=%#v", got["user_id"])
	}
}

func TestListAdminRechargesIntegration(t *testing.T) {
	mysqlURL := os.Getenv("TEST_MYSQL_URL")
	if mysqlURL == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过用户余额记录真库集成测试")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sqlDB, err := mysql.Connect(ctx, mysqlURL, mysql.DefaultPoolLimits(), mysql.IsolationRepeatableRead)
	if err != nil {
		t.Fatalf("连接测试 MySQL 失败: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	const (
		activeUserID  uint64 = 918507155613548591
		deletedUserID uint64 = 918507155613548592
		missingUserID uint64 = 918507155613548599
	)
	orderIDs := []uint64{980001, 980002, 980003, 980004, 980005}
	baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		if _, err := sqlDB.ExecContext(
			cleanCtx,
			"DELETE FROM payment_order WHERE id IN (?, ?, ?, ?, ?)",
			orderIDs[0], orderIDs[1], orderIDs[2], orderIDs[3], orderIDs[4],
		); err != nil {
			t.Errorf("清理测试 payment_order 失败: %v", err)
		}
		if _, err := sqlDB.ExecContext(
			cleanCtx,
			"DELETE FROM user WHERE id IN (?, ?)",
			activeUserID, deletedUserID,
		); err != nil {
			t.Errorf("清理测试 user 失败: %v", err)
		}
		var leftoverOrders, leftoverUsers int
		if err := sqlDB.QueryRowContext(
			cleanCtx,
			"SELECT COUNT(*) FROM payment_order WHERE id IN (?, ?, ?, ?, ?)",
			orderIDs[0], orderIDs[1], orderIDs[2], orderIDs[3], orderIDs[4],
		).Scan(&leftoverOrders); err != nil || leftoverOrders != 0 {
			t.Errorf("payment_order 夹具残留检查失败: count=%d err=%v", leftoverOrders, err)
		}
		if err := sqlDB.QueryRowContext(
			cleanCtx,
			"SELECT COUNT(*) FROM user WHERE id IN (?, ?)",
			activeUserID, deletedUserID,
		).Scan(&leftoverUsers); err != nil || leftoverUsers != 0 {
			t.Errorf("user 夹具残留检查失败: count=%d err=%v", leftoverUsers, err)
		}
	})

	if _, err := sqlDB.ExecContext(
		ctx,
		`INSERT INTO user (id, openid, nickname, status, first_seen_at, created_at, updated_at)
		 VALUES (?, ?, ?, 'active', ?, ?, ?)`,
		activeUserID, []byte("openid_recharges_active_918507"), "充值测试用户", baseTime, baseTime, baseTime,
	); err != nil {
		t.Fatalf("插入活跃测试用户失败: %v", err)
	}
	if _, err := sqlDB.ExecContext(
		ctx,
		`INSERT INTO user (id, openid, nickname, status, first_seen_at, created_at, updated_at, deleted_at)
		 VALUES (?, ?, ?, 'active', ?, ?, ?, ?)`,
		deletedUserID, []byte("openid_recharges_deleted_918507"), "已删测试用户", baseTime, baseTime, baseTime, baseTime,
	); err != nil {
		t.Fatalf("插入软删测试用户失败: %v", err)
	}

	type orderFixture struct {
		id            uint64
		orderNo       string
		bizType       string
		bizID         uint64
		payMethod     string
		status        string
		totalCents    int64
		paidCents     int64
		refundedCents int64
		paidAt        *time.Time
		createdAt     time.Time
	}
	paidAt1 := baseTime.Add(1 * time.Minute)
	paidAt2 := baseTime.Add(2 * time.Minute)
	paidAt3 := baseTime.Add(3 * time.Minute)
	fixtures := []orderFixture{
		{orderIDs[0], "PRECH_TEST_001", "wallet_recharge", 101, "wechat", "initiated", 2000, 0, 0, nil, baseTime.Add(1 * time.Minute)},
		{orderIDs[1], "PRECH_TEST_002", "wallet_recharge", 102, "wechat", "paid", 5000, 5000, 0, &paidAt1, baseTime.Add(2 * time.Minute)},
		{orderIDs[2], "PRECH_TEST_003", "wallet_recharge", 103, "wechat", "partial_refunded", 3000, 3000, 1000, &paidAt2, baseTime.Add(3 * time.Minute)},
		{orderIDs[3], "PRECH_TEST_004", "wallet_recharge", 104, "wechat", "refunded", 4000, 4000, 4000, &paidAt3, baseTime.Add(4 * time.Minute)},
		// 充电支付单作为对照，确认不会混入余额充值记录。
		{orderIDs[4], "PCHG_TEST_005", "charge", 105, "balance", "paid", 1500, 1500, 0, &paidAt3, baseTime.Add(5 * time.Minute)},
	}
	for _, f := range fixtures {
		if _, err := sqlDB.ExecContext(
			ctx,
			`INSERT INTO payment_order (
				id, order_no, biz_type, biz_id, user_id, pay_method,
				total_cents, paid_cents, refunded_cents, status, paid_at, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			f.id, f.orderNo, f.bizType, f.bizID, activeUserID, f.payMethod,
			f.totalCents, f.paidCents, f.refundedCents, f.status, f.paidAt, f.createdAt, f.createdAt,
		); err != nil {
			t.Fatalf("插入测试 payment_order %s 失败: %v", f.orderNo, err)
		}
	}

	if _, _, err := ListAdminRecharges(ctx, sqlDB, missingUserID, paging.Page{Number: 1, Size: 20}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("不存在用户期望 sql.ErrNoRows，实际 err=%v", err)
	}
	if _, _, err := ListAdminRecharges(ctx, sqlDB, deletedUserID, paging.Page{Number: 1, Size: 20}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("已软删除用户期望 sql.ErrNoRows，实际 err=%v", err)
	}

	items, total, err := ListAdminRecharges(ctx, sqlDB, activeUserID, paging.Page{Number: 1, Size: 20})
	if err != nil {
		t.Fatalf("ListAdminRecharges 查询失败: %v", err)
	}
	if total != 4 || len(items) != 4 {
		t.Fatalf("期望返回 4 笔充值单，实际 total=%d len=%d", total, len(items))
	}

	wantOrderNos := []string{"PRECH_TEST_004", "PRECH_TEST_003", "PRECH_TEST_002", "PRECH_TEST_001"}
	wantPayStatuses := []string{"refunded", "partial_refunded", "paid", "pending"}
	for i, item := range items {
		if item.OrderNo != wantOrderNos[i] {
			t.Fatalf("第 %d 条订单号不符: got=%q want=%q", i, item.OrderNo, wantOrderNos[i])
		}
		if item.UserID != "918507155613548591" || item.BizType != "wallet_recharge" || item.PayMethod != "wechat" {
			t.Fatalf("第 %d 条基础字段不符: %+v", i, item)
		}
		if item.PaymentStatus != wantPayStatuses[i] {
			t.Fatalf("第 %d 条衍生 payment_status 不符: got=%q want=%q", i, item.PaymentStatus, wantPayStatuses[i])
		}
	}
	if items[3].PaidAt != nil {
		t.Fatalf("未支付订单 PaidAt 应为 nil，实际=%v", items[3].PaidAt)
	}
	if items[0].PaidAt == nil || items[0].PaidAt.Location() != time.UTC {
		t.Fatalf("已支付订单 PaidAt 应为 UTC 时间，实际=%v", items[0].PaidAt)
	}
}
