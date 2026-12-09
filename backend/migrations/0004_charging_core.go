package migrations

import (
	"context"

	"go.laravel.com/schema"
)

// createChargingCoreTables 创建充电核心订单、端口占用、计费与结算回执表。
func createChargingCoreTables(ctx context.Context) error {
	if err := schema.Create(ctx, "active_port_charge", func(table *schema.Blueprint) {
		stdTable(table, "端口当前充电占用(运行中并发唯一性兜底)")
		table.BigInteger("port_id").Unsigned().Comment("复合 ID: device_id+port_no")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.TinyInteger("port_no").Unsigned().Comment("设备充电端口号，从 1 开始")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		dt3(table, "started_at").Comment("业务启动时间")
		dt3(table, "ended_at").Nullable().Comment("业务结束时间")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		table.Primary("port_id")
		table.Unique("device_id", "port_no").Name("uk_device_port")
		table.Index("charge_order_id").Name("idx_order")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_order", func(table *schema.Blueprint) {
		stdTable(table, "充电订单(独立业务状态与支付状态)")
		table.ID().Comment("记录主键 ID")
		table.String("order_no").Length(64).Comment("C+北京时间启动请求年月日时分秒+设备编号+两位端口号01–99")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.TinyInteger("port_no").Unsigned().Comment("设备充电端口号，从 1 开始")
		table.String("port_code").Length(64).Nullable().Comment("充电端口二维码唯一编码")
		table.BigInteger("payment_order_id").Unsigned().Nullable().Comment("支付订单 ID")
		table.Enum("business_status", "pending_start", "charging", "completed", "failed", "cancelled").Default("pending_start").Comment("订单业务履约状态：待启动、充电中、已完成、启动失败、已取消；仅随设备启停与业务流程更新，不受退款影响")
		table.Enum("payment_status", "pending", "paid", "refunded", "partial_refunded").Default("pending").Comment("独立支付状态：pending 待支付、paid 已支付、refunded 已退款、partial_refunded 已部分退款；仅随实际到账或退款成功同步")
		dt3(table, "started_at").Nullable().Comment("业务启动时间")
		dt3(table, "ended_at").Nullable().Comment("业务结束时间")
		table.Decimal("charged_kwh", 12, 4).Nullable().Comment("累计充电电量，单位 kWh")
		table.Integer("charged_seconds").Unsigned().Nullable().Comment("累计充电时长，单位秒")
		table.Decimal("peak_kwh", 12, 4).Nullable().Comment("峰时段充电电量，单位 kWh")
		table.Decimal("off_kwh", 12, 4).Nullable().Comment("谷时段充电电量，单位 kWh")
		table.BigInteger("electric_cents").Nullable().Comment("电费，单位分")
		table.BigInteger("service_cents").Nullable().Comment("服务费，单位分")
		table.BigInteger("total_cents").Nullable().Comment("总金额，单位分")
		table.String("failure_reason").Length(255).Nullable().Comment("业务执行失败原因")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.BigInteger("deleted_by").Unsigned().Nullable().Comment("删除人 ID")
		table.TinyInteger("charge_mode").Unsigned().Nullable().Comment("设备协议充电模式码，由协议适配器解释")
		table.SmallInteger("charge_quantity").Unsigned().Nullable().Comment("下发设备的充电数量，单位由充电模式和协议适配器确定")
		table.BigInteger("discount_cents").Default(0).Comment("订单优惠抵扣金额，单位分")
		table.Unique("order_no").Name("uk_order_no")
		table.Index("deleted_at", "started_at").Name("idx_order_started")
		table.Index("deleted_at", "created_at").Name("idx_order_created")
		table.Index("user_id", "deleted_at", "business_status", "id").Name("idx_user_ongoing")
		table.Index("user_id", "created_at").Name("idx_user_created")
		table.Index("business_status").Name("idx_business_status")
		table.Index("payment_status").Name("idx_payment_status")
		table.Index("payment_order_id").Name("idx_payment")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_order_pricing", func(table *schema.Blueprint) {
		stdTable(table, "订单冻结的完整方案与计算快照")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.Char("payment_intent_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("支付意图 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.String("port_code").Length(64).Comment("充电端口二维码唯一编码")
		table.JSON("pricing_snapshot").Comment("订单冻结的完整计费方案快照 JSON")
		dt3(table, "confirmed_at").UseCurrent().Comment("业务确认时间")
		table.Primary("charge_order_id")
		table.Unique("payment_intent_id").Name("uk_payment_intent")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_payment_intent", func(table *schema.Blueprint) {
		stdTable(table, "支付前冻结方案及端口预占")
		table.Char("intent_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("支付意图 ID")
		table.Char("client_request_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("客户端幂等请求 ID")
		table.String("merchant_order_no").Length(64).Comment("支付渠道商户订单编号")
		table.BigInteger("payment_order_id").Unsigned().Comment("支付订单 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.Binary("openid").Length(64).Comment("微信用户在当前应用下的唯一标识")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.TinyInteger("port_no").Unsigned().Comment("设备充电端口号，从 1 开始")
		table.String("port_code").Length(64).Comment("充电端口二维码唯一编码")
		table.BigInteger("station_id").Unsigned().Comment("充电站点 ID")
		table.BigInteger("pricing_rule_id").Unsigned().Comment("计费规则 ID")
		table.Integer("pricing_rule_version").Unsigned().Comment("冻结使用的计费规则版本")
		table.JSON("pricing_snapshot").Comment("订单冻结的完整计费方案快照 JSON")
		table.Decimal("estimated_kwh", 9, 3).Comment("支付前预估电量，单位 kWh")
		table.SmallInteger("estimated_minutes").Unsigned().Comment("支付前预估时长，单位分钟")
		table.BigInteger("electric_cents").Comment("电费，单位分")
		table.BigInteger("service_cents").Comment("服务费，单位分")
		table.BigInteger("total_cents").Comment("总金额，单位分")
		table.BigInteger("discount_cents").Default(0).Comment("订单优惠抵扣金额，单位分")
		table.TinyInteger("charge_mode").Unsigned().Comment("设备协议充电模式码，由协议适配器解释")
		table.SmallInteger("charge_quantity").Unsigned().Comment("下发设备的充电数量，单位由充电模式和协议适配器确定")
		table.Enum("status", "initiated", "paid", "expired", "closed", "refund_required").Default("initiated").Comment("当前业务状态；取值 initiated / paid / expired / closed / refund_required")
		table.String("active_port_code").Length(64).StoredAs("CASE WHEN `status` = 'initiated' THEN `port_code` ELSE NULL END").Comment("待支付意图占用的端口编码，用于约束同一端口仅一个有效预占")
		dt3(table, "expires_at").Comment("到期时间")
		dt3(table, "paid_at").Nullable().Comment("支付完成时间")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		table.BigInteger("charge_order_id").Unsigned().Nullable().Comment("充电订单 ID")
		table.BigInteger("coupon_grant_id").Unsigned().Nullable().Comment("已发放优惠券 ID")
		table.BigInteger("active_coupon_grant_id").Unsigned().StoredAs("CASE WHEN `status` = 'initiated' AND `coupon_grant_id` IS NOT NULL THEN `coupon_grant_id` ELSE NULL END").Comment("待支付意图占用的优惠券发放记录 ID；空值表示未占用")
		table.BigInteger("offer_id").Unsigned().Nullable().Comment("在售充电套餐 ID")
		table.Primary("intent_id")
		table.Unique("user_id", "client_request_id").Name("uk_user_request")
		table.Unique("merchant_order_no").Name("uk_merchant_order")
		table.Unique("payment_order_id").Name("uk_payment_order")
		table.Unique("active_port_code").Name("uk_active_port")
		table.Unique("charge_order_id").Name("uk_charge_order")
		table.Unique("active_coupon_grant_id").Name("uk_active_coupon_grant")
		table.Index("port_code", "status", "expires_at").Name("idx_port_expiry")
		table.Index("status", "expires_at").Name("idx_expiry")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_prepay", func(table *schema.Blueprint) {
		stdTable(table, "预付支付确认结果")
		table.BigInteger("payment_order_id").Unsigned().Comment("支付订单 ID")
		table.JSON("params_json").Comment("支付渠道预支付参数 JSON")
		table.String("prepay_id").Length(128).Nullable().Comment("支付渠道预支付会话标识")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("payment_order_id")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_start_receipt", func(table *schema.Blueprint) {
		stdTable(table, "设备启动确认和幂等摘要")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.Char("command_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("设备指令 ID")
		table.Boolean("success").Comment("设备启动是否成功，0 否、1 是")
		table.BigInteger("port_id").Unsigned().Nullable().Comment("充电端口 ID")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.String("order_no").Length(64).Nullable().Comment("业务订单编号")
		table.String("device_id").Length(64).Nullable().Comment("设备全局唯一编号")
		table.TinyInteger("port_no").Unsigned().Nullable().Comment("设备充电端口号，从 1 开始")
		table.TinyInteger("result_code").Unsigned().Nullable().Comment("设备指令应答结果码")
		dt3(table, "occurred_at").Nullable().Comment("事件发生时间")
		table.Primary("charge_order_id")
		table.Unique("command_id").Name("uk_command")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_end_receipt", func(table *schema.Blueprint) {
		stdTable(table, "设备结束事件的幂等回执")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.String("stop_command_id").Length(36).Charset("utf8mb4").Collation("utf8mb4_bin").Comment("设备停止命令 ID")
		table.JSON("meter_json").Comment("设备最终计量和停止原因 JSON")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("charge_order_id")
		table.Unique("stop_command_id").Name("uk_stop_command")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_fee_receipt", func(table *schema.Blueprint) {
		stdTable(table, "计费消费事件幂等回执")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.String("calculation_no").Length(64).Comment("新C充电订单对应B前缀编号；历史FEE计费编号保留")
		table.JSON("result_json").Comment("业务执行结果 JSON")
		table.BigInteger("shortfall_cents").Default(0).Comment("结算费用缺口，单位分")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("charge_order_id")
		table.Unique("calculation_no").Name("calculation_no")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_event_log", func(table *schema.Blueprint) {
		stdTable(table, "订单状态事件及时间线")
		table.ID().Comment("记录主键 ID")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.String("event_id").Length(64).Comment("事件唯一标识，用于追踪和幂等处理")
		table.String("event").Length(64).Comment("订单事件名称")
		table.String("actor").Length(128).Comment("事件操作方标识")
		table.String("detail").Length(512).Comment("事件详细说明")
		dt3(table, "occurred_at").UseCurrent().Comment("事件发生时间")
		table.Unique("event_id").Name("uk_event")
		table.Index("charge_order_id", "occurred_at", "id").Name("idx_order_time")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_bill", func(table *schema.Blueprint) {
		stdTable(table, "充电账单")
		table.ID().Comment("记录主键 ID")
		table.String("bill_no").Length(64).Comment("充电账单编号")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.BigInteger("payment_order_id").Unsigned().Nullable().Comment("支付订单 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.TinyInteger("port_no").Unsigned().Default(0).Comment("设备充电端口号，从 1 开始")
		table.BigInteger("electric_cents").Default(0).Comment("电费，单位分")
		table.BigInteger("service_cents").Default(0).Comment("服务费，单位分")
		table.BigInteger("total_cents").Default(0).Comment("总金额，单位分")
		table.BigInteger("prepaid_cents").Default(0).Comment("预付金额，单位分")
		table.BigInteger("refund_cents").Default(0).Comment("本次退款金额，单位分")
		table.BigInteger("shortfall_cents").Default(0).Comment("结算费用缺口，单位分")
		table.Decimal("charged_kwh", 12, 4).Nullable().Comment("累计充电电量，单位 kWh")
		table.Integer("charged_seconds").Unsigned().Nullable().Comment("累计充电时长，单位秒")
		table.Enum("status", "issued", "settled", "voided").Default("issued").Comment("当前业务状态；取值 issued / settled / voided")
		dt3(table, "issued_at").UseCurrent().Comment("账单签发时间")
		dt3(table, "settled_at").Nullable().Comment("账单结算时间")
		table.Unique("charge_order_id").Name("uk_order")
		table.Unique("bill_no").Name("uk_bill_no")
		table.Index("user_id", "issued_at").Name("idx_user")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_bill_read", func(table *schema.Blueprint) {
		stdTable(table, "账单已读标记")
		table.BigInteger("bill_id").Unsigned().Comment("充电账单 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		dt3(table, "read_at").UseCurrent().Comment("账单阅读时间")
		table.Primary("bill_id")
		table.Index("user_id").Name("idx_user")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_billing_cutoff", func(table *schema.Blueprint) {
		collation0900Table(table, "订单首次计费截止点")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		dt3(table, "cutoff_at").Comment("首次计费截止时间")
		table.String("reason").Length(64).Comment("业务处理或异常原因")
		table.BigInteger("electric_cents").Nullable().Comment("预算耗尽时冻结的实收电费，单位分")
		table.BigInteger("service_cents").Nullable().Comment("预算耗尽时冻结的实收服务费，单位分")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("charge_order_id")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_billing_job", func(table *schema.Blueprint) {
		collation0900Table(table, "待结算订单任务及重试状态")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.Enum("status", "pending", "manual_review", "done").Default("pending").Comment("当前业务状态；取值 pending / manual_review / done")
		table.BigInteger("generation").Unsigned().Default(0).Comment("计费任务代际，失败状态转换与人工金额或计量重新排队时递增，旧派发不得覆盖")
		table.Integer("attempts").Unsigned().Default(0).Comment("已尝试执行次数")
		dt3(table, "next_attempt_at").UseCurrent().Comment("下次执行尝试时间")
		table.String("last_error").Length(255).Nullable().Comment("最近一次执行错误信息")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		table.Primary("charge_order_id")
		table.Index("status", "next_attempt_at").Name("idx_due")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_manual_settlement", func(table *schema.Blueprint) {
		collation0900Table(table, "无法自动计量时的人工最终结算与审计")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.Char("request_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("幂等请求 ID")
		table.BigInteger("actor_id").Unsigned().Comment("操作人 ID")
		table.BigInteger("electric_cents").Comment("电费，单位分")
		table.BigInteger("service_cents").Comment("服务费，单位分")
		table.String("reason").Length(1000).Comment("业务处理或异常原因")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("charge_order_id")
		table.Unique("request_id").Name("request_id")
	}); err != nil {
		return err
	}

	return schema.Create(ctx, "charge_meter_review", func(table *schema.Blueprint) {
		collation0900Table(table, "充电计量异常核对")
		table.ID().Comment("记录主键 ID")
		table.Char("request_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("幂等请求 ID")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.JSON("original_json").Comment("待核实的原始计量数据 JSON")
		table.JSON("corrected_json").Comment("人工修正后的计量数据 JSON")
		table.String("reason").Length(500).Comment("业务处理或异常原因")
		table.Enum("status", "awaiting_second", "approved", "rejected").Default("awaiting_second").Comment("当前业务状态；取值 awaiting_second / approved / rejected")
		table.BigInteger("first_reviewer_id").Unsigned().Comment("一级审核管理员 ID")
		table.BigInteger("second_reviewer_id").Unsigned().Nullable().Comment("二级审核管理员 ID")
		table.String("reject_reason").Length(500).Nullable().Comment("拒绝申请的原因")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "reviewed_at").Nullable().Comment("审核完成时间")
		table.Unique("request_id").Name("uk_request")
		table.Index("charge_order_id", "id").Name("idx_order")
		table.Check("charge_meter_review_chk_1", "second_reviewer_id IS NULL OR second_reviewer_id <> first_reviewer_id")
	})
}
