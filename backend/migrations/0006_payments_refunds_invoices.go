package migrations

import (
	"context"

	"go.laravel.com/schema"
)

// createPaymentRefundInvoiceTables 创建支付订单、支付回调幂等、退款及发票相关表。
func createPaymentRefundInvoiceTables(ctx context.Context) error {
	if err := schema.Create(ctx, "payment_order", func(table *schema.Blueprint) {
		stdTable(table, "支付订单(支持 charge / wallet_recharge)")
		table.ID().Comment("记录主键 ID")
		table.String("order_no").Length(64).Comment("P+独立Snowflake支付单号；历史编号保留")
		table.Enum("biz_type", "charge", "wallet_recharge").Comment("关联业务类型；取值 charge / wallet_recharge")
		table.BigInteger("biz_id").Unsigned().Comment("关联 charge_order.id 或 wallet_txn.id")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.Enum("pay_method", "wechat", "balance", "mixed", "coupon").Comment("订单支付方式；取值 wechat / balance / mixed / coupon")
		table.BigInteger("total_cents").Comment("订单总金额(分)，单位分")
		table.BigInteger("paid_cents").Default(0).Comment("已支付金额，单位分")
		table.BigInteger("refunded_cents").Default(0).Comment("累计已退款金额，单位分")
		table.String("wechat_transaction_id").Length(64).Nullable().Comment("微信侧 transaction_id")
		table.Enum("status", "initiated", "paid", "closed", "refunded", "partial_refunded", "failed").Default("initiated").Comment("当前业务状态；取值 initiated / paid / closed / refunded / partial_refunded / failed")
		dt3(table, "paid_at").Nullable().Comment("支付完成时间")
		dt3(table, "closed_at").Nullable().Comment("订单关闭时间")
		dt3(table, "expired_at").Nullable().Comment("失效时间")
		table.String("failure_reason").Length(255).Nullable().Comment("业务执行失败原因")
		table.String("client_ip").Length(45).Nullable().Comment("请求客户端 IP 地址")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.BigInteger("deleted_by").Unsigned().Nullable().Comment("删除人 ID")
		table.BigInteger("discount_cents").Default(0).Comment("订单优惠抵扣金额，单位分")
		table.BigInteger("coupon_grant_id").Unsigned().Nullable().Comment("已发放优惠券 ID")
		table.Unique("order_no").Name("uk_order_no")
		table.Unique("wechat_transaction_id").Name("uk_wechat_txn")
		table.Index("biz_type", "biz_id").Name("idx_biz")
		table.Index("user_id", "created_at").Name("idx_user_created")
		table.Index("status").Name("idx_status")
		table.Check("chk_payment_amounts", "total_cents >= 0 AND paid_cents >= 0 AND refunded_cents >= 0 AND refunded_cents <= paid_cents AND paid_cents <= total_cents")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "payment_callback_idempotent", func(table *schema.Blueprint) {
		stdTable(table, "微信支付回调幂等(30 天保留)")
		table.ID().Comment("记录主键 ID")
		table.String("wechat_transaction_id").Length(64).Comment("微信支付渠道交易编号")
		dt3(table, "processed_at").UseCurrent().Comment("事件处理完成时间")
		table.String("request_digest").Length(128).Nullable().Comment("支付回调请求内容摘要")
		table.Unique("wechat_transaction_id").Name("uk_txn")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "refund_record", func(table *schema.Blueprint) {
		stdTable(table, "退款记录")
		table.ID().Comment("记录主键 ID")
		table.String("refund_no").Length(64).Comment("退款业务编号")
		table.BigInteger("payment_order_id").Unsigned().Comment("支付订单 ID")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.Enum("biz_type", "charge", "wallet_recharge").Comment("关联业务类型；取值 charge / wallet_recharge")
		table.BigInteger("biz_id").Unsigned().Comment("退款关联的原支付业务 ID")
		table.BigInteger("refund_cents").Comment("本次退款金额，单位分")
		table.String("reason").Length(255).Nullable().Comment("业务处理或异常原因")
		table.Enum("status", "pending", "processing", "success", "failed", "rejected").Default("pending").Comment("当前业务状态；取值 pending / processing / success / failed / rejected")
		table.Integer("retry_count").Unsigned().Default(0).Comment("已执行重试次数")
		table.String("wechat_refund_id").Length(64).Nullable().Comment("微信支付渠道退款编号")
		table.BigInteger("claimed_by").Unsigned().Nullable().Comment("退款任务领取执行者标识")
		dt3(table, "claimed_at").Nullable().Comment("退款任务领取时间")
		dt3(table, "completed_at").Nullable().Comment("任务完成时间")
		table.String("failure_reason").Length(255).Nullable().Comment("业务执行失败原因")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.BigInteger("deleted_by").Unsigned().Nullable().Comment("删除人 ID")
		table.Enum("execution_policy", "manual_review", "automatic").Default("manual_review").Comment("退款渠道执行策略；取值 manual_review / automatic")
		dt3(table, "next_attempt_at").UseCurrent().Comment("下次执行尝试时间")
		table.Unique("refund_no").Name("uk_refund_no")
		table.Index("payment_order_id").Name("idx_payment")
		table.Index("status").Name("idx_status")
		table.Index("execution_policy", "status", "next_attempt_at").Name("idx_refund_dispatch")
		table.Check("chk_refund_amount", "refund_cents > 0")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "refund_rejection", func(table *schema.Blueprint) {
		stdTable(table, "退款拒绝原因记录")
		table.BigInteger("refund_record_id").Unsigned().Comment("退款记录 ID")
		table.BigInteger("actor_id").Unsigned().Comment("操作人 ID")
		table.String("reason").Length(255).Comment("业务处理或异常原因")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("refund_record_id")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "refund_review", func(table *schema.Blueprint) {
		stdTable(table, "退款审核过程")
		table.BigInteger("refund_record_id").Unsigned().Comment("退款记录 ID")
		table.JSON("snapshot_json").Comment("业务审核或规则配置快照 JSON")
		table.BigInteger("first_signer").Unsigned().Comment("一级退款审核管理员 ID")
		table.String("first_comment").Length(255).Comment("一级退款审核意见")
		table.BigInteger("second_signer").Unsigned().Nullable().Comment("二级退款审核管理员 ID")
		table.String("second_comment").Length(255).Nullable().Comment("二级退款审核意见")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "approved_at").Nullable().Comment("审核通过时间")
		table.Primary("refund_record_id")
		table.Check("refund_review_chk_1", "second_signer IS NULL OR second_signer <> first_signer")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "refund_success_receipt", func(table *schema.Blueprint) {
		stdTable(table, "退款成功的幂等确认")
		table.BigInteger("refund_record_id").Unsigned().Comment("退款记录 ID")
		table.String("wechat_refund_id").Length(64).Charset("ascii").Collation("ascii_bin").Comment("微信支付渠道退款编号")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("refund_record_id")
		table.Unique("wechat_refund_id").Name("wechat_refund_id")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "manual_refund_request", func(table *schema.Blueprint) {
		stdTable(table, "人工退款申请及审核")
		table.Char("request_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("幂等请求 ID")
		table.JSON("payload_json").Comment("任务执行或投递载荷 JSON")
		table.String("refund_no").Length(64).Nullable().Comment("退款业务编号")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("request_id")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "invoice_request", func(table *schema.Blueprint) {
		stdTable(table, "发票申请")
		table.ID().Comment("记录主键 ID")
		table.String("invoice_no").Length(64).Comment("已开具的发票号码")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.Enum("biz_type", "charge", "wallet_recharge").Comment("关联业务类型；取值 charge / wallet_recharge")
		table.BigInteger("biz_id").Unsigned().Comment("关联业务 ID")
		table.BigInteger("total_cents").Comment("总金额，单位分")
		table.Enum("invoice_type", "normal", "vat_special").Default("normal").Comment("申请发票类型；取值 normal / vat_special")
		table.String("title").Length(255).Comment("发票抬头")
		table.String("tax_no").Length(64).Nullable().Comment("发票抬头的纳税人识别号")
		table.String("email").Length(128).Nullable().Comment("联系邮箱")
		table.Enum("review_status", "pending", "approved", "rejected", "issued").Default("pending").Comment("审核状态；取值 pending / approved / rejected / issued")
		table.BigInteger("reviewed_by").Unsigned().Nullable().Comment("审核人 ID")
		dt3(table, "reviewed_at").Nullable().Comment("审核完成时间")
		table.String("reject_reason").Length(255).Nullable().Comment("拒绝申请的原因")
		table.String("invoice_url").Length(512).Nullable().Comment("发票文件访问 URL")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.Unique("invoice_no").Name("uk_invoice_no")
		table.Unique("biz_type", "biz_id").Name("uk_invoice_active")
		table.Index("user_id", "created_at").Name("idx_user_created")
		table.Index("review_status").Name("idx_review")
	}); err != nil {
		return err
	}

	return schema.Create(ctx, "invoice_admin_review", func(table *schema.Blueprint) {
		stdTable(table, "发票审核记录")
		table.BigInteger("invoice_request_id").Unsigned().Comment("发票申请 ID")
		table.Enum("review_status", "awaiting_second", "approved", "rejected").Comment("审核状态；取值 awaiting_second / approved / rejected")
		table.BigInteger("first_reviewer_id").Unsigned().Nullable().Comment("一级审核管理员 ID")
		table.BigInteger("second_reviewer_id").Unsigned().Nullable().Comment("二级审核管理员 ID")
		table.String("invoice_url").Length(512).Nullable().Comment("发票文件访问 URL")
		table.String("reject_reason").Length(255).Nullable().Comment("拒绝申请的原因")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		table.Primary("invoice_request_id")
		table.Check("invoice_admin_review_chk_1", "second_reviewer_id IS NULL OR second_reviewer_id <> first_reviewer_id")
	})
}
