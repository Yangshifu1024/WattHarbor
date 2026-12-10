package alert

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.laravel.com/db"
	_ "modernc.org/sqlite"

	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

func setupAlertSyncDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ddls := []string{
		`CREATE TABLE device_meta (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			device_id TEXT NOT NULL,
			status TEXT NOT NULL,
			deleted_at DATETIME NULL
		)`,
		`CREATE TABLE alert_event (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			device_id TEXT NOT NULL,
			rule_id INTEGER NULL,
			severity TEXT NOT NULL,
			metric TEXT NOT NULL,
			value REAL NULL,
			threshold TEXT NULL,
			status TEXT NOT NULL,
			acked_by INTEGER NULL,
			acked_at DATETIME NULL,
			resolved_at DATETIME NULL,
			note TEXT NULL,
			event_id TEXT NULL,
			created_at DATETIME NOT NULL,
			recovery_marker INTEGER GENERATED ALWAYS AS (
				CASE WHEN rule_id IS NULL AND status IN ('active','acknowledged')
					AND event_id IS NOT NULL AND event_id<>'' AND
					(metric IN ('smoke','high_temperature','device_fault') OR SUBSTR(metric,1,11)='port_fault_')
					THEN 1 END
			) VIRTUAL
		)`,
	}
	for _, ddl := range ddls {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatalf("建表失败: %v", err)
		}
	}
	return db
}

type fakeAlertGateway struct {
	mu      sync.Mutex
	offline offlineStatusReply
}

func TestRecoveryPagesKeepEachWatermarkAndLeaveOfflineBudget(t *testing.T) {
	sqlDB := setupAlertSyncDB(t)
	ldb, err := mysql.WrapLaravelDB(sqlDB, ldbDriver())
	if err != nil {
		t.Fatal(err)
	}
	ctx := mysql.AttachContext(context.Background(), ldb)
	const deviceID = "DEV-RECOVERY"
	at := time.Date(2026, 9, 27, 1, 0, 0, 0, time.UTC)
	insert := func(index int, status, metric string) {
		t.Helper()
		if _, err := sqlDB.Exec(`INSERT INTO alert_event (device_id, severity, metric, status, event_id, created_at)
			VALUES (?,'warning',?,?,?,?)`, deviceID, metric, status, fmt.Sprintf("watermark-%d", index), at); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= recoverBatchLimit+2; i++ {
		insert(i, "active", "port_fault_1")
	}
	insert(100, "resolved", "port_fault_1")
	insert(101, "active", "device_offline")

	var mu sync.Mutex
	var seen []string
	var offlineCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload any
		switch r.URL.Path {
		case "/api/v1/internal/device-faults":
			payload = faultBatchReply{}
		case "/api/v1/internal/device-offline-status":
			mu.Lock()
			offlineCalls++
			mu.Unlock()
			payload = offlineStatusReply{}
		case "/api/v1/internal/devices/" + deviceID + "/latest-heartbeat":
			watermark := r.URL.Query().Get("after_key")
			mu.Lock()
			seen = append(seen, watermark)
			mu.Unlock()
			switch watermark {
			case "watermark-1":
				<-r.Context().Done()
				return
			case fmt.Sprintf("watermark-%d", recoverBatchLimit+2):
				later := at.Add(time.Minute)
				raw, err := json.Marshal(map[string]any{
					"Protocol": "dc589", "Type": "heartbeat", "DeviceID": deviceID,
					"ReceivedAt": later, "PortStates": []int{0},
				})
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				payload = heartbeatReply{Found: true, AfterReceivedAt: &at, ReceivedAt: &later, Payload: new(string(raw))}
			default:
				payload = heartbeatReply{}
			}
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": payload})
	}))
	defer server.Close()
	gateway, err := serviceclient.New(server.URL, "test-internal")
	if err != nil {
		t.Fatal(err)
	}
	syncer := New(sqlDB, gateway)
	checkWatermarks := func(from, to, offline int) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(seen) != to-from+1 || offlineCalls != offline {
			t.Fatalf("恢复请求和离线扫描次数不符: 请求=%v 离线=%d", seen, offlineCalls)
		}
		for i, key := range seen {
			if key != fmt.Sprintf("watermark-%d", from+i) {
				t.Fatalf("恢复使用了错误的告警水印: 请求=%v", seen)
			}
		}
		seen = nil
	}
	if _, err := syncer.Batch(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("超时恢复请求应报告错误，实际 %v", err)
	}
	checkWatermarks(1, recoverBatchLimit, 1)
	// 扫描期间到达的告警留到下一个循环，避免持续新增拖延旧告警的重试。
	insert(recoverBatchLimit+3, "active", "port_fault_1")
	if _, err := syncer.Batch(ctx); err != nil {
		t.Fatal(err)
	}
	checkWatermarks(recoverBatchLimit+1, recoverBatchLimit+2, 2)
	var status string
	if err := sqlDB.QueryRow(`SELECT status FROM alert_event WHERE event_id=?`,
		fmt.Sprintf("watermark-%d", recoverBatchLimit+2)).Scan(&status); err != nil || status != "auto_resolved" {
		t.Fatalf("后页的健康心跳应消警，状态 %q，错误 %v", status, err)
	}
	if _, err := syncer.Batch(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("新循环应重试过期的水印，实际 %v", err)
	}
	checkWatermarks(1, recoverBatchLimit, 3)
	if _, err := syncer.Batch(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != fmt.Sprintf("watermark-%d", recoverBatchLimit+1) ||
		seen[1] != fmt.Sprintf("watermark-%d", recoverBatchLimit+3) || offlineCalls != 4 {
		t.Fatalf("新循环应扫描新到达的告警并跳过已恢复事件: 请求=%v 离线=%d", seen, offlineCalls)
	}
}

func TestOfflinePagesAdvanceAndHonorPageWatermarks(t *testing.T) {
	sqlDB := setupAlertSyncDB(t)
	if _, err := sqlDB.Exec("INSERT INTO device_meta (device_id,status) VALUES ('DEV-A','enabled'),('DEV-B','enabled')"); err != nil {
		t.Fatal(err)
	}
	ldb, err := mysql.WrapLaravelDB(sqlDB, ldbDriver())
	if err != nil {
		t.Fatal(err)
	}
	ctx := mysql.AttachContext(context.Background(), ldb)
	at := time.Date(2026, 9, 27, 1, 0, 0, 0, time.UTC)
	offline := func(id string, checkedAt time.Time) []offlineDeviceReply {
		return []offlineDeviceReply{{DeviceID: id, OfflineSince: checkedAt.Add(-3 * time.Minute), OfflineSecs: 180}}
	}
	pages := []offlineStatusReply{
		{CheckedAt: at.Add(-time.Second), GraceSecs: 180, Ready: false, ThroughID: new(uint64(2)), NextAfterID: new(uint64(1))},
		{CheckedAt: at, GraceSecs: 180, Ready: true, ThroughID: new(uint64(2)), NextAfterID: new(uint64(1)), OfflineDevices: offline("DEV-A", at)},
		{CheckedAt: at, GraceSecs: 180, Ready: true, ThroughID: new(uint64(2)), NextAfterID: new(uint64(1)), OfflineDevices: offline("DEV-A", at)},
		{CheckedAt: at.Add(time.Second), GraceSecs: 180, Ready: true, ThroughID: new(uint64(2)), OfflineDevices: offline("DEV-B", at.Add(time.Second))},
		{CheckedAt: at.Add(-time.Second), GraceSecs: 180, Ready: true, ThroughID: new(uint64(2)), NextAfterID: new(uint64(1)), OnlineDeviceIDs: []string{"DEV-A"}},
		{CheckedAt: at.Add(2 * time.Second), GraceSecs: 180, Ready: true, ThroughID: new(uint64(2)), OnlineDeviceIDs: []string{"DEV-B"}},
		{CheckedAt: at.Add(3 * time.Second), GraceSecs: 180, Ready: true, ThroughID: new(uint64(2)), NextAfterID: new(uint64(1)), OnlineDeviceIDs: []string{"DEV-A"}},
	}
	var mu sync.Mutex
	index := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		query := r.URL.Query()
		toNext := index > 1 && index%2 == 1
		if index >= len(pages) || query.Get("page_size") != fmt.Sprint(offlinePageSize) ||
			(toNext && (query.Get("after_id") != "1" || query.Get("through_id") != "2")) ||
			(!toNext && (query.Has("after_id") || query.Has("through_id"))) {
			http.Error(w, "游标不匹配", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": pages[index]})
		index++
	}))
	defer server.Close()
	gateway, err := serviceclient.New(server.URL, "test-internal")
	if err != nil {
		t.Fatal(err)
	}
	syncer := New(sqlDB, gateway)
	if n, err := syncer.syncOfflineAlerts(ctx); err != nil || n != 0 || syncer.offlineAfterID != 0 {
		t.Fatalf("Gateway 尚未就绪时应保留首页，新增 %d，游标 %d，错误 %v", n, syncer.offlineAfterID, err)
	}
	if _, err := sqlDB.Exec(`CREATE TRIGGER reject_offline_fixture BEFORE INSERT ON alert_event
		BEGIN SELECT RAISE(ABORT, '离线夹具临时拒绝写入'); END`); err != nil {
		t.Fatal(err)
	}
	if n, err := syncer.syncOfflineAlerts(ctx); err == nil || n != 0 || syncer.offlineAfterID != 0 {
		t.Fatalf("当前页写入失败时应保留游标，新增 %d，游标 %d，错误 %v", n, syncer.offlineAfterID, err)
	}
	if _, err := sqlDB.Exec("DROP TRIGGER reject_offline_fixture"); err != nil {
		t.Fatal(err)
	}
	for i, wantCount := range []int{1, 1, 0, 0, 0} {
		n, err := syncer.syncOfflineAlerts(ctx)
		if err != nil || n != wantCount {
			t.Fatalf("离线扫描第 %d 页应新增 %d 条，实际 %d，错误 %v", i+1, wantCount, n, err)
		}
		if i == 2 {
			var active int
			if err := sqlDB.QueryRow("SELECT COUNT(*) FROM alert_event WHERE status='active'").Scan(&active); err != nil || active != 2 {
				t.Fatalf("过期水位不应消警，活动数 %d 错误 %v", active, err)
			}
		}
	}
	var resolved int
	if err := sqlDB.QueryRow("SELECT COUNT(*) FROM alert_event WHERE status='auto_resolved'").Scan(&resolved); err != nil || resolved != 2 {
		t.Fatalf("应按各自页面的在线事实恢复两条告警，实际 %d 错误 %v", resolved, err)
	}
}

func (f *fakeAlertGateway) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/internal/device-faults":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"reports": []any{}},
			})
		case "/api/v1/internal/device-offline-status":
			f.mu.Lock()
			payload := f.offline
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": payload,
			})
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestDeviceAlertEventValidateTime(t *testing.T) {
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	ev := &deviceAlertEvent{
		Protocol:   "dc589",
		DeviceID:   "dev-1",
		Type:       "fault",
		ReceivedAt: at,
	}
	if err := ev.validate("fault", "dev-1", at); err != nil {
		t.Fatalf("合法时间应通过: %v", err)
	}

	if err := ev.validate("fault", "dev-1", time.Time{}); err == nil {
		t.Fatal("零值证据时间应拒绝")
	}
	ev.ReceivedAt = time.Time{}
	if err := ev.validate("fault", "dev-1", at); err == nil {
		t.Fatal("零值接收时间应拒绝")
	}

	ev.ReceivedAt = at.Add(time.Millisecond)
	if err := ev.validate("fault", "dev-1", at); err == nil {
		t.Fatal("超出容差的时间应拒绝")
	}
	ev.ReceivedAt = at.Add(time.Millisecond - time.Nanosecond)
	if err := ev.validate("fault", "dev-1", at); err != nil {
		t.Fatalf("亚毫秒偏差应通过: %v", err)
	}
}

func TestSyncOfflineAlertsLifecycle(t *testing.T) {
	db := setupAlertSyncDB(t)
	for _, stmt := range []string{
		`INSERT INTO device_meta (device_id, status) VALUES ('DEV-1', 'enabled')`,
		`INSERT INTO device_meta (device_id, status) VALUES ('DEV-2', 'disabled')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("写入设备夹具失败: %v", err)
		}
	}

	t0 := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	fg := &fakeAlertGateway{}
	srv := fg.server()
	defer srv.Close()

	gw, err := serviceclient.New(srv.URL, "token")
	if err != nil {
		t.Fatalf("创建网关客户端失败: %v", err)
	}
	syncer := New(db, gw)
	ldb, err := mysql.WrapLaravelDB(db, ldbDriver())
	if err != nil {
		t.Fatalf("WrapLaravelDB 失败: %v", err)
	}
	ctx := mysql.AttachContext(context.Background(), ldb)

	// 1. Ready=false 时不创建离线告警，即便 offline_devices 中有内容
	fg.mu.Lock()
	fg.offline = offlineStatusReply{
		CheckedAt:       t0,
		GraceSecs:       180,
		Ready:           false,
		OfflineDevices:  []offlineDeviceReply{{DeviceID: "DEV-1", OfflineSince: t0.Add(-5 * time.Minute), OfflineSecs: 300}},
		OnlineDeviceIDs: []string{},
	}
	fg.mu.Unlock()
	if raised, err := syncer.Batch(ctx); err != nil || raised != 0 {
		t.Fatalf("Ready=false 不应新建离线告警: raised=%d err=%v", raised, err)
	}

	// 2. Ready=true 时为已启用设备 DEV-1 建警，跳过 disabled 的 DEV-2 与未登记设备 DEV-UNKNOWN
	fg.mu.Lock()
	fg.offline = offlineStatusReply{
		CheckedAt: t0.Add(time.Minute),
		GraceSecs: 180,
		Ready:     true,
		OfflineDevices: []offlineDeviceReply{
			{DeviceID: "DEV-1", OfflineSince: t0.Add(-4 * time.Minute), OfflineSecs: 300},
			{DeviceID: "DEV-2", OfflineSince: t0.Add(-4 * time.Minute), OfflineSecs: 300},
			{DeviceID: "DEV-UNKNOWN", OfflineSince: t0.Add(-4 * time.Minute), OfflineSecs: 300},
		},
		OnlineDeviceIDs: []string{},
	}
	fg.mu.Unlock()
	if raised, err := syncer.Batch(ctx); err != nil || raised != 1 {
		t.Fatalf("Ready=true 期望新建 1 条告警，实际 raised=%d err=%v", raised, err)
	}

	// 3. 幂等：重复同步或已确认（acknowledged）均不重复建警
	if raised, err := syncer.Batch(ctx); err != nil || raised != 0 {
		t.Fatalf("active 状态下不应重复建警: raised=%d err=%v", raised, err)
	}
	if _, err := db.Exec(`UPDATE alert_event SET status = 'acknowledged' WHERE device_id = 'DEV-1' AND metric = 'device_offline'`); err != nil {
		t.Fatal(err)
	}
	if raised, err := syncer.Batch(ctx); err != nil || raised != 0 {
		t.Fatalf("acknowledged 状态下不应重复建警: raised=%d err=%v", raised, err)
	}

	// 4. Ready=false 但设备在 online_device_ids 中时仍可自动销警恢复
	recoverAt := t0.Add(2 * time.Minute)
	fg.mu.Lock()
	fg.offline = offlineStatusReply{
		CheckedAt:       recoverAt,
		GraceSecs:       180,
		Ready:           false,
		OfflineDevices:  []offlineDeviceReply{},
		OnlineDeviceIDs: []string{"DEV-1"},
	}
	fg.mu.Unlock()
	if raised, err := syncer.Batch(ctx); err != nil || raised != 0 {
		t.Fatalf("恢复同步失败: raised=%d err=%v", raised, err)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM alert_event WHERE device_id = 'DEV-1' AND metric = 'device_offline'`).Scan(&status); err != nil || status != "auto_resolved" {
		t.Fatalf("重新上线后应变为 auto_resolved，实际 status=%q err=%v", status, err)
	}

	// 5. 若离线时间早于上次恢复时间，不重复建警；晚于/等于上次恢复时间再次断线则新建第二条告警
	fg.mu.Lock()
	fg.offline = offlineStatusReply{
		CheckedAt:       t0.Add(3 * time.Minute),
		GraceSecs:       180,
		Ready:           true,
		OfflineDevices:  []offlineDeviceReply{{DeviceID: "DEV-1", OfflineSince: recoverAt.Add(-time.Second), OfflineSecs: 200}},
		OnlineDeviceIDs: []string{},
	}
	fg.mu.Unlock()
	if raised, err := syncer.Batch(ctx); err != nil || raised != 0 {
		t.Fatalf("早于上次恢复时间的旧离线事件不应建警: raised=%d err=%v", raised, err)
	}

	fg.mu.Lock()
	fg.offline = offlineStatusReply{
		CheckedAt:       t0.Add(6 * time.Minute),
		GraceSecs:       180,
		Ready:           true,
		OfflineDevices:  []offlineDeviceReply{{DeviceID: "DEV-1", OfflineSince: recoverAt.Add(time.Minute), OfflineSecs: 180}},
		OnlineDeviceIDs: []string{},
	}
	fg.mu.Unlock()
	if raised, err := syncer.Batch(ctx); err != nil || raised != 1 {
		t.Fatalf("再次断线应新建告警: raised=%d err=%v", raised, err)
	}

	// 6. 设备被禁用后，已有未恢复离线告警自动恢复
	if _, err := db.Exec(`UPDATE device_meta SET status = 'disabled' WHERE device_id = 'DEV-1'`); err != nil {
		t.Fatal(err)
	}
	fg.mu.Lock()
	fg.offline = offlineStatusReply{
		CheckedAt:       t0.Add(7 * time.Minute),
		GraceSecs:       180,
		Ready:           true,
		OfflineDevices:  []offlineDeviceReply{},
		OnlineDeviceIDs: []string{},
	}
	fg.mu.Unlock()
	if raised, err := syncer.Batch(ctx); err != nil || raised != 0 {
		t.Fatalf("禁用设备自动恢复同步失败: raised=%d err=%v", raised, err)
	}
	var activeCnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM alert_event WHERE device_id = 'DEV-1' AND metric = 'device_offline' AND status IN ('active', 'acknowledged')`).Scan(&activeCnt); err != nil || activeCnt != 0 {
		t.Fatalf("禁用后未恢复离线告警应清零，实际 activeCnt=%d err=%v", activeCnt, err)
	}
}

func ldbDriver() db.Dialect { return db.SQLite }
