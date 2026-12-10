package migrations

import (
	"context"

	"go.laravel.com/db"
)

// addFaultReportPort 保留报修时提供的端口号，历史报修及整机报修为空。
func addFaultReportPort(ctx context.Context) error {
	_, err := db.Exec(ctx, `ALTER TABLE device_fault_report
		ADD COLUMN port_no TINYINT UNSIGNED NULL COMMENT '报修端口号，从 1 开始；为空表示整机或未提供'`)
	return err
}
