package device

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"go.laravel.com/db"
	_ "modernc.org/sqlite"

	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/protocol/dc589"
)

func openDeviceConfigUnitDB(t *testing.T) context.Context {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	stmts := []string{
		`CREATE TABLE station (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL,
			deleted_at DATETIME NULL
		)`,
		`CREATE TABLE device_meta (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			device_id TEXT NOT NULL,
			live_device_id TEXT GENERATED ALWAYS AS (CASE WHEN deleted_at IS NULL THEN device_id ELSE NULL END) STORED,
			station_id INTEGER NULL,
			vendor_id INTEGER NULL,
			model TEXT NULL,
			serial_no TEXT NULL,
			warranty_until DATETIME NULL,
			tags_json TEXT NULL,
			status TEXT NOT NULL DEFAULT 'enabled',
			charge_mode TEXT NOT NULL DEFAULT 'server_realtime_power',
			protocol_adapter TEXT NOT NULL DEFAULT 'dc589',
			created_at DATETIME NULL,
			updated_at DATETIME NULL,
			deleted_at DATETIME NULL
		)`,
		`CREATE TABLE device_config_template (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL,
			live_name TEXT GENERATED ALWAYS AS (CASE WHEN deleted_at IS NULL THEN name ELSE NULL END) STORED,
			protocol_adapter TEXT NOT NULL DEFAULT 'dc589',
			description TEXT NULL,
			config_json TEXT NOT NULL,
			created_by INTEGER NOT NULL,
			updated_by INTEGER NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			deleted_at DATETIME NULL
		)`,
		`CREATE UNIQUE INDEX uk_live_template_name ON device_config_template(live_name)`,
		`CREATE TABLE device_config_state (
			device_id TEXT PRIMARY KEY,
			protocol_adapter TEXT NOT NULL DEFAULT 'dc589',
			desired_version INTEGER NOT NULL DEFAULT 0,
			desired_config_json TEXT NULL,
			source_template_id INTEGER NULL,
			source_template_name TEXT NULL,
			reported_local_json TEXT NULL,
			reported_remove_power_deciwatts INTEGER NULL,
			reported_at DATETIME NULL,
			sync_status TEXT NOT NULL DEFAULT 'unconfigured',
			local_sync_status TEXT NOT NULL DEFAULT 'unconfigured',
			remove_power_sync_status TEXT NOT NULL DEFAULT 'unconfigured',
			heartbeat_sync_status TEXT NOT NULL DEFAULT 'unconfigured',
			synced_version INTEGER NOT NULL DEFAULT 0,
			last_error_code INTEGER NULL,
			last_error_msg TEXT NULL,
			last_synced_at DATETIME NULL,
			updated_by INTEGER NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		)`,
	}
	for _, s := range stmts {
		if _, err := sqlDB.Exec(s); err != nil {
			t.Fatalf("建表失败 %s: %v", s, err)
		}
	}
	ldb, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	return mysql.AttachContext(context.Background(), ldb)
}

func TestDeviceConfigValidationAndMasking(t *testing.T) {
	spec := DefaultDeviceConfigSpec()
	spec.Local.Password = 9876
	if err := spec.Validate(); err != nil {
		t.Fatalf("默认配置应合法: %v", err)
	}
	snap := spec.AuditSnapshot()
	localMap, ok := snap["local"].(map[string]any)
	if !ok || localMap["password"] != "******" {
		t.Fatalf("审计快照必须对密码脱敏为 ******，实际: %+v", snap)
	}

	badRP := spec
	badRP.RemovePowerDeciWatts = dc589.PowerControlFailure
	if !errors.Is(badRP.Validate(), ErrInvalidConfig) {
		t.Fatal("移除检测功率 0xFFF1 必须拒绝")
	}
	badHB := spec
	badHB.IdleHeartbeatSeconds = 20
	badHB.ChargingHeartbeatSeconds = 30
	if !errors.Is(badHB.Validate(), ErrInvalidConfig) {
		t.Fatal("充电心跳大于空闲心跳应被拒绝")
	}
}

func TestConfigTemplateCRUDAndBatchSnapshotIsolation(t *testing.T) {
	ctx := openDeviceConfigUnitDB(t)
	if _, err := db.Exec(ctx, `INSERT INTO station (id, name) VALUES (10, '测试站A')`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"DEV-01", "DEV-02"} {
		if _, err := db.Exec(ctx, `INSERT INTO device_meta (device_id, station_id, vendor_id, status, protocol_adapter, created_at, updated_at) VALUES (?, 10, 1, 'enabled', 'dc589', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`, id); err != nil {
			t.Fatal(err)
		}
	}

	spec1 := DefaultDeviceConfigSpec()
	spec1.Local.Volume = 3
	tpl, err := CreateConfigTemplateCtx(ctx, 1, "标准充电模板", nil, spec1)
	if err != nil {
		t.Fatalf("创建模板失败: %v", err)
	}
	// 重名冲突校验。
	if _, err := CreateConfigTemplateCtx(ctx, 1, "标准充电模板", nil, spec1); !errors.Is(err, ErrTemplateNameConflict) {
		t.Fatalf("重名模板应返回 ErrTemplateNameConflict，实际 %v", err)
	}

	// 批量按站点套用模板快照。
	ds := scope.DataScope{Unrestricted: true}
	targets, err := ResolveBatchTargetDevicesCtx(ctx, ds, nil, ptrUint64(10))
	if err != nil || len(targets) != 2 {
		t.Fatalf("解析站点设备失败: len=%d err=%v", len(targets), err)
	}
	tplName := tpl.Name
	if err := BatchSaveDesiredConfigCtx(ctx, 1, targets, tpl.Config, &tpl.ID, &tplName); err != nil {
		t.Fatalf("批量快照保存失败: %v", err)
	}

	// 修改模板后，之前已批量套用的设备配置版本与音量快照不受影响。
	spec2 := spec1
	spec2.Local.Volume = 8
	_, updatedTpl, err := UpdateConfigTemplateCtx(ctx, 1, tpl.ID, "标准充电模板v2", nil, spec2, tpl.UpdatedAt)
	if err != nil {
		t.Fatalf("编辑模板失败: %v", err)
	}
	if updatedTpl.Config.Local.Volume != 8 {
		t.Fatalf("模板更新未生效: %+v", updatedTpl)
	}

	// 乐观锁冲突验证（仍用旧 updated_at）。
	if _, _, err := UpdateConfigTemplateCtx(ctx, 1, tpl.ID, "冲突", nil, spec2, tpl.UpdatedAt); !errors.Is(err, ErrConfigVersionConflict) {
		t.Fatalf("过期时间戳编辑应返回 ErrConfigVersionConflict，实际 %v", err)
	}

	devState, err := FindConfigStateCtx(ctx, "DEV-01", "dc589", false)
	if err != nil {
		t.Fatal(err)
	}
	if devState.Desired == nil || devState.Desired.Local.Volume != 3 || devState.DesiredVersion != 1 || devState.SourceTemplateName == nil || *devState.SourceTemplateName != "标准充电模板" {
		t.Fatalf("修改模板不应改写已套用设备的期望快照: %+v", devState)
	}

	list, total, err := ListConfigTemplates(ctx, nil, paging.Page{Number: 1, Size: 10}, "v2")
	if err != nil || total != 1 || len(list) != 1 || list[0].Name != "标准充电模板v2" {
		t.Fatalf("分页过滤查询异常: total=%d len=%d err=%v", total, len(list), err)
	}
	if _, err := DeleteConfigTemplateCtx(ctx, 1, tpl.ID); err != nil {
		t.Fatalf("软删除模板失败: %v", err)
	}
	if _, err := CreateConfigTemplateCtx(ctx, 1, "标准充电模板v2", nil, spec2); err != nil {
		t.Fatalf("软删除后应允许创建同名模板: %v", err)
	}
}

func ptrUint64(v uint64) *uint64 { return &v }
