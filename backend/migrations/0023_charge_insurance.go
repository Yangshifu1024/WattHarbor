package migrations

import (
	"context"

	"go.laravel.com/db"
	"go.laravel.com/schema"
)

// addChargeInsuranceSchema 新增充电保险（安心保障）全局配置、站点开关、保费冻结与退保排他约束。
func addChargeInsuranceSchema(ctx context.Context) error {
	if _, err := db.Exec(ctx, `ALTER TABLE station
		ADD COLUMN insurance_enabled TINYINT(1) NOT NULL DEFAULT 1
		COMMENT '站点是否允许充电保险投保；0=关闭，1=开启' AFTER status`); err != nil {
		return err
	}

	if err := schema.Create(ctx, "insurance_setting", func(table *schema.Blueprint) {
		stdTable(table, "平台全局充电保险（安心保障）配置")
		table.TinyInteger("id").Unsigned().Comment("单例配置主键，固定为 1")
		table.Boolean("enabled").Default(true).Comment("平台全局充电保险总开关；0=关闭，1=开启")
		table.BigInteger("payout_cents").Unsigned().Default(200000).Comment("平台级最高赔付保障上限，单位分")
		table.BigInteger("updated_by").Unsigned().Nullable().Comment("最后更新管理员 ID")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		table.Primary("id")
	}); err != nil {
		return err
	}

	if _, err := db.Exec(ctx, `INSERT INTO insurance_setting (id, enabled, payout_cents)
		VALUES (1, 1, 200000)
		ON DUPLICATE KEY UPDATE id = id`); err != nil {
		return err
	}

	if _, err := db.Exec(ctx, `ALTER TABLE charge_payment_intent
		ADD COLUMN buy_insurance TINYINT(1) NOT NULL DEFAULT 0 COMMENT '用户下单时是否勾选充电保险；0=未投保，1=投保' AFTER offer_id,
		ADD COLUMN insurance_fee_cents BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '冻结的单笔充电保费，单位分' AFTER buy_insurance,
		ADD COLUMN insurance_payout_cents BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '冻结的单笔最高赔付保障上限，单位分' AFTER insurance_fee_cents`); err != nil {
		return err
	}

	if _, err := db.Exec(ctx, `ALTER TABLE charge_order
		ADD COLUMN insurance_fee_cents BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '订单冻结充电保费，单位分' AFTER discount_cents,
		ADD COLUMN insurance_payout_cents BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '订单冻结最高赔付保障上限，单位分' AFTER insurance_fee_cents`); err != nil {
		return err
	}

	if _, err := db.Exec(ctx, `ALTER TABLE charge_bill
		ADD COLUMN insurance_fee_cents BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '账单计入的充电保费，单位分' AFTER service_cents`); err != nil {
		return err
	}

	_, err := db.Exec(ctx, `ALTER TABLE refund_record
		ADD COLUMN insurance_fee_cents BIGINT NOT NULL DEFAULT 0 COMMENT '本次退款中包含的充电保险保费金额，单位分；仅取 0 或该单完整保费金额，无部分退保' AFTER refund_cents,
		ADD COLUMN active_insurance_refund_marker TINYINT UNSIGNED GENERATED ALWAYS AS
			(IF(deleted_at IS NULL AND insurance_fee_cents > 0 AND status IN ('pending', 'processing', 'success'), 1, NULL)) VIRTUAL
			COMMENT '有效含退保占用标记；仅处理中或已成功的含退保退款非空',
		ADD CONSTRAINT chk_refund_insurance_fee CHECK (insurance_fee_cents >= 0 AND insurance_fee_cents <= refund_cents),
		ADD UNIQUE INDEX uk_payment_active_insurance_refund (payment_order_id, active_insurance_refund_marker)
			COMMENT '同一支付单仅允许一条处理中或已成功的含退保退款记录'`)
	return err
}
