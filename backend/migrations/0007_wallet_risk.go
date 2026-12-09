package migrations

import (
	"context"

	"go.laravel.com/db"
	"go.laravel.com/schema"
)

// createWalletRiskTables 创建钱包账户、资金流水、充值/退款幂等申请及风控冻结审核相关表。
func createWalletRiskTables(ctx context.Context) error {
	if err := schema.Create(ctx, "wallet_account", func(table *schema.Blueprint) {
		stdTable(table, "钱包账户(1:1 with user)")
		table.ID().Comment("记录主键 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.BigInteger("balance_cents").Default(0).Comment("余额(分)，单位分")
		table.BigInteger("frozen_cents").Default(0).Comment("冻结金额(提现中)，单位分")
		table.Enum("status", "active", "frozen").Default("active").Comment("当前业务状态；取值 active / frozen")
		table.BigInteger("version").Unsigned().Default(0).Comment("乐观锁")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.BigInteger("deleted_by").Unsigned().Nullable().Comment("删除人 ID")
		// MySQL 唯一索引允许多个 NULL，通过生成列约束每个用户仅能有一个未删除钱包。
		table.TinyInteger("live_marker").Unsigned().VirtualAs("IF(`deleted_at` IS NULL, 1, NULL)").Nullable().Comment("活钱包标记，仅用于唯一约束")
		table.Unique("user_id", "deleted_at").Name("uk_user")
		table.Unique("user_id", "live_marker").Name("uk_user_live")
		table.Check("chk_wallet_amounts", "balance_cents >= 0 AND frozen_cents >= 0 AND frozen_cents <= balance_cents")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "wallet_txn", func(table *schema.Blueprint) {
		stdTable(table, "钱包流水")
		table.ID().Comment("记录主键 ID")
		table.String("txn_no").Length(64).Comment("钱包资金流水编号")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.BigInteger("wallet_account_id").Unsigned().Comment("钱包账户 ID")
		table.Enum("direction", "in", "out").Comment("资金流向，in 入账、out 出账；取值 in / out")
		table.BigInteger("amount_cents").Comment("金额，单位分")
		table.BigInteger("balance_after_cents").Comment("交易后的钱包余额，单位分")
		table.Enum("biz_type", "recharge", "pay", "refund", "gift", "freeze", "unfreeze", "adjust").Comment("关联业务类型；取值 recharge / pay / refund / gift / freeze / unfreeze / adjust")
		table.String("biz_ref").Length(64).Nullable().Comment("关联业务单号")
		table.String("note").Length(255).Nullable().Comment("业务备注或处理说明")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Unique("txn_no").Name("uk_txn_no")
		table.Index("user_id", "created_at").Name("idx_user_time")
		table.Check("chk_wallet_txn_amounts", "amount_cents > 0 AND balance_after_cents >= 0")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "wallet_recharge_request", func(table *schema.Blueprint) {
		stdTable(table, "钱包充值请求幂等键")
		table.Char("request_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("幂等请求 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.BigInteger("amount_cents").Comment("金额，单位分")
		table.BigInteger("payment_order_id").Unsigned().Nullable().Comment("支付订单 ID")
		table.JSON("request_json").Nullable().Comment("业务请求参数快照 JSON")
		table.String("prepay_id").Length(255).Nullable().Comment("支付渠道预支付会话标识")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("request_id")
	}); err != nil {
		return err
	}
	if _, err := db.Exec(ctx, "ALTER TABLE `wallet_recharge_request` ADD INDEX `idx_payment_order` (`payment_order_id`) COMMENT '支付回调定位并锁定所属充值申请，避免扫描无关申请'"); err != nil {
		return err
	}

	if err := schema.Create(ctx, "wallet_refund_request", func(table *schema.Blueprint) {
		stdTable(table, "钱包退款请求及处理结果")
		table.String("request_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("幂等请求 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.BigInteger("amount_cents").Comment("金额，单位分")
		table.String("reason").Length(255).Nullable().Comment("业务处理或异常原因")
		table.JSON("response_json").Nullable().Comment("业务处理响应快照 JSON")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("request_id")
		table.Index("user_id", "created_at").Name("idx_user_time")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "wallet_refund_part", func(table *schema.Blueprint) {
		stdTable(table, "钱包退款按原支付渠道拆分明细")
		table.BigInteger("refund_record_id").Unsigned().Comment("退款记录 ID")
		table.String("request_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("幂等请求 ID")
		table.BigInteger("wallet_account_id").Unsigned().Comment("钱包账户 ID")
		table.BigInteger("amount_cents").Comment("金额，单位分")
		table.Boolean("settled").Default(false).Comment("退款分摊是否已结算，0 否、1 是")
		table.Primary("refund_record_id")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "risk_freeze_log", func(table *schema.Blueprint) {
		stdTable(table, "风控冻结记录(本期仅频次触发)")
		table.ID().Comment("记录主键 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.String("trigger_rule").Length(64).Comment("触发冻结的风控规则名称")
		table.String("frozen_action").Length(64).Comment("风控冻结限制的业务操作")
		table.String("reason").Length(255).Nullable().Comment("业务处理或异常原因")
		table.Integer("window_minutes").Unsigned().Nullable().Comment("风控统计窗口长度，单位分钟")
		table.Integer("threshold_value").Unsigned().Nullable().Comment("触发风控的阈值")
		table.Integer("actual_value").Unsigned().Nullable().Comment("触发风控时实际观测值")
		dt3(table, "unfreeze_at").Nullable().Comment("冻结解除时间")
		table.Enum("status", "frozen", "unfrozen").Default("frozen").Comment("当前业务状态；取值 frozen / unfrozen")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Index("user_id", "status").Name("idx_user_status")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "wallet_risk_freeze_link", func(table *schema.Blueprint) {
		stdTable(table, "钱包风控冻结关联")
		table.String("request_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("幂等请求 ID")
		table.BigInteger("freeze_id").Unsigned().Comment("风控冻结记录 ID")
		table.Primary("request_id")
		table.Unique("freeze_id").Name("freeze_id")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "wallet_risk_review", func(table *schema.Blueprint) {
		stdTable(table, "钱包风控审核记录")
		table.Char("request_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("幂等请求 ID")
		table.BigInteger("actor_id").Unsigned().Comment("操作人 ID")
		table.Boolean("approved").Comment("是否审核通过，0 否、1 是")
		table.String("comment").Length(255).Comment("操作或审核意见")
		table.JSON("response_json").Comment("业务处理响应快照 JSON")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("request_id")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "wallet_risk_release", func(table *schema.Blueprint) {
		stdTable(table, "钱包风控解除记录")
		table.String("request_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("幂等请求 ID")
		table.BigInteger("actor_id").Unsigned().Comment("操作人 ID")
		table.String("comment").Length(255).Comment("操作或审核意见")
		table.JSON("response_json").Comment("业务处理响应快照 JSON")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("request_id")
	}); err != nil {
		return err
	}

	return nil
}
