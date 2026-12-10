package migrations

import (
	"context"

	"go.laravel.com/db"
)

// reconcileChargeBillRefunds 补齐此前在渠道退款成功前签发的账单，只匹配同订单、同支付单、同用户的微信账单。
func reconcileChargeBillRefunds(ctx context.Context) error {
	_, err := db.Exec(ctx, `UPDATE payment_order p STRAIGHT_JOIN charge_bill b
		ON b.charge_order_id=p.biz_id AND b.payment_order_id=p.id AND b.user_id=p.user_id
		SET b.refund_cents=p.refunded_cents
		WHERE p.biz_type='charge' AND p.pay_method='wechat' AND p.refunded_cents>b.refund_cents`)
	return err
}
