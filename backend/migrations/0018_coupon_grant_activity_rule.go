package migrations

import (
	"context"

	"go.laravel.com/db"
)

// addCouponGrantActivityRule 保存活动发放的规则归属，未归属的历史记录保留空值。
func addCouponGrantActivityRule(ctx context.Context) error {
	_, err := db.Exec(ctx, `ALTER TABLE coupon_grant
		ADD COLUMN activity_rule_id BIGINT UNSIGNED NULL COMMENT '活动规则主键；非活动发放或历史未记录归属时为空',
		ADD INDEX idx_coupon_grant_rule (coupon_id, activity_rule_id, user_id) COMMENT '按活动规则与用户核对发放额度'`)
	return err
}
