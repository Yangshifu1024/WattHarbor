package migrations

import (
	"context"

	"go.laravel.com/schema"
)

// createCouponOpsTables 创建优惠券营销、设备报修、用户反馈、告警、公告、审计日志及导出任务表。
func createCouponOpsTables(ctx context.Context) error {
	if err := schema.Create(ctx, "coupon", func(table *schema.Blueprint) {
		stdTable(table, "优惠券模板")
		table.ID().Comment("记录主键 ID")
		table.String("name").Length(128).Comment("业务名称")
		table.JSON("name_i18n").Nullable().Comment("按语言保存的名称文案 JSON")
		table.Enum("discount_type", "amount", "percentage", "time_free").Comment("优惠计算类型；取值 amount / percentage / time_free")
		table.BigInteger("discount_value_cents").Nullable().Comment("amount 模式:减 N 分，单位分")
		table.Decimal("discount_percent", 5, 2).Nullable().Comment("percentage 模式:N% 折扣")
		table.BigInteger("min_charge_cents").Default(0).Comment("最低消费门槛，单位分")
		table.Integer("valid_hours").Unsigned().Default(24).Comment("领取后有效小时")
		table.Integer("total_quota").Unsigned().Default(0).Comment("0=无限")
		table.Integer("per_user_quota").Unsigned().Default(1).Comment("单个用户可领取的优惠券数量上限")
		table.Enum("status", "active", "disabled").Default("active").Comment("当前业务状态；取值 active / disabled")
		dt3(table, "start_at").Nullable().Comment("有效期开始时间")
		dt3(table, "end_at").Nullable().Comment("有效期结束时间")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.BigInteger("deleted_by").Unsigned().Nullable().Comment("删除人 ID")
		table.Integer("free_minutes").Unsigned().Nullable().Comment("优惠券免费充电时长，单位分钟")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "coupon_activity_rule", func(table *schema.Blueprint) {
		stdTable(table, "优惠券活动规则及版本")
		table.ID().Comment("记录主键 ID")
		table.String("name").Length(128).Comment("业务名称")
		table.Enum("trigger_type", "first_recharge", "invite_reward", "threshold_redeem", "holiday").Comment("优惠券活动触发方式；取值 first_recharge / invite_reward / threshold_redeem / holiday")
		table.BigInteger("coupon_id").Unsigned().Comment("优惠券模板 ID")
		table.BigInteger("inviter_coupon_id").Unsigned().Nullable().Comment("邀请奖励优惠券模板 ID")
		table.BigInteger("threshold_cents").Default(0).Comment("活动触发金额门槛，单位分")
		table.Integer("max_grants").Default(0).Comment("活动最多发券数量")
		table.Integer("per_user_limit").Default(1).Comment("同一用户可参与活动的次数上限")
		table.Enum("status", "active", "disabled").Default("active").Comment("当前业务状态；取值 active / disabled")
		dt3(table, "start_at").Comment("有效期开始时间")
		dt3(table, "end_at").Comment("有效期结束时间")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.BigInteger("deleted_by").Unsigned().Nullable().Comment("删除人 ID")
		table.Index("trigger_type", "status", "start_at", "end_at").Name("idx_activity_rule_active")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "coupon_grant", func(table *schema.Blueprint) {
		stdTable(table, "优惠券发放记录")
		table.ID().Comment("记录主键 ID")
		table.BigInteger("coupon_id").Unsigned().Comment("优惠券模板 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.Enum("grant_source", "register", "activity", "invite", "manual", "invite_reward").Comment("优惠券发放来源；取值 register / activity / invite / manual / invite_reward")
		table.Enum("status", "unused", "used", "expired", "reserved").Default("unused").Comment("当前业务状态；取值 unused / used / expired / reserved")
		table.BigInteger("used_payment_order_id").Unsigned().Nullable().Comment("使用该优惠券的支付订单 ID")
		dt3(table, "used_at").Nullable().Comment("优惠券使用时间")
		table.Char("reserved_intent_id").Length(36).Charset("ascii").Collation("ascii_bin").Nullable().Comment("预占该券的支付意图 ID；未预占时为空")
		dt3(table, "expired_at").Comment("失效时间")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.Char("source_event_id").Length(36).Charset("ascii").Collation("ascii_bin").Nullable().Comment("来源事件 ID")
		table.Unique("source_event_id").Name("uk_coupon_grant_source_event")
		table.Unique("reserved_intent_id").Name("uk_coupon_grant_reserved_intent")
		table.Index("user_id", "status").Name("idx_user_status")
		table.Index("coupon_id").Name("idx_coupon")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "coupon_grant_request", func(table *schema.Blueprint) {
		stdTable(table, "优惠券发放请求幂等回执")
		table.Char("request_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("幂等请求 ID")
		table.BigInteger("coupon_id").Unsigned().Comment("优惠券模板 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.BigInteger("coupon_grant_id").Unsigned().Comment("已发放优惠券 ID")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("request_id")
		table.Unique("coupon_grant_id").Name("uk_coupon_grant_request_grant")
		table.Index("coupon_id", "user_id").Name("idx_coupon_grant_request_coupon_user")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "coupon_redemption", func(table *schema.Blueprint) {
		stdTable(table, "优惠券核销记录")
		table.ID().Comment("记录主键 ID")
		table.BigInteger("coupon_id").Unsigned().Nullable().Comment("优惠券模板 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.String("biz_type").Length(32).Comment("关联业务类型")
		table.BigInteger("biz_id").Unsigned().Comment("关联业务 ID")
		table.BigInteger("discount_cents").Comment("订单优惠抵扣金额，单位分")
		table.String("order_no").Length(64).Nullable().Comment("业务订单编号")
		dt3(table, "redeemed_at").UseCurrent().Comment("优惠券核销时间")
		table.Unique("biz_type", "biz_id").Name("uk_coupon_redemption_biz")
		table.Index("biz_type", "biz_id").Name("idx_biz")
		table.Index("coupon_id").Name("idx_redemption_coupon")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "device_fault_report", func(table *schema.Blueprint) {
		stdTable(table, "设备报修")
		table.ID().Comment("记录主键 ID")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.BigInteger("user_id").Unsigned().Nullable().Comment("充电用户 ID")
		table.Enum("report_source", "user", "inspect", "monitor").Default("user").Comment("设备报修来源；取值 user / inspect / monitor")
		table.Enum("fault_type", "mechanical", "electrical", "communication", "display", "other").Comment("报修故障分类；取值 mechanical / electrical / communication / display / other")
		table.Text("description").Nullable().Comment("业务说明")
		table.JSON("images_json").Nullable().Comment("报修或反馈附件图片地址列表 JSON")
		table.Enum("status", "open", "dispatched", "fixed", "closed").Default("open").Comment("当前业务状态；取值 open / dispatched / fixed / closed")
		table.BigInteger("assigned_to").Unsigned().Nullable().Comment("指派处理人的管理员 ID")
		dt3(table, "resolved_at").Nullable().Comment("异常恢复或处理完成时间")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.Index("device_id", "status").Name("idx_device_status")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "device_fault_report_event", func(table *schema.Blueprint) {
		stdTable(table, "设备报修状态与巡检处理记录")
		table.ID().Comment("记录主键 ID")
		table.BigInteger("report_id").Unsigned().Comment("设备报修 ID")
		table.BigInteger("actor_id").Unsigned().Nullable().Comment("操作人 ID")
		table.Enum("event_type", "reported", "dispatched", "reassigned", "fixed", "closed", "migration_baseline").Comment("事件类型；取值 reported / dispatched / reassigned / fixed / closed / migration_baseline")
		table.String("from_status").Length(24).Nullable().Comment("流转前状态")
		table.String("to_status").Length(24).Nullable().Comment("流转后状态")
		table.BigInteger("assigned_to").Unsigned().Nullable().Comment("指派处理人的管理员 ID")
		table.String("note").Length(2000).Nullable().Comment("业务备注或处理说明")
		table.Boolean("user_visible").Default(true).Comment("流转记录是否对报修用户可见，0 否、1 是")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Index("report_id", "created_at", "id").Name("idx_fault_event_report_time")
		table.Index("actor_id", "created_at").Name("idx_fault_event_actor_time")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "feedback", func(table *schema.Blueprint) {
		stdTable(table, "评价/投诉")
		table.ID().Comment("记录主键 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.BigInteger("order_id").Unsigned().Nullable().Comment("充电订单 ID")
		table.String("device_id").Length(64).Nullable().Comment("设备全局唯一编号")
		table.TinyInteger("rating").Unsigned().Nullable().Comment("1-5 星")
		table.Enum("category", "rating", "complaint", "suggestion").Comment("反馈分类；取值 rating / complaint / suggestion")
		table.Text("content").Nullable().Comment("正文内容")
		table.JSON("images_json").Nullable().Comment("报修或反馈附件图片地址列表 JSON")
		table.Enum("status", "pending", "processed", "closed").Default("pending").Comment("当前业务状态；取值 pending / processed / closed")
		table.BigInteger("replied_by").Unsigned().Nullable().Comment("回复人 ID")
		dt3(table, "replied_at").Nullable().Comment("用户反馈回复时间")
		table.Text("reply_content").Nullable().Comment("后台对用户反馈的回复内容")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.Index("user_id", "created_at").Name("idx_user_created")
		table.Index("order_id").Name("idx_feedback_order")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "alert_event", func(table *schema.Blueprint) {
		stdTable(table, "告警事件")
		table.ID().Comment("记录主键 ID")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.BigInteger("rule_id").Unsigned().Nullable().Comment("历史阈值规则 ID；当前设备上报告警为 NULL")
		table.Enum("severity", "warning", "critical", "fatal").Default("warning").Comment("告警严重程度；取值 warning / critical / fatal")
		table.String("metric").Length(64).Comment("告警指标；smoke 烟雾、high_temperature 高温、device_fault 设备故障、port_fault_N 端口故障")
		table.Decimal("value", 18, 6).Nullable().Comment("告警观测值；设备故障时为协议故障码")
		table.String("threshold").Length(64).Nullable().Comment("历史阈值规则触发阈值；当前设备上报告警为 NULL")
		table.Enum("status", "active", "acknowledged", "resolved", "auto_resolved").Default("active").Comment("当前业务状态；取值 active / acknowledged / resolved / auto_resolved")
		table.BigInteger("acked_by").Unsigned().Nullable().Comment("确认人 ID")
		dt3(table, "acked_at").Nullable().Comment("确认时间")
		dt3(table, "resolved_at").Nullable().Comment("异常恢复或处理完成时间")
		table.Text("note").Nullable().Comment("业务备注或处理说明")
		table.String("event_id").Length(64).Nullable().Comment("告警来源事件标识；设备告警对应最近一次故障报告的事件键")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Index("device_id", "status").Name("idx_device_status")
		table.Index("event_id").Name("idx_event")
		table.Index("status", "resolved_at").Name("idx_status_resolved")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "announcement", func(table *schema.Blueprint) {
		stdTable(table, "公告")
		table.ID().Comment("记录主键 ID")
		table.String("title").Length(255).Comment("业务标题")
		table.JSON("title_i18n").Nullable().Comment("按语言保存的标题文案 JSON")
		table.Text("content").Comment("正文内容")
		table.JSON("content_i18n").Nullable().Comment("按语言保存的正文文案 JSON")
		table.Enum("scope", "global", "station", "city").Default("global").Comment("公告的可见范围；取值 global / station / city")
		table.JSON("target_ids").Nullable().Comment("公告目标对象 ID 列表 JSON")
		table.TinyInteger("priority").Unsigned().Default(0).Comment("显示或执行优先级")
		dt3(table, "start_at").Comment("有效期开始时间")
		dt3(table, "end_at").Nullable().Comment("有效期结束时间")
		table.Enum("status", "draft", "published", "expired").Default("draft").Comment("当前业务状态；取值 draft / published / expired")
		table.BigInteger("created_by").Unsigned().Comment("创建人 ID")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.Index("status", "start_at", "end_at").Name("idx_status_window")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "audit_log", func(table *schema.Blueprint) {
		stdTable(table, "审计日志")
		table.ID().Comment("记录主键 ID")
		table.BigInteger("actor_id").Unsigned().Comment("操作人 ID")
		table.String("actor_name").Length(64).Nullable().Comment("操作人名称快照")
		table.String("module").Length(64).Comment("功能模块标识")
		table.String("action").Length(64).Comment("操作动作")
		table.String("target_type").Length(64).Nullable().Comment("审计操作的目标资源类型")
		table.String("target_id").Length(64).Nullable().Comment("审计目标对象 ID")
		table.String("request_id").Length(64).Nullable().Comment("幂等请求 ID")
		table.JSON("before_json").Nullable().Comment("操作前的业务数据快照 JSON")
		table.JSON("after_json").Nullable().Comment("操作后的业务数据快照 JSON")
		table.String("client_ip").Length(45).Nullable().Comment("请求客户端 IP 地址")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Index("actor_id", "created_at").Name("idx_actor_time")
		table.Index("module", "action").Name("idx_module_action")
		table.Index("created_at").Name("idx_created_at")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "export_task", func(table *schema.Blueprint) {
		stdTable(table, "导出任务")
		table.ID().Comment("记录主键 ID")
		table.String("task_no").Length(64).Comment("后台任务编号")
		table.String("resource").Length(64).Comment("目标业务资源标识")
		table.Enum("file_format", "csv", "xlsx").Default("csv").Comment("导出文件格式；取值 csv / xlsx")
		table.Enum("status", "pending", "running", "completed", "failed", "expired").Default("pending").Comment("当前业务状态；取值 pending / running / completed / failed / expired")
		table.BigInteger("requested_by").Unsigned().Comment("任务发起管理员 ID")
		table.JSON("filter_json").Nullable().Comment("导出任务筛选条件 JSON")
		table.Integer("row_count").Unsigned().Default(0).Comment("导出的业务记录数量")
		table.String("file_path").Length(512).Nullable().Comment("导出文件保存路径")
		table.String("error_msg").Length(255).Nullable().Comment("执行错误信息")
		dt3(table, "expires_at").Nullable().Comment("到期时间")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "completed_at").Nullable().Comment("任务完成时间")
		table.Unique("task_no").Name("uk_task_no")
		table.Index("status", "expires_at").Name("idx_status")
		table.Index("requested_by", "created_at").Name("idx_requester")
	}); err != nil {
		return err
	}

	return nil
}
