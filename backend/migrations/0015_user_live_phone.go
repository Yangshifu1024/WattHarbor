package migrations

import (
	"context"

	"go.laravel.com/db"
)

// scopeUserPhoneUniqueness 保留历史手机号，约束未删除用户的手机号唯一。
func scopeUserPhoneUniqueness(ctx context.Context) error {
	_, err := db.Exec(ctx, "ALTER TABLE `user` "+`
		ADD COLUMN live_phone VARCHAR(11) GENERATED ALWAYS AS (IF(deleted_at IS NULL, phone, NULL)) VIRTUAL
			COMMENT '未删除用户的手机号；未绑定或已删除时为空',
		DROP INDEX uk_phone,
		ADD UNIQUE INDEX uk_phone (live_phone) COMMENT '有效用户的手机号唯一',
		ADD INDEX idx_user_phone (phone) COMMENT '支持后台按手机号搜索'`)
	return err
}
