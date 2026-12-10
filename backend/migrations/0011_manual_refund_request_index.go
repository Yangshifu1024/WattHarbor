package migrations

import (
	"context"

	"go.laravel.com/schema"
)

// indexManualRefundRequests 支持退款列表与审核按退款单号查询发起人。重复历史数据由审核入口拒绝。
func indexManualRefundRequests(ctx context.Context) error {
	const tableName = "manual_refund_request"
	const indexName = "idx_manual_refund_number"
	exists, err := schema.HasIndex(ctx, tableName, indexName)
	if err != nil || exists {
		return err
	}
	return schema.Alter(ctx, tableName, func(table *schema.Blueprint) {
		table.Index("refund_no").Name(indexName)
	})
}
