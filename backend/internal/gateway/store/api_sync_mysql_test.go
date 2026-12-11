package store_test

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"wattharbor/internal/gateway/store"
	"wattharbor/internal/platform/mysql"
)

func TestStartCommandQueriesMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := mysql.Connect(ctx, dsn, mysql.DefaultPoolLimits(), mysql.IsolationRepeatableRead)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })

	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatal(err)
	}
	baseOrderID := uint64(9_000_000_000_000) + uint64(binary.BigEndian.Uint32(buf[:]))
	pendingOrderID := baseOrderID
	ackedOrderID := baseOrderID + 1

	pendingCmdID := uuid.NewString()
	pendingStopID := uuid.NewString()
	pendingOrderNo := "SYNC_TEST_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]

	ackedCmdID := uuid.NewString()
	ackedStopID := uuid.NewString()
	ackedOrderNo := "SYNC_TEST_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	ackAt := time.Date(2026, 12, 11, 9, 30, 0, 123_000_000, time.UTC)

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if _, err := pool.ExecContext(
			cleanupCtx,
			"DELETE FROM charge_command WHERE command_id IN (?, ?)",
			pendingCmdID, ackedCmdID,
		); err != nil {
			t.Errorf("清理测试夹具失败: %v", err)
		}
		var remaining int64
		if err := pool.QueryRowContext(
			cleanupCtx,
			"SELECT COUNT(*) FROM charge_command WHERE command_id IN (?, ?)",
			pendingCmdID, ackedCmdID,
		).Scan(&remaining); err != nil {
			t.Errorf("校验测试夹具残留失败: %v", err)
		} else if remaining != 0 {
			t.Errorf("测试夹具仍有残留行: %d", remaining)
		}
	})

	const insertSQL = `INSERT INTO charge_command (
		command_id, stop_command_id, charge_order_id, payment_order_id, order_no,
		user_id, device_id, port_no, port_code, port_id, status, result_reported, result_code, ack_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	if _, err := pool.ExecContext(
		ctx, insertSQL,
		pendingCmdID, pendingStopID, pendingOrderID, uint64(1001), pendingOrderNo,
		uint64(2001), "DEV-SYNC-TEST", uint8(1), "PORT-SYNC-TEST-1", nil, "pending", false, nil, nil,
	); err != nil {
		t.Fatalf("写入 pending 测试命令失败: %v", err)
	}
	if _, err := pool.ExecContext(
		ctx, insertSQL,
		ackedCmdID, ackedStopID, ackedOrderID, uint64(1002), ackedOrderNo,
		uint64(2002), "DEV-SYNC-TEST", uint8(2), "PORT-SYNC-TEST-2", uint64(42), "acked", false, uint8(0), ackAt,
	); err != nil {
		t.Fatalf("写入 acked 测试命令失败: %v", err)
	}

	pendingGot, err := store.StartCommandByOrder(ctx, pool, pendingOrderID)
	if err != nil {
		t.Fatalf("读取 pending 启动命令失败: %v", err)
	}
	if pendingGot.CommandID != pendingCmdID || pendingGot.StopCommandID != pendingStopID ||
		pendingGot.ChargeOrderID != pendingOrderID || pendingGot.OrderNo != pendingOrderNo ||
		pendingGot.DeviceID != "DEV-SYNC-TEST" || pendingGot.PortNo != 1 ||
		pendingGot.PortID != nil || pendingGot.Status != "pending" ||
		pendingGot.ResultCode != nil || pendingGot.AckAt != nil {
		t.Fatalf("pending 启动命令扫描结果异常: %+v", pendingGot)
	}

	assertAcked := func(label string, got store.StartCommandEntity) {
		t.Helper()
		if got.CommandID != ackedCmdID || got.StopCommandID != ackedStopID ||
			got.ChargeOrderID != ackedOrderID || got.OrderNo != ackedOrderNo ||
			got.DeviceID != "DEV-SYNC-TEST" || got.PortNo != 2 ||
			got.PortID == nil || *got.PortID != 42 || got.Status != "acked" ||
			got.ResultCode == nil || *got.ResultCode != 0 ||
			got.AckAt == nil || !got.AckAt.Equal(ackAt) {
			t.Fatalf("%s 扫描结果异常: %+v", label, got)
		}
	}

	ackedGot, err := store.StartCommandByOrder(ctx, pool, ackedOrderID)
	if err != nil {
		t.Fatalf("按订单读取 acked 启动命令失败: %v", err)
	}
	assertAcked("StartCommandByOrder", ackedGot)

	unreported, err := store.ListUnreportedStartResults(ctx, pool, ackedCmdID)
	if err != nil {
		t.Fatalf("查询未上报启动回执失败: %v", err)
	}
	if len(unreported) != 1 {
		t.Fatalf("期望命中 1 条未上报回执，实际 %d: %+v", len(unreported), unreported)
	}
	assertAcked("ListUnreportedStartResults", unreported[0])
}
