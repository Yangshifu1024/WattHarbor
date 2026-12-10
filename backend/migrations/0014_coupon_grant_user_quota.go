package migrations

import (
	"context"

	"go.laravel.com/db"
)

// addCouponGrantUserQuotaIndex 让人工发券直接定位模板与用户的历史发放记录。
func addCouponGrantUserQuotaIndex(ctx context.Context) error {
	_, err := db.Exec(ctx, `ALTER TABLE coupon_grant ADD INDEX idx_coupon_grant_coupon_user
		(coupon_id,user_id) COMMENT '按模板与用户探查发放额度'`)
	return err
}
