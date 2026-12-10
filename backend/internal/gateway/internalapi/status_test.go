package internalapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	_ "modernc.org/sqlite"

	"wattharbor/internal/gateway/session"
	"wattharbor/internal/platform/metrics"
	"wattharbor/internal/platform/server"
)

func setupStatusTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ddls := []string{
		`CREATE TABLE vendor (id INTEGER PRIMARY KEY, vendor_name TEXT NOT NULL, status TEXT NOT NULL, deleted_at DATETIME NULL)`,
		`CREATE TABLE device (id INTEGER PRIMARY KEY, device_id TEXT NOT NULL, vendor_id INTEGER NOT NULL, station_id INTEGER NULL, status TEXT NOT NULL, last_seen_at DATETIME NULL, last_heartbeat_at DATETIME NULL, signal_strength INTEGER NULL, signal_at DATETIME NULL, deleted_at DATETIME NULL)`,
		`CREATE TABLE device_port (id INTEGER PRIMARY KEY, port_code TEXT NOT NULL, device_id TEXT NOT NULL, port_no INTEGER NOT NULL, status TEXT NOT NULL, current_order_id TEXT NULL, reported_status INTEGER NULL, reported_status_at DATETIME NULL, deleted_at DATETIME NULL)`,
	}
	for _, ddl := range ddls {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatalf("建表失败: %v", err)
		}
	}
	return db
}

func callStatusEndpoint[T any](t *testing.T, app *laravel.App, path string) T {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("请求 %s 返回状态 %d body=%s", path, rec.Code, rec.Body.String())
	}
	var env struct {
		Code int `json:"code"`
		Data T   `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解码 %s 失败: %v body=%s", path, err, rec.Body.String())
	}
	if env.Code != 0 {
		t.Fatalf("请求 %s 业务码异常: %d body=%s", path, env.Code, rec.Body.String())
	}
	return env.Data
}

func TestOfflineStatusPagesCoverSnapshotLargerThanResponseLimit(t *testing.T) {
	sqlDB := setupStatusTestDB(t)
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	registry := session.NewRegistryWithClock(func() time.Time { return now })
	app := newStatusTestApp(t, sqlDB, registry, func() time.Time { return now })
	now = now.Add(10 * time.Minute)
	if _, err := sqlDB.Exec(`INSERT INTO vendor (id,vendor_name,status) VALUES (1,'测试厂商','enabled')`); err != nil {
		t.Fatal(err)
	}
	const total = 19000
	if _, err := sqlDB.Exec(`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<?)
		INSERT INTO device (id,device_id,vendor_id,status,last_seen_at)
		SELECT i,printf('D-%056d',i),1,'enabled',? FROM seq`, total, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	const endpoint = "/api/v1/internal/device-offline-status"
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, endpoint, nil))
	if rec.Code != 200 || rec.Body.Len() <= 2<<20 {
		t.Fatalf("基准快照应超过 2 MiB，实际 HTTP %d，大小 %d", rec.Code, rec.Body.Len())
	}
	const limit = 256
	path := fmt.Sprintf("%s?page_size=%d", endpoint, limit)
	seen := make(map[string]bool, total)
	for page := 0; ; page++ {
		reply := callStatusEndpoint[offlineStatusReply](t, app, path)
		if reply.ThroughID == nil || *reply.ThroughID != total || !reply.Ready ||
			reply.GraceSecs != 180 || !reply.CheckedAt.Equal(now) || len(reply.OfflineDevices) > limit {
			t.Fatalf("第 %d 页的水位、宽限期或规模不符", page+1)
		}
		for _, device := range reply.OfflineDevices {
			if seen[device.DeviceID] || device.OfflineSecs != 3600 {
				t.Fatalf("设备重复或离线时长异常: %+v", device)
			}
			seen[device.DeviceID] = true
		}
		if reply.NextAfterID == nil {
			break
		}
		path = fmt.Sprintf("%s?page_size=%d&after_id=%d&through_id=%d", endpoint, limit, *reply.NextAfterID, *reply.ThroughID)
	}
	if len(seen) != total {
		t.Fatalf("期望收齐 %d 个设备，实际 %d", total, len(seen))
	}

	// 第一页完成后下一页上的设备断连，宽限期使用断连时刻；随后连接恢复会出现在同一页。
	nextDevice := fmt.Sprintf("D-%056d", limit+1)
	registry.Attach(context.Background(), nextDevice, [6]byte{1})
	registry.Detach(nextDevice, [6]byte{1})
	path = fmt.Sprintf("%s?page_size=1&after_id=%d&through_id=%d", endpoint, limit, total)
	beforeGrace := callStatusEndpoint[offlineStatusReply](t, app, path)
	if len(beforeGrace.OfflineDevices) != 0 || len(beforeGrace.OnlineDeviceIDs) != 0 {
		t.Fatalf("宽限期内不应报告断连: %+v", beforeGrace)
	}
	now = now.Add(3 * time.Minute)
	offline := callStatusEndpoint[offlineStatusReply](t, app, path)
	if len(offline.OfflineDevices) != 1 || offline.OfflineDevices[0].OfflineSecs != 180 {
		t.Fatalf("宽限结束后应报告断连: %+v", offline)
	}
	registry.Attach(context.Background(), nextDevice, [6]byte{2})
	online := callStatusEndpoint[offlineStatusReply](t, app, path)
	if len(online.OnlineDeviceIDs) != 1 || online.OnlineDeviceIDs[0] != nextDevice || len(online.OfflineDevices) != 0 {
		t.Fatalf("重新连接的设备应恢复在线: %+v", online)
	}
	if _, err := sqlDB.Exec("UPDATE vendor SET status='disabled' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	online = callStatusEndpoint[offlineStatusReply](t, app, path)
	if len(online.OnlineDeviceIDs) != 1 || online.OnlineDeviceIDs[0] != nextDevice {
		t.Fatalf("厂商停用后仍应保留既有连接的恢复事实: %+v", online)
	}
	registry.Detach(nextDevice, [6]byte{2})
	now = now.Add(3 * time.Minute)
	if disabled := callStatusEndpoint[offlineStatusReply](t, app, path); len(disabled.OfflineDevices) != 0 {
		t.Fatalf("厂商停用的设备不应触发离线告警: %+v", disabled)
	}
}

func newStatusTestApp(t *testing.T, db *sql.DB, reg *session.Registry, now func() time.Time) *laravel.App {
	t.Helper()
	collector, err := metrics.New("gateway", "0.1.0-test", nil)
	if err != nil {
		t.Fatalf("创建指标收集器失败: %v", err)
	}
	env := config.NewEnv(map[string]string{
		"APP_ENV":     "testing",
		"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"LOG_CHANNEL": "stderr",
	})
	app, err := server.NewApp(server.AppOptions{
		Env:       env,
		Collector: collector,
		BareRoutes: func(route *routing.Router, _ *config.Config) {
			internal := route.Prefix("/api/v1/internal")
			RegisterRoutes(internal, Deps{
				DB:           db,
				Registry:     reg,
				OfflineGrace: 3 * time.Minute,
				Now:          now,
			})
		},
	})
	if err != nil {
		t.Fatalf("构建测试应用失败: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	return app
}

func TestGatewayOnlineAndOfflineStatusEndpoints(t *testing.T) {
	db := setupStatusTestDB(t)
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	reg := session.NewRegistryWithClock(func() time.Time { return now })
	router := newStatusTestApp(t, db, reg, func() time.Time { return now })

	oldSeen := now.Add(-10 * time.Minute)
	recentSeen := now.Add(-5 * time.Second)
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{`INSERT INTO vendor (id, vendor_name, status) VALUES (1, '厂商A', 'enabled')`, nil},
		// DEV-ON: last_seen_at 很旧，但当前有活动 TCP 会话 -> 必须在线
		{`INSERT INTO device (id, device_id, vendor_id, station_id, status, last_seen_at, last_heartbeat_at) VALUES (1, 'DEV-ON', 1, 10, 'enabled', ?, ?)`, []any{oldSeen, oldSeen}},
		// DEV-OFF: last_seen_at 刚更新 5 秒，但没有活动 TCP 会话 -> 必须离线
		{`INSERT INTO device (id, device_id, vendor_id, station_id, status, last_seen_at, last_heartbeat_at) VALUES (2, 'DEV-OFF', 1, 10, 'enabled', ?, ?)`, []any{recentSeen, recentSeen}},
		// DEV-UNSEEN: 从未上线（last_seen_at NULL）-> 不触发离线告警
		{`INSERT INTO device (id, device_id, vendor_id, station_id, status, last_seen_at) VALUES (3, 'DEV-UNSEEN', 1, 10, 'enabled', NULL)`, nil},
		// DEV-DISABLED: 已禁用但有历史心跳 -> 不触发离线告警
		{`INSERT INTO device (id, device_id, vendor_id, station_id, status, last_seen_at) VALUES (4, 'DEV-DISABLED', 1, 10, 'disabled', ?)`, []any{oldSeen}},
		{`INSERT INTO device_port (id, port_code, device_id, port_no, status) VALUES (1, 'P-ON-1', 'DEV-ON', 1, 'idle'), (2, 'P-OFF-1', 'DEV-OFF', 1, 'idle')`, nil},
	} {
		if _, err := db.Exec(stmt.q, stmt.args...); err != nil {
			t.Fatalf("写入夹具失败: %v", err)
		}
	}

	reg.Attach(context.Background(), "DEV-ON", [6]byte{1})

	// 1. 扫码解析严格依据 Registry.Connected
	scanOn := callStatusEndpoint[scanReply](t, router, "/api/v1/internal/scan/resolve?code=P-ON-1")
	if scanOn.Port == nil || !scanOn.Port.Online || !scanOn.Port.Available {
		t.Fatalf("有活动会话设备应判在线可用: %+v", scanOn)
	}
	scanOff := callStatusEndpoint[scanReply](t, router, "/api/v1/internal/scan/resolve?code=P-OFF-1")
	if scanOff.Port == nil || scanOff.Port.Online || scanOff.Port.Available {
		t.Fatalf("无活动会话设备即使刚写过 last_seen_at 也必须判离线: %+v", scanOff)
	}

	// 2. device-summaries 返回 online 字段且与 available_port_count 一致
	sums := callStatusEndpoint[struct {
		Items []deviceSummaryReply `json:"items"`
	}](t, router, "/api/v1/internal/device-summaries?device_id=DEV-ON&device_id=DEV-OFF")
	if len(sums.Items) != 2 {
		t.Fatalf("device-summaries 条数 = %d, want 2", len(sums.Items))
	}
	byID := map[string]deviceSummaryReply{}
	for _, it := range sums.Items {
		byID[it.DeviceID] = it
	}
	if !byID["DEV-ON"].Online || byID["DEV-ON"].AvailablePortCount != 1 {
		t.Fatalf("DEV-ON 摘要异常: %+v", byID["DEV-ON"])
	}
	if byID["DEV-OFF"].Online || byID["DEV-OFF"].AvailablePortCount != 0 {
		t.Fatalf("DEV-OFF 摘要异常: %+v", byID["DEV-OFF"])
	}

	// 3. online-devices 返回在线快照
	onlineReply := callStatusEndpoint[onlineDevicesReply](t, router, "/api/v1/internal/online-devices")
	if len(onlineReply.DeviceIDs) != 1 || onlineReply.DeviceIDs[0] != "DEV-ON" {
		t.Fatalf("online-devices = %v, want [DEV-ON]", onlineReply.DeviceIDs)
	}

	// 4. 启动不足 3 分钟时 ready=false 且不上报离线候选，但返回 online_device_ids
	stBeforeReady := callStatusEndpoint[offlineStatusReply](t, router, "/api/v1/internal/device-offline-status")
	if stBeforeReady.Ready || len(stBeforeReady.OfflineDevices) != 0 || len(stBeforeReady.OnlineDeviceIDs) != 1 {
		t.Fatalf("启动保护期内离线状态异常: %+v", stBeforeReady)
	}

	// DEV-OFF-RECENT 建连再断连，记录断连时间戳
	reg.Attach(context.Background(), "DEV-OFF", [6]byte{2})
	now = now.Add(2 * time.Minute)
	reg.Detach("DEV-OFF", [6]byte{2})

	// 推进到启动满 3 分钟后：DEV-OFF 刚断连 1 分钟，不足 3 分钟宽限期，不应上报
	now = now.Add(1 * time.Minute)
	stWithinGrace := callStatusEndpoint[offlineStatusReply](t, router, "/api/v1/internal/device-offline-status")
	if !stWithinGrace.Ready || len(stWithinGrace.OfflineDevices) != 0 {
		t.Fatalf("宽限期内不应上报离线: %+v", stWithinGrace)
	}

	// 再推进 2 分钟：DEV-OFF 断连满 3 分钟，应上报；DEV-UNSEEN 与 DEV-DISABLED 均不上报
	now = now.Add(2 * time.Minute)
	stOffline := callStatusEndpoint[offlineStatusReply](t, router, "/api/v1/internal/device-offline-status")
	if len(stOffline.OfflineDevices) != 1 || stOffline.OfflineDevices[0].DeviceID != "DEV-OFF" || stOffline.OfflineDevices[0].OfflineSecs != 180 {
		t.Fatalf("满宽限期后离线候选异常: %+v", stOffline)
	}

	// DEV-OFF 重新上线后立刻移出离线列表并出现在在线列表
	reg.Attach(context.Background(), "DEV-OFF", [6]byte{3})
	stRecovered := callStatusEndpoint[offlineStatusReply](t, router, "/api/v1/internal/device-offline-status")
	if len(stRecovered.OfflineDevices) != 0 || len(stRecovered.OnlineDeviceIDs) != 2 {
		t.Fatalf("重新上线后状态异常: %+v", stRecovered)
	}
}
