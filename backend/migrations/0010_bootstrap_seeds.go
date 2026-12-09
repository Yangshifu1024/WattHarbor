package migrations

import (
	"context"

	"go.laravel.com/db"
)

// seedBootstrapRows 幂等写入全局唯一节点状态、内置管理员角色与默认定时任务引导数据。
func seedBootstrapRows(ctx context.Context) error {
	if _, err := db.Exec(ctx,
		"INSERT IGNORE INTO `snowflake_state` (`id`,`last_millisecond`,`sequence`) VALUES (1,0,0)",
	); err != nil {
		return err
	}

	if _, err := db.Exec(ctx,
		"INSERT IGNORE INTO `role` (`id`,`code`,`name`,`description`,`is_builtin`,`created_at`,`updated_at`,`deleted_at`) VALUES "+
			"(1,'customer_admin','客户管理员',NULL,1,'2026-09-30 19:22:11.854','2026-09-30 19:22:11.854',NULL),"+
			"(2,'customer_ops','运营',NULL,1,'2026-09-30 19:22:11.894','2026-09-30 19:22:11.894',NULL),"+
			"(3,'customer_cs','客服',NULL,1,'2026-09-30 19:22:11.894','2026-09-30 19:22:11.894',NULL),"+
			"(4,'customer_finance','财务',NULL,1,'2026-09-30 19:22:11.894','2026-09-30 19:22:11.894',NULL)",
	); err != nil {
		return err
	}

	if _, err := db.Exec(ctx,
		"INSERT IGNORE INTO `scheduled_task` (`id`,`task_code`,`name`,`cron_expr`,`enabled`,`last_run_at`,`next_run_at`,`config_json`,`created_at`,`updated_at`,`consecutive_fail_count`,`lease_token`,`lease_until`) VALUES "+
			"(2,'webhook_dispatch','Webhook 待投递事件扫描','*/10 * * * * *',1,NULL,'2026-09-30 19:22:13.142',NULL,'2026-09-30 19:22:13.142','2026-09-30 19:22:13.142',0,NULL,NULL)",
	); err != nil {
		return err
	}

	return nil
}
