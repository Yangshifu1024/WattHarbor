// Package scope 实现后台管理员 `admin_data_scope` 站点/厂商数据范围读取、事务锁核对与 SQL IN 过滤构建。
package scope

import (
	"context"
	"database/sql"
	"slices"
	"strings"
)

// QueryExecutor 抽象 *sql.DB / *sql.Tx / *sql.Conn 的只读查询能力。
type QueryExecutor interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// DataScope 描述管理员被限定的站点与厂商集合；为空表示无范围限制。
type DataScope struct {
	Unrestricted bool
	stations     []uint64
	vendors      []uint64
}

// Read 非锁定读取指定管理员的数据范围配置。
func Read(ctx context.Context, db QueryExecutor, adminID uint64) (DataScope, error) {
	return readRows(ctx, db, adminID, "SELECT CAST(scope_type AS CHAR), scope_id FROM admin_data_scope WHERE admin_user_id=?")
}

// Lock 在当前写事务中以 `FOR SHARE` 锁定并读取管理员的数据范围配置，防止并发授权漂移。
func Lock(ctx context.Context, tx QueryExecutor, adminID uint64) (DataScope, error) {
	return readRows(ctx, tx, adminID, "SELECT CAST(scope_type AS CHAR), scope_id FROM admin_data_scope WHERE admin_user_id=? FOR SHARE")
}

func readRows(ctx context.Context, q QueryExecutor, adminID uint64, query string) (DataScope, error) {
	rows, err := q.QueryContext(ctx, query, adminID)
	if err != nil {
		return DataScope{}, err
	}
	defer func() { _ = rows.Close() }()

	ds := DataScope{}
	rowCount := 0
	for rows.Next() {
		var kind string
		var id uint64
		if err := rows.Scan(&kind, &id); err != nil {
			return DataScope{}, err
		}
		rowCount++
		switch kind {
		case "station":
			ds.stations = append(ds.stations, id)
		case "vendor":
			ds.vendors = append(ds.vendors, id)
		}
	}
	if err := rows.Err(); err != nil {
		return DataScope{}, err
	}
	ds.Unrestricted = rowCount == 0
	return ds, nil
}

// AllowsStation 判断当前数据范围是否允许访问指定站点。
func (d DataScope) AllowsStation(id uint64) bool {
	return len(d.stations) == 0 || slices.Contains(d.stations, id)
}

// AllowsVendor 判断当前数据范围是否允许访问指定厂商。
func (d DataScope) AllowsVendor(id uint64) bool {
	return len(d.vendors) == 0 || slices.Contains(d.vendors, id)
}

// AllowsDevice 同时校验设备所属站点（若限定）与厂商（若限定）是否在允许范围内。
func (d DataScope) AllowsDevice(stationID, vendorID *uint64) bool {
	stationOK := len(d.stations) == 0 || (stationID != nil && slices.Contains(d.stations, *stationID))
	vendorOK := len(d.vendors) == 0 || (vendorID != nil && slices.Contains(d.vendors, *vendorID))
	return stationOK && vendorOK
}

// StationIDs 返回受限站点 ID 切片副本。
func (d DataScope) StationIDs() []uint64 {
	return slices.Clone(d.stations)
}

// VendorIDs 返回受限厂商 ID 切片副本。
func (d DataScope) VendorIDs() []uint64 {
	return slices.Clone(d.vendors)
}

// RestrictStations 按站点 ID 列表生成 `AND column IN (?, ...)` 逐值绑定 SQL 片段与参数。
func (d DataScope) RestrictStations(column string) (string, []any) {
	return restrictIN(column, d.stations)
}

// RestrictVendors 按厂商 ID 列表生成 `AND column IN (?, ...)` 逐值绑定 SQL 片段与参数。
func (d DataScope) RestrictVendors(column string) (string, []any) {
	return restrictIN(column, d.vendors)
}

func restrictIN(column string, ids []uint64) (string, []any) {
	if len(ids) == 0 {
		return "", nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	return " AND " + column + " IN (" + strings.Join(placeholders, ", ") + ")", args
}

// RestrictDevices 返回按站点与厂商数据范围限制设备表别名 alias（如 "d"）的 SQL 片段及参数；
// 片段为 `AND ... IN (?, ...)` 逐值绑定形式，拼接在既有 WHERE 之后。
func (d DataScope) RestrictDevices(alias string) (string, []any) {
	sFrag, sArgs := d.RestrictStations(alias + ".station_id")
	vFrag, vArgs := d.RestrictVendors(alias + ".vendor_id")
	return sFrag + vFrag, append(sArgs, vArgs...)
}
