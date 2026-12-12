package migrations

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/device"
	"wattharbor/internal/gateway/store"
	"wattharbor/internal/platform/mysql"
)

func TestDeviceConfigSchemaAndConstraintsMySQL(t *testing.T) {
	if len(All) == 0 || All[len(All)-1].Name != "0024_device_config" {
		t.Fatalf("migrations.All 末尾应为 0024_device_config，实际 %v", All)
	}

	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过设备参数配置迁移真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := mysql.Connect(ctx, dsn, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()

	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	tplName := "TPL-" + uuid.NewString()[:8]
	res, err := tx.ExecContext(ctx, `INSERT INTO device_config_template
		(name, protocol_adapter, description, config_json, created_by, updated_by)
		VALUES (?, 'dc589', '测试模板', '{}', 1, 1)`, tplName)
	if err != nil {
		t.Fatalf("插入设备参数模板失败: %v", err)
	}
	tplID, _ := res.LastInsertId()

	// 有效模板重名必须被 uk_live_template_name 拦截。
	_, err = tx.ExecContext(ctx, `INSERT INTO device_config_template
		(name, protocol_adapter, config_json, created_by, updated_by)
		VALUES (?, 'dc589', '{}', 1, 1)`, tplName)
	var dupErr *driver.MySQLError
	if !errors.As(err, &dupErr) || dupErr.Number != 1062 {
		t.Fatalf("重复有效模板名称应触发 1062，实际 err=%v", err)
	}

	// 软删除后应允许同名重建。
	if _, err := tx.ExecContext(ctx, "UPDATE device_config_template SET deleted_at = UTC_TIMESTAMP(3) WHERE id = ?", tplID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO device_config_template
		(name, protocol_adapter, config_json, created_by, updated_by)
		VALUES (?, 'dc589', '{}', 1, 1)`, tplName); err != nil {
		t.Fatalf("软删除模板后应允许重建同名模板: %v", err)
	}

	// 验证 device_config_state 默认值与主键约束。
	devID := "DEV-" + uuid.NewString()[:12]
	if _, err := tx.ExecContext(ctx, "INSERT INTO device_config_state (device_id) VALUES (?)", devID); err != nil {
		t.Fatalf("插入设备配置状态默认行失败: %v", err)
	}
	var syncStatus, localStatus, rpStatus, hbStatus string
	var desiredVer, syncedVer uint64
	if err := tx.QueryRowContext(ctx, `SELECT sync_status, local_sync_status, remove_power_sync_status, heartbeat_sync_status, desired_version, synced_version
		FROM device_config_state WHERE device_id = ?`, devID).Scan(&syncStatus, &localStatus, &rpStatus, &hbStatus, &desiredVer, &syncedVer); err != nil {
		t.Fatal(err)
	}
	if syncStatus != "unconfigured" || localStatus != "unconfigured" || rpStatus != "unconfigured" || hbStatus != "unconfigured" || desiredVer != 0 || syncedVer != 0 {
		t.Fatalf("device_config_state 默认值不符合预期: %s/%s/%s/%s %d/%d", syncStatus, localStatus, rpStatus, hbStatus, desiredVer, syncedVer)
	}
	_ = tx.Rollback()

	// 在真实 MySQL 表结构上验证：超长错误描述截断写入、历史 acked 不阻塞 A2 以及在途/在充拦截。
	liveDev := "DEVMY-" + uuid.NewString()[:12]
	cmdAcked := "cmd-ack-" + uuid.NewString()[:12]
	stopAcked := "stop-ack-" + uuid.NewString()[:12]
	portCode := "PC-" + uuid.NewString()[:12]
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.ExecContext(cleanCtx, "DELETE FROM charge_command WHERE command_id = ?", cmdAcked)
		_, _ = pool.ExecContext(cleanCtx, "DELETE FROM device_port WHERE device_id = ? AND port_no = 1", liveDev)
		_, _ = pool.ExecContext(cleanCtx, "DELETE FROM device_config_state WHERE device_id = ?", liveDev)
	})

	if _, err := pool.ExecContext(ctx, "INSERT INTO device_config_state (device_id, desired_version) VALUES (?, 1)", liveDev); err != nil {
		t.Fatal(err)
	}
	longMsg := strings.Repeat("错", 300)
	errCode := uint8(7)
	updated, err := store.UpdateConfigSyncOutcome(ctx, pool, liveDev, 1, store.ConfigSyncUpdateRequest{
		LocalSyncStatus:       store.ConfigSyncFailed,
		RemovePowerSyncStatus: store.ConfigSyncSynced,
		HeartbeatSyncStatus:   store.ConfigSyncSynced,
		SyncStatus:            store.ConfigSyncFailed,
		LastErrorCode:         &errCode,
		LastErrorMsg:          &longMsg,
	})
	if err != nil || !updated {
		t.Fatalf("超长中文错误消息应安全截断落库: updated=%v err=%v", updated, err)
	}

	if _, err := pool.ExecContext(ctx,
		"INSERT INTO device_port (device_id, port_no, port_code, status) VALUES (?, 1, ?, 'idle')",
		liveDev, portCode); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx,
		`INSERT INTO charge_command (command_id, stop_command_id, charge_order_id, payment_order_id, order_no, user_id, device_id, port_no, port_code, status)
		 VALUES (?, ?, 990001, 990001, ?, 1, ?, 1, ?, 'acked')`,
		cmdAcked, stopAcked, "ORD-"+cmdAcked, liveDev, portCode); err != nil {
		t.Fatal(err)
	}

	gwCharging, err := store.HasChargingPort(ctx, pool, liveDev)
	if err != nil || gwCharging {
		t.Fatalf("真实 MySQL 上历史 acked 不应被 Gateway 判为在充: charging=%v err=%v", gwCharging, err)
	}
	centralCharging, err := device.HasActiveCharging(ctx, pool, liveDev)
	if err != nil || centralCharging {
		t.Fatalf("真实 MySQL 上历史 acked 不应被 Central 判为在充: charging=%v err=%v", centralCharging, err)
	}

	// Gateway HasChargingPort 需与 Central 一致检测 active_port_charge。
	activePortID := uint64(990001)
	if _, err := pool.ExecContext(ctx,
		`INSERT INTO active_port_charge (port_id, device_id, port_no, charge_order_id, user_id, started_at)
		 VALUES (?, ?, 1, 990001, 1, UTC_TIMESTAMP(3))`,
		activePortID, liveDev); err != nil {
		t.Fatal(err)
	}
	if ch, cerr := store.HasChargingPort(ctx, pool, liveDev); cerr != nil || !ch {
		t.Fatalf("真实 MySQL 上 active_port_charge 存在记录时 Gateway HasChargingPort 必须返回 true: ch=%v err=%v", ch, cerr)
	}
	if _, err := pool.ExecContext(ctx, `DELETE FROM active_port_charge WHERE port_id = ?`, activePortID); err != nil {
		t.Fatal(err)
	}

	ldb, err := mysql.WrapLaravelDB(pool, db.MySQL)
	if err != nil {
		t.Fatal(err)
	}
	lctx := mysql.AttachContext(ctx, ldb)
	rollbackErr := errors.New("rollback")
	_ = db.Transaction(lctx, func(txCtx context.Context) error {
		if _, err := db.Exec(txCtx, "UPDATE device_port SET status = 'charging' WHERE device_id = ? AND port_no = 1", liveDev); err != nil {
			t.Fatal(err)
		}
		if ch, err := device.HasActiveChargingCtx(txCtx, liveDev); err != nil || !ch {
			t.Fatalf("charging 端口在事务内必须被判定在充: ch=%v err=%v", ch, err)
		}
		return rollbackErr
	})

	// 真实 MySQL DATETIME(3) 下验证 UpdateConfigTemplateCtx 的 updated_at 条件更新与并发冲突。
	var createdTplID uint64
	t.Cleanup(func() {
		if createdTplID == 0 {
			return
		}
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.ExecContext(cleanCtx, "DELETE FROM device_config_template WHERE id = ?", createdTplID)
	})
	tplSpec := device.DefaultDeviceConfigSpec()
	var createdTpl device.ConfigTemplateEntity
	if err := db.Transaction(lctx, func(txCtx context.Context) error {
		var cerr error
		createdTpl, cerr = device.CreateConfigTemplateCtx(txCtx, 1, "MYSQL-TPL-"+uuid.NewString()[:8], nil, tplSpec)
		return cerr
	}); err != nil {
		t.Fatalf("真实 MySQL 创建参数模板失败: %v", err)
	}
	createdTplID = createdTpl.ID
	tplSpec.Local.Volume = 7
	var updatedTpl device.ConfigTemplateEntity
	if err := db.Transaction(lctx, func(txCtx context.Context) error {
		var uerr error
		_, updatedTpl, uerr = device.UpdateConfigTemplateCtx(txCtx, 1, createdTpl.ID, createdTpl.Name, nil, tplSpec, createdTpl.UpdatedAt)
		return uerr
	}); err != nil {
		t.Fatalf("真实 MySQL 按 updated_at 更新模板失败: %v", err)
	}
	tplSpec.Local.Volume = 8
	if err := db.Transaction(lctx, func(txCtx context.Context) error {
		_, _, uerr := device.UpdateConfigTemplateCtx(txCtx, 1, createdTpl.ID, createdTpl.Name, nil, tplSpec, createdTpl.UpdatedAt)
		return uerr
	}); !errors.Is(err, device.ErrConfigVersionConflict) {
		t.Fatalf("真实 MySQL 使用过期 updated_at 更新模板应返回 ErrConfigVersionConflict，实际 %v", err)
	}
	if updatedTpl.ID == 0 {
		t.Fatal("更新后模板实体为空")
	}
}

func TestDeviceConfigUpgradeFrom0023MySQL(t *testing.T) {
	if len(All) < 2 || All[len(All)-2].Name != "0023_charge_insurance" || All[len(All)-1].Name != "0024_device_config" {
		t.Fatalf("migrations.All 末尾两个版本应为 0023_charge_insurance -> 0024_device_config，实际 %v", All)
	}

	dsn := os.Getenv("TEST_UPGRADE_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_UPGRADE_MYSQL_URL，跳过 0023 -> 0024 增量升级真库测试")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := mysql.Connect(ctx, dsn, mysql.PoolLimits{MaxConnections: 4, MaxLifetime: 5 * time.Minute}, mysql.IsolationRepeatableRead)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()

	ldb, err := mysql.WrapLaravelDB(pool, db.MySQL)
	if err != nil {
		t.Fatal(err)
	}

	prevMigrations := All[:len(All)-1]
	appliedPrev, err := db.Migrator{DB: ldb, Migrations: prevMigrations}.Migrate(ctx)
	if err != nil {
		t.Fatalf("应用 0001..0023 迁移失败: %v", err)
	}
	if appliedPrev != len(prevMigrations) {
		t.Fatalf("空库首次应用前置迁移数量不符: got=%d want=%d", appliedPrev, len(prevMigrations))
	}

	// 在升级前写入存量设备档案，验证 0024 增量升级保留现有数据。
	if _, err := pool.ExecContext(ctx, `INSERT INTO device_meta (device_id, status, protocol_adapter) VALUES ('DEV-UPGRADE-0023', 'enabled', 'dc589')`); err != nil {
		t.Fatalf("写入升级前存量设备失败: %v", err)
	}

	appliedNext, err := db.Migrator{DB: ldb, Migrations: All}.Migrate(ctx)
	if err != nil {
		t.Fatalf("执行 0023 -> 0024 增量迁移失败: %v", err)
	}
	if appliedNext != 1 {
		t.Fatalf("期望增量应用 1 个迁移（0024_device_config），实际 %d", appliedNext)
	}

	var devStatus string
	if err := pool.QueryRowContext(ctx, `SELECT status FROM device_meta WHERE device_id = 'DEV-UPGRADE-0023'`).Scan(&devStatus); err != nil || devStatus != "enabled" {
		t.Fatalf("升级后存量设备数据校验异常: status=%q err=%v", devStatus, err)
	}

	tplName := "UPG-TPL-" + uuid.NewString()[:8]
	if _, err := pool.ExecContext(ctx, `INSERT INTO device_config_template (name, protocol_adapter, config_json, created_by, updated_by) VALUES (?, 'dc589', '{}', 1, 1)`, tplName); err != nil {
		t.Fatalf("升级后写入 device_config_template 失败: %v", err)
	}
	if _, err := pool.ExecContext(ctx, `INSERT INTO device_config_state (device_id) VALUES ('DEV-UPGRADE-0023')`); err != nil {
		t.Fatalf("升级后写入 device_config_state 失败: %v", err)
	}
	var syncStatus string
	if err := pool.QueryRowContext(ctx, `SELECT sync_status FROM device_config_state WHERE device_id = 'DEV-UPGRADE-0023'`).Scan(&syncStatus); err != nil || syncStatus != "unconfigured" {
		t.Fatalf("升级后 device_config_state 默认值异常: status=%q err=%v", syncStatus, err)
	}
}
