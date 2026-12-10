package migrations

import (
	"context"

	"go.laravel.com/db"
)

// constrainAdminDataScopeOwner 将范围写入和已锁管理员账号串行化，即使此前没有范围记录。
func constrainAdminDataScopeOwner(ctx context.Context) error {
	_, err := db.Exec(ctx, `ALTER TABLE admin_data_scope ADD CONSTRAINT fk_admin_data_scope_owner
		FOREIGN KEY (admin_user_id) REFERENCES admin_user (id)`)
	return err
}
