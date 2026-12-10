package migrations

import (
	"context"

	"go.laravel.com/db"
)

// addAlertRecoveryScanIndex 让恢复任务按活动设备故障主键分批扫描。
func addAlertRecoveryScanIndex(ctx context.Context) error {
	_, err := db.Exec(ctx, `ALTER TABLE alert_event
		ADD COLUMN recovery_marker TINYINT UNSIGNED GENERATED ALWAYS AS (
			IF(rule_id IS NULL AND status IN ('active','acknowledged')
				AND event_id IS NOT NULL AND event_id<>'' AND
				(metric IN ('smoke','high_temperature','device_fault') OR LEFT(metric,11)='port_fault_'), 1, NULL)
		) VIRTUAL COMMENT '活动设备告警恢复扫描标记',
		ADD INDEX idx_alert_recovery (recovery_marker,id) COMMENT '恢复任务按告警主键有界读取'`)
	return err
}
