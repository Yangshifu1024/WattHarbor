package migrations

import (
	"context"

	"go.laravel.com/schema"
)

// createOnlineCardTables 创建在线卡绑定、操作审计、刷卡充电会话与操作幂等表。
func createOnlineCardTables(ctx context.Context) error {
	if err := schema.Create(ctx, "online_card", func(table *schema.Blueprint) {
		collation0900Table(table, "用户在线卡绑定和挂失状态")
		table.ID().Comment("记录主键 ID")
		table.String("card_no").Length(64).Charset("ascii").Collation("ascii_bin").Comment("在线卡卡号")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.Enum("status", "active", "lost", "disabled", "unbound").Default("active").Comment("当前业务状态；取值 active / lost / disabled / unbound")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		table.Unique("card_no").Name("card_no")
		table.Index("user_id", "status").Name("idx_user")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "online_card_audit", func(table *schema.Blueprint) {
		collation0900Table(table, "在线卡操作审计")
		table.ID().Comment("记录主键 ID")
		table.BigInteger("card_id").Unsigned().Comment("在线卡 ID")
		table.BigInteger("actor_id").Unsigned().Comment("操作人 ID")
		table.String("action").Length(32).Comment("操作动作")
		table.String("detail").Length(1000).Comment("事件详细说明")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "card_charge", func(table *schema.Blueprint) {
		collation0900Table(table, "在线卡充电会话与累计购买时长")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.BigInteger("card_id").Unsigned().Comment("在线卡 ID")
		table.String("port_code").Length(64).Comment("充电端口二维码唯一编码")
		table.String("active_port").Length(64).Nullable().Comment("当前在线卡充电占用的端口编码，结束后清空以释放唯一占用")
		table.BigInteger("paid_cents").Comment("已支付金额，单位分")
		table.SmallInteger("purchased_minutes").Unsigned().Comment("在线卡会话累计购买时长，单位分钟")
		table.SmallInteger("max_minutes").Unsigned().Comment("本次在线卡会话允许累计购买的时长上限，单位分钟")
		table.String("card_no").Length(64).Charset("ascii").Collation("ascii_bin").Comment("在线卡卡号")
		table.BigInteger("wallet_after_cents").Comment("在线卡扣款后的钱包余额，单位分")
		table.JSON("package_json").Comment("在线卡购买的冻结套餐快照 JSON")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("charge_order_id")
		table.Unique("active_port").Name("active_port")
	}); err != nil {
		return err
	}

	return schema.Create(ctx, "card_operation", func(table *schema.Blueprint) {
		collation0900Table(table, "在线卡刷卡操作幂等结果和扣款记录")
		table.Char("operation_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("在线卡操作 ID")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.String("event_id").Length(128).Charset("ascii").Collation("ascii_bin").Comment("事件唯一标识，用于追踪和幂等处理")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.BigInteger("card_id").Unsigned().Comment("在线卡 ID")
		table.Enum("kind", "start", "extend").Comment("在线卡刷卡操作；start 启动充电、extend 增加时长")
		table.BigInteger("price_cents").Comment("销售价格，单位分")
		table.SmallInteger("minutes").Unsigned().Comment("本次在线卡操作购买的时长，单位分钟")
		table.Enum("status", "confirming", "confirmed", "failed").Default("confirming").Comment("当前业务状态；取值 confirming / confirmed / failed")
		table.String("failure_reason").Length(255).Nullable().Comment("业务执行失败原因")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "confirmed_at").Nullable().Comment("业务确认时间")
		table.Primary("operation_id")
		table.Unique("device_id", "event_id").Name("uk_device_event")
		table.Index("charge_order_id", "status").Name("idx_order")
	})
}
