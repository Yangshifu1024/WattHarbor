package migrations

import (
	"context"

	"go.laravel.com/db"
)

// scopeInvoiceActiveApplication 保留历史申请，只约束每笔业务的一条有效申请。
func scopeInvoiceActiveApplication(ctx context.Context) error {
	// 在同一条 MySQL DDL 里替换索引，避免出现无唯一约束的窗口。
	_, err := db.Exec(ctx, `ALTER TABLE invoice_request
		ADD COLUMN active_marker TINYINT UNSIGNED GENERATED ALWAYS AS
			(IF(deleted_at IS NULL AND review_status <> 'rejected', 1, NULL)) VIRTUAL
			COMMENT '有效发票申请标记；驳回或软删除为空，不占用唯一约束',
		DROP INDEX uk_invoice_active,
		ADD UNIQUE INDEX uk_invoice_active (biz_type, biz_id, active_marker) COMMENT '每笔业务仅允许一条有效发票申请'`)
	return err
}
