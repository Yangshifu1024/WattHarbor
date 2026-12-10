package alert

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

func TestFaultWatermarkRequestDoesNotHoldAlertLockMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过告警事务真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := mysql.Connect(ctx, dsn, mysql.DefaultPoolLimits(), mysql.IsolationRepeatableRead)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	device, oldKey, newKey := "A81-"+uuid.NewString(), uuid.NewString(), uuid.NewString()
	at := time.Now().UTC().Truncate(time.Millisecond)
	res, err := pool.ExecContext(ctx, `INSERT INTO alert_event (device_id,metric,severity,status,event_id,created_at)
		VALUES (?, 'device_fault', 'warning', 'active', ?, ?)`, device, oldKey, at.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := pool.ExecContext(ctx, "DELETE FROM alert_event WHERE id=?", id); err != nil {
			t.Error(err)
		}
	}()
	checked := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		other, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		_, err := pool.ExecContext(other, "UPDATE alert_event SET status='acknowledged' WHERE id=?", id)
		checked <- err
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"after_received_at": at.Add(-time.Minute)}})
	}))
	defer srv.Close()
	gw, err := serviceclient.New(srv.URL, "test-internal")
	if err != nil {
		t.Fatal(err)
	}
	report, err := json.Marshal(map[string]any{"Protocol": "dc589", "DeviceID": device, "Type": "fault", "ReceivedAt": at, "Port": 0xff, "FaultCode": 1})
	if err != nil {
		t.Fatal(err)
	}
	added, err := New(pool, gw).record(ctx, &faultReport{ID: 1, EventKey: newKey, DeviceID: device, ReceivedAt: at, Payload: string(report)})
	if err != nil || added {
		t.Fatalf("重复故障应更新已有告警，新增=%t，错误 %v", added, err)
	}
	select {
	case err := <-checked:
		if err != nil {
			t.Fatalf("Gateway 等待时其他事务应能更新告警: %v", err)
		}
	default:
		t.Fatal("重复故障应查询 Gateway 的接收水位")
	}
	var key, status string
	if err := pool.QueryRowContext(ctx, "SELECT event_id,status FROM alert_event WHERE id=?", id).Scan(&key, &status); err != nil ||
		key != newKey || status != "acknowledged" {
		t.Fatalf("应保留并发确认并更新事件键，实际 %s %s，错误 %v", key, status, err)
	}

	// 持有告警锁时本轮必须放弃旧水位，下一轮重新读取后再决定是否处理。
	gate, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Rollback() }()
	if _, err := gate.ExecContext(ctx, "UPDATE alert_event SET note='并发更新' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	retryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		watermark := at.Add(-time.Second)
		if calls.Add(1) > 1 {
			watermark = at.Add(time.Second)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"after_received_at": watermark}})
	}))
	defer retryServer.Close()
	retryGateway, err := serviceclient.New(retryServer.URL, "test-internal")
	if err != nil {
		t.Fatal(err)
	}
	syncer := New(pool, retryGateway)
	next := &faultReport{ID: 2, EventKey: uuid.NewString(), DeviceID: device, ReceivedAt: at, Payload: string(report)}
	shortCtx, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	if added, err := syncer.record(shortCtx, next); added || !errors.Is(err, errFaultWatermarkChanged) {
		t.Fatalf("占锁时应立即要求重读水位，实际新增=%t 错误=%v", added, err)
	}
	if err := gate.Commit(); err != nil {
		t.Fatal(err)
	}
	if added, err := syncer.record(ctx, next); added || err != nil || calls.Load() != 2 {
		t.Fatalf("下轮应重新读取水位、忽略早于水位的报告，实际新增=%t 请求=%d 错误=%v", added, calls.Load(), err)
	}
	if err := pool.QueryRowContext(ctx, "SELECT event_id FROM alert_event WHERE id=?", id).Scan(&key); err != nil || key != newKey {
		t.Fatalf("旧水位不能改写事件键，实际 %s，错误 %v", key, err)
	}
}
