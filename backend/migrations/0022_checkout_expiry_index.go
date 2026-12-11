package migrations

import (
	"context"

	"go.laravel.com/schema"
)

// indexCheckoutExpiry 支持按用户和状态顺序读取最早到期的一批意图，主键用于同一到期时间的排序。
func indexCheckoutExpiry(ctx context.Context) error {
	const tableName = "charge_payment_intent"
	const indexName = "idx_user_intent_expiry"
	exists, err := schema.HasIndex(ctx, tableName, indexName)
	if err != nil || exists {
		return err
	}
	return schema.Alter(ctx, tableName, func(table *schema.Blueprint) {
		table.Index("user_id", "status", "expires_at").Name(indexName)
	})
}
