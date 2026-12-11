package station

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.laravel.com/db"
	_ "modernc.org/sqlite"

	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

func TestAdminStoreCRUDAndScope(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	if _, err := sqlDB.Exec(`
		CREATE TABLE station (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL,
			address TEXT NULL,
			longitude REAL NOT NULL,
			latitude REAL NOT NULL,
			status TEXT NOT NULL,
			insurance_enabled INTEGER NOT NULL DEFAULT 1,
			contact_phone TEXT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			deleted_at DATETIME NULL
		);
		CREATE TABLE admin_data_scope (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			admin_user_id INTEGER NOT NULL,
			scope_type TEXT NOT NULL,
			scope_id INTEGER NOT NULL
		);
		CREATE TABLE device_meta (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			station_id INTEGER NOT NULL,
			device_id TEXT NOT NULL,
			status TEXT NOT NULL,
			deleted_at DATETIME NULL
		);
	`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	ldb, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatalf("WrapLaravelDB 失败: %v", err)
	}
	ctx := mysql.AttachContext(context.Background(), ldb)

	addr := "虹桥路100%号"
	phone := "13800138000"
	id1, err := InsertAdminCtx(ctx, AdminEntity{
		Name:         "示范站A",
		Address:      &addr,
		Longitude:    121.4737,
		Latitude:     31.2304,
		Status:       "active",
		ContactPhone: &phone,
	})
	if err != nil || id1 == 0 {
		t.Fatalf("InsertAdminCtx 失败: id=%d err=%v", id1, err)
	}
	id2, err := InsertAdminCtx(ctx, AdminEntity{
		Name:      "备用站B",
		Longitude: 121.5,
		Latitude:  31.3,
		Status:    "disabled",
	})
	if err != nil || id2 == 0 {
		t.Fatalf("InsertAdminCtx 2 失败: id=%d err=%v", id2, err)
	}

	got, err := FindAdmin(context.Background(), sqlDB, id1, false)
	if err != nil || got.Name != "示范站A" || got.Address == nil || *got.Address != addr {
		t.Fatalf("FindAdmin 失败: got=%+v err=%v", got, err)
	}

	if _, err := FindAdminCtx(ctx, 9999, false); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("不存在的站点应匹配 sql.ErrNoRows, got=%v", err)
	}

	got.Name = "示范站A-更新"
	if err := UpdateAdminCtx(ctx, got); err != nil {
		t.Fatalf("UpdateAdminCtx 失败: %v", err)
	}
	updated, err := FindAdminCtx(ctx, id1, false)
	if err != nil || updated.Name != "示范站A-更新" {
		t.Fatalf("UpdateAdminCtx 未生效: got=%+v err=%v", updated, err)
	}

	if _, err := sqlDB.Exec(`INSERT INTO admin_data_scope (admin_user_id, scope_type, scope_id) VALUES (5, 'station', ?)`, id1); err != nil {
		t.Fatal(err)
	}
	ds, err := scope.ReadCtx(ctx, 5)
	if err != nil {
		t.Fatalf("scope.ReadCtx 失败: %v", err)
	}

	items, total, err := ListAdmin(context.Background(), sqlDB, AdminListRequest{
		Scope:   ds,
		Status:  "active",
		Keyword: "100%",
		Limit:   10,
		Offset:  0,
	})
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != id1 {
		t.Fatalf("ListAdmin 过滤失败: items=%+v total=%d err=%v", items, total, err)
	}

	if _, err := sqlDB.Exec(`INSERT INTO device_meta (station_id, device_id, status) VALUES (?, 'DEV-1', 'enabled'), (?, 'DEV-2', 'retired')`, id1, id1); err != nil {
		t.Fatal(err)
	}
	devs, err := loadStationDevices(ctx, []uint64{id1})
	if err != nil || len(devs) != 1 || devs[0].DeviceID != "DEV-1" {
		t.Fatalf("loadStationDevices 失败: devs=%+v err=%v", devs, err)
	}

	nearby, err := ListNearby(context.Background(), sqlDB, nil, "page=1&page_size=10")
	if err != nil || len(nearby.Items) != 1 || nearby.Items[0].ID != id1 {
		t.Fatalf("ListNearby 失败: nearby=%+v err=%v", nearby, err)
	}
}

func TestBuildRuntimeViewsUsesGatewayOnlineFlag(t *testing.T) {
	recent := time.Now().UTC().Add(-10 * time.Second)
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/internal/device-summaries" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"items": []map[string]any{
					{
						"device_id":            "DEV-RECENT-OFF",
						"online":               false,
						"last_heartbeat_at":    recent.Format(time.RFC3339),
						"available_port_count": 0,
						"ports":                []map[string]any{{"port_no": 1, "status_code": 0}},
					},
					{
						"device_id":            "DEV-NOHB-ON",
						"online":               true,
						"available_port_count": 2,
						"ports":                []map[string]any{{"port_no": 1, "status_code": 0}, {"port_no": 2, "status_code": 0}},
					},
				},
			},
		})
	}))
	defer gwSrv.Close()

	gw, err := serviceclient.New(gwSrv.URL, "token")
	if err != nil {
		t.Fatalf("创建网关客户端失败: %v", err)
	}
	views := buildRuntimeViews(context.Background(), gw, []stationDeviceEntity{
		{StationID: 1, DeviceID: "DEV-RECENT-OFF", Status: "enabled"},
		{StationID: 1, DeviceID: "DEV-NOHB-ON", Status: "enabled"},
		{StationID: 1, DeviceID: "DEV-MISSING", Status: "enabled"},
	})
	if len(views) != 3 {
		t.Fatalf("views 长度 = %d, want 3", len(views))
	}
	if views[0].Online || !views[0].RuntimeAvailable || views[0].LastHeartbeatAt == nil {
		t.Fatalf("有近期心跳但网关判离线时必须离线: %+v", views[0])
	}
	if !views[1].Online || !views[1].RuntimeAvailable || views[1].LastHeartbeatAt != nil {
		t.Fatalf("无心跳记录但网关判在线时必须在线: %+v", views[1])
	}
	if views[2].Online || views[2].RuntimeAvailable {
		t.Fatalf("网关未返回摘要时必须未知且离线: %+v", views[2])
	}
}
