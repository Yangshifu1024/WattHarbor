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
}
