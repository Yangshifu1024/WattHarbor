package migrations

import (
	"context"

	"go.laravel.com/db"
	"go.laravel.com/schema"
)

// scheduleWechatPaymentRecovery 同一 DDL 添加查单时间与索引，允许 DDL 已成功而历史回填中断后重试。
func scheduleWechatPaymentRecovery(ctx context.Context) error {
	exists, err := schema.HasColumn(ctx, "charge_prepay", "next_query_at")
	if err != nil {
		return err
	}
	if !exists {
		if _, err := db.Exec(ctx, `ALTER TABLE charge_prepay
			ADD COLUMN next_query_at DATETIME(3) NULL COMMENT '下次微信主动查单时间（UTC），空表示无需查单',
			ADD INDEX idx_prepay_due (next_query_at,payment_order_id)`); err != nil {
			return err
		}
	}
	_, err = db.Exec(ctx, `UPDATE charge_prepay c JOIN payment_order p ON p.id=c.payment_order_id
		SET c.next_query_at=UTC_TIMESTAMP(3) WHERE c.next_query_at IS NULL AND p.status='initiated'
		AND p.pay_method='wechat' AND p.deleted_at IS NULL AND c.params_json->>'$.provider'='wechat_direct'`)
	return err
}
