// Package orderscope 定义后台读取、导出与操作充电订单共用的数据归属规则。
package orderscope

import (
	"context"
	"strings"

	"go.laravel.com/db"

	"wattharbor/internal/domain/identity/scope"
)

// Predicate 返回订单数据范围过滤及逐值绑定参数。alias 必须是调用者固定的订单表别名。
func Predicate(ds scope.DataScope, alias string) (string, []any) {
	stationSQL, stationArgs := ds.RestrictStations("scope_intent.station_id")
	vendorSQL, vendorArgs := ds.RestrictVendors("scope_device.vendor_id")
	if stationSQL != "" {
		stationSQL = ` AND EXISTS (SELECT 1 FROM charge_payment_intent scope_intent WHERE scope_intent.charge_order_id=` + alias +
			`.id AND scope_intent.user_id=` + alias + `.user_id AND scope_intent.device_id=` + alias + `.device_id` + stationSQL + ")"
	}
	if vendorSQL != "" {
		vendorSQL = ` AND EXISTS (SELECT 1 FROM device_meta scope_device WHERE scope_device.live_device_id=` + alias +
			`.device_id AND scope_device.deleted_at IS NULL` + vendorSQL + ")"
	}
	return stationSQL + vendorSQL, append(stationArgs, vendorArgs...)
}

// Apply 将同一数据范围条件用于 Laravel 查询。
func Apply(q *db.Query, ds scope.DataScope, alias string) *db.Query {
	filter, args := Predicate(ds, alias)
	if filter == "" {
		return q
	}
	return q.WhereRaw(strings.TrimPrefix(filter, " AND "), args...)
}

// RequireCtx 核对订单可见性。退款写事务须先锁支付单及操作者权限范围。
func RequireCtx(ctx context.Context, orderID uint64, ds scope.DataScope) error {
	_, err := Apply(db.Table("charge_order as c"), ds, "c").
		WhereEq("c.id", orderID).WhereNull("c.deleted_at").Value[uint64](ctx, "c.id")
	return err
}

// RelatedPredicate 核对业务记录所关联的订单。join 与 alias 一样由仓储传入固定 SQL，
// 应包含业务表与订单的身份和所属用户条件。全局账号仍可查看无关联订单的业务。
func RelatedPredicate(ds scope.DataScope, join string) (string, []any) {
	if ds.Unrestricted || (len(ds.StationIDs()) == 0 && len(ds.VendorIDs()) == 0) {
		return "", nil
	}
	filter, args := Predicate(ds, "scope_order")
	return " AND EXISTS (SELECT 1 FROM charge_order scope_order WHERE scope_order.deleted_at IS NULL AND (" +
		join + ")" + filter + ")", args
}

// ApplyRelated 将关联订单范围用于列表或锁定查询。
func ApplyRelated(q *db.Query, ds scope.DataScope, join string) *db.Query {
	filter, args := RelatedPredicate(ds, join)
	if filter == "" {
		return q
	}
	return q.WhereRaw(strings.TrimPrefix(filter, " AND "), args...)
}
