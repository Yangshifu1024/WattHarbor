package device

import (
	"context"
	"database/sql"
	"testing"

	"go.laravel.com/db"
	_ "modernc.org/sqlite"

	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/platform/mysql"
)

func TestListAdminOnlineFilter(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	if _, err := sqlDB.Exec(`
		CREATE TABLE station (
			id INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			deleted_at DATETIME NULL
		);
		CREATE TABLE device_meta (
			id INTEGER PRIMARY KEY,
			device_id TEXT NOT NULL,
			station_id INTEGER NULL,
			vendor_id INTEGER NULL,
			model TEXT NULL,
			serial_no TEXT NULL,
			status TEXT NOT NULL,
			warranty_until DATETIME NULL,
			tags_json TEXT NULL,
			updated_at DATETIME NOT NULL,
			charge_mode TEXT NOT NULL DEFAULT 'time',
			protocol_adapter TEXT NOT NULL DEFAULT 'dc589',
			deleted_at DATETIME NULL
		);
	`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	for _, stmt := range []string{
		`INSERT INTO station (id, name) VALUES (1, '站点1')`,
		`INSERT INTO device_meta (id, device_id, station_id, vendor_id, status, updated_at) VALUES (1, 'DEV-1', 1, 1, 'enabled', '2026-12-10 00:00:00')`,
		`INSERT INTO device_meta (id, device_id, station_id, vendor_id, status, updated_at) VALUES (2, 'DEV-2', 1, 1, 'enabled', '2026-12-10 00:00:00')`,
		`INSERT INTO device_meta (id, device_id, station_id, vendor_id, status, updated_at) VALUES (3, 'DEV-3', 1, 1, 'disabled', '2026-12-10 00:00:00')`,
	} {
		if _, err := sqlDB.Exec(stmt); err != nil {
			t.Fatalf("写入夹具失败: %v", err)
		}
	}

	ldb, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatalf("WrapLaravelDB 失败: %v", err)
	}
	ctx := mysql.AttachContext(context.Background(), ldb)

	boolPtr := func(v bool) *bool { return &v }

	// 在线为空列表 -> 返回空切片与 0
	items, total, err := ListAdmin(ctx, sqlDB, AdminListRequest{
		Scope:           scope.DataScope{Unrestricted: true},
		OnlineFilter:    boolPtr(true),
		OnlineDeviceIDs: []string{},
		Limit:           20,
	})
	if err != nil || total != 0 || len(items) != 0 {
		t.Fatalf("在线为空时查询异常: items=%+v total=%d err=%v", items, total, err)
	}

	// 在线为 DEV-1, DEV-3
	items, total, err = ListAdmin(ctx, sqlDB, AdminListRequest{
		Scope:           scope.DataScope{Unrestricted: true},
		OnlineFilter:    boolPtr(true),
		OnlineDeviceIDs: []string{"DEV-1", "DEV-3"},
		Limit:           20,
	})
	if err != nil || total != 2 || len(items) != 2 || items[0].DeviceID != "DEV-3" || items[1].DeviceID != "DEV-1" {
		t.Fatalf("筛选在线设备异常: items=%+v total=%d err=%v", items, total, err)
	}

	// 离线筛选（在线只有 DEV-1, DEV-3）-> 应只返回 DEV-2
	items, total, err = ListAdmin(ctx, sqlDB, AdminListRequest{
		Scope:           scope.DataScope{Unrestricted: true},
		OnlineFilter:    boolPtr(false),
		OnlineDeviceIDs: []string{"DEV-1", "DEV-3"},
		Limit:           20,
	})
	if err != nil || total != 1 || len(items) != 1 || items[0].DeviceID != "DEV-2" {
		t.Fatalf("筛选离线设备异常: items=%+v total=%d err=%v", items, total, err)
	}

	// 离线且在线列表为空 -> 返回全部 3 台设备
	items, total, err = ListAdmin(ctx, sqlDB, AdminListRequest{
		Scope:           scope.DataScope{Unrestricted: true},
		OnlineFilter:    boolPtr(false),
		OnlineDeviceIDs: []string{},
		Limit:           2,
		Offset:          1,
	})
	if err != nil || total != 3 || len(items) != 2 {
		t.Fatalf("全部离线分页查询异常: items=%+v total=%d err=%v", items, total, err)
	}
}
