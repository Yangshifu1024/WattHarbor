package migrations

import (
	"context"

	"go.laravel.com/schema"
)

// createFeeOutboxSchedulerTables 创建计费明细与投递兜底、业务/后台事件 Outbox 及定时任务调度表。
func createFeeOutboxSchedulerTables(ctx context.Context) error {
	if err := schema.Create(ctx, "fee_calculation", func(table *schema.Blueprint) {
		stdTable(table, "计费明细")
		table.ID().Comment("记录主键 ID")
		table.String("calculation_no").Length(64).Comment("新C充电订单对应B前缀编号；历史FEE计费编号保留")
		table.String("order_no").Length(64).Comment("业务订单编号")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.BigInteger("station_id").Unsigned().Nullable().Comment("充电站点 ID")
		table.BigInteger("pricing_rule_id").Unsigned().Nullable().Comment("计费规则 ID")
		table.Integer("pricing_rule_version").Unsigned().Nullable().Comment("冻结使用的计费规则版本")
		table.Decimal("charged_kwh", 12, 4).Comment("累计充电电量，单位 kWh")
		table.Integer("charged_seconds").Unsigned().Comment("累计充电时长，单位秒")
		table.Decimal("peak_kwh", 12, 4).Nullable().Comment("峰时段充电电量，单位 kWh")
		table.Decimal("off_kwh", 12, 4).Nullable().Comment("谷时段充电电量，单位 kWh")
		table.BigInteger("electric_cents").Comment("电费，单位分")
		table.BigInteger("service_cents").Comment("服务费，单位分")
		table.BigInteger("total_cents").Comment("总金额，单位分")
		table.JSON("breakdown_json").Nullable().Comment("费用计算明细 JSON")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Unique("calculation_no").Name("uk_no")
		table.Index("order_no").Name("idx_order")
		table.Index("user_id", "created_at").Name("idx_user")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "fee_delivery", func(table *schema.Blueprint) {
		stdTable(table, "计费结果投递任务")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.JSON("payload_json").Comment("任务执行或投递载荷 JSON")
		table.Boolean("delivered").Default(false).Comment("计费结果是否已投递成功，0 否、1 是")
		table.Integer("attempts").Unsigned().Default(0).Comment("已尝试执行次数")
		dt3(table, "scheduled_at").UseCurrent().Comment("计划执行时间")
		dt3(table, "delivered_at").Nullable().Comment("投递成功时间")
		table.Primary("charge_order_id")
		table.Index("delivered", "scheduled_at").Name("idx_due")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "fee_receipt", func(table *schema.Blueprint) {
		stdTable(table, "计费事件幂等回执")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.JSON("source_json").Comment("来源事件和计量数据快照 JSON")
		table.BigInteger("calculation_id").Unsigned().Nullable().Comment("计费结果 ID")
		table.String("calculation_no").Length(64).Nullable().Comment("新C充电订单对应B前缀编号；历史FEE计费编号保留")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("charge_order_id")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "manual_fee_review", func(table *schema.Blueprint) {
		stdTable(table, "人工定价兜底单(D16)")
		table.ID().Comment("记录主键 ID")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.String("order_no").Length(64).Comment("业务订单编号")
		table.String("reason").Length(255).Comment("无法自动计费的原因(供人工定价参考)")
		table.BigInteger("energy_wh").Unsigned().Default(0).Comment("设备上报的总电量，单位 Wh")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.String("created_month").Length(7).Comment("YYYY-MM,供月度归档扫描")
		table.JSON("source_json").Nullable().Comment("来源事件和计量数据快照 JSON")
		table.Enum("status", "pending", "resolved").Default("pending").Comment("当前业务状态；取值 pending / resolved")
		dt3(table, "resolved_at").Nullable().Comment("异常恢复或处理完成时间")
		table.Unique("charge_order_id").Name("uk_order")
		table.Index("created_month").Name("idx_month")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "event_outbox", func(table *schema.Blueprint) {
		stdTable(table, "事件 outbox(可靠发布)")
		table.ID().Comment("记录主键 ID")
		table.String("event_id").Length(64).Comment("事件唯一标识，用于追踪和幂等处理")
		table.String("stream").Length(64).Comment("目标 stream 名")
		table.JSON("envelope_json").Comment("待发布事件的统一信封 JSON")
		table.Enum("status", "pending", "published", "failed").Default("pending").Comment("当前业务状态；取值 pending / published / failed")
		table.Integer("retry_count").Unsigned().Default(0).Comment("已执行重试次数")
		table.String("last_error").Length(255).Nullable().Comment("最近一次执行错误信息")
		dt3(table, "scheduled_at").UseCurrent().Comment("计划执行时间")
		dt3(table, "published_at").Nullable().Comment("事件发布完成时间")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Unique("event_id").Name("uk_event")
		table.Index("status", "scheduled_at").Name("idx_status_sched")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "admin_event_outbox", func(table *schema.Blueprint) {
		stdTable(table, "事件 outbox(可靠发布)")
		table.ID().Comment("记录主键 ID")
		table.String("event_id").Length(64).Comment("事件唯一标识，用于追踪和幂等处理")
		table.String("stream").Length(64).Comment("目标 stream 名")
		table.JSON("envelope_json").Comment("待发布事件的统一信封 JSON")
		table.Enum("status", "pending", "published", "failed").Default("pending").Comment("当前业务状态；取值 pending / published / failed")
		table.String("stream_message_id").Length(64).Nullable().Comment("XADD 返回的 stream id,用于缺口反查")
		table.Integer("retry_count").Unsigned().Default(0).Comment("已执行重试次数")
		table.String("last_error").Length(255).Nullable().Comment("最近一次执行错误信息")
		dt3(table, "scheduled_at").UseCurrent().Comment("计划执行时间")
		dt3(table, "published_at").Nullable().Comment("事件发布完成时间")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Unique("event_id").Name("uk_event")
		table.Index("status", "scheduled_at").Name("idx_status_sched")
		table.Index("stream", "stream_message_id").Name("idx_stream_msgid")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "scheduled_task", func(table *schema.Blueprint) {
		stdTable(table, "定时任务定义")
		table.ID().Comment("记录主键 ID")
		table.String("task_code").Length(64).Comment("如 alert_scan / billing_cycle_daily")
		table.String("name").Length(128).Comment("业务名称")
		table.String("cron_expr").Length(64).Comment("定时任务 Cron 表达式")
		table.Boolean("enabled").Default(true).Comment("是否启用，0 否、1 是")
		dt3(table, "last_run_at").Nullable().Comment("任务上次执行时间")
		dt3(table, "next_run_at").Nullable().Comment("定时任务下次执行时间")
		table.JSON("config_json").Nullable().Comment("业务配置 JSON")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		table.Integer("consecutive_fail_count").Unsigned().Default(0).Comment("定时任务连续执行失败次数")
		table.String("lease_token").Length(36).Nullable().Comment("任务领取租约令牌，用于校验当前执行者")
		dt3(table, "lease_until").Nullable().Comment("任务租约到期时间")
		table.Unique("task_code").Name("uk_code")
		table.Index("enabled", "next_run_at", "lease_until").Name("idx_due")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "task_execution_log", func(table *schema.Blueprint) {
		stdTable(table, "定时任务执行日志")
		table.ID().Comment("记录主键 ID")
		table.String("task_code").Length(64).Comment("定时任务唯一业务编码")
		dt3(table, "started_at").Comment("业务启动时间")
		dt3(table, "finished_at").Nullable().Comment("任务执行结束时间")
		table.Enum("status", "running", "success", "failed", "partial").Default("running").Comment("当前业务状态；取值 running / success / failed / partial")
		table.BigInteger("affected_rows").Unsigned().Nullable().Comment("本次任务影响的记录数")
		table.String("error_msg").Length(512).Nullable().Comment("执行错误信息")
		table.Enum("triggered_by", "cron", "admin_api").Default("cron").Comment("定时任务触发来源；取值 cron / admin_api")
		table.String("trigger_reason").Length(256).Nullable().Comment("本次任务运行的触发原因")
		table.Index("task_code", "started_at").Name("idx_task_time")
		table.Index("finished_at").Name("idx_finished_at")
	}); err != nil {
		return err
	}

	return nil
}
