package migrations

import (
	"context"

	"go.laravel.com/db"
)

// scopeDevicePortUniqueness 允许重建已软删除的端口，禁止同设备存在相同的有效端口号。
func scopeDevicePortUniqueness(ctx context.Context) error {
	_, err := db.Exec(ctx, `ALTER TABLE device_port
		ADD COLUMN live_device_id VARCHAR(64) GENERATED ALWAYS AS (IF(deleted_at IS NULL, device_id, NULL)) VIRTUAL
			COMMENT '未删除端口所属设备的业务编号；已删除时为空',
		ADD COLUMN live_port_no TINYINT UNSIGNED GENERATED ALWAYS AS (IF(deleted_at IS NULL, port_no, NULL)) VIRTUAL
			COMMENT '未删除端口的端口号，从 1 开始；已删除时为空',
		DROP INDEX uk_device_port,
		ADD UNIQUE INDEX uk_device_port (live_device_id, live_port_no) COMMENT '同设备的有效端口号唯一'`)
	return err
}
