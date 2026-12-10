// Package scope 实现后台管理员 `admin_data_scope` 站点/厂商数据范围读取、事务锁核对与 SQL IN 过滤构建。
package scope

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/model"

	"wattharbor/internal/platform/mysql"
)

// DataScopeEntity 是 `admin_data_scope` 表的 ORM 映射模型。
type DataScopeEntity struct {
	ID          uint64    `db:"id"`
	AdminUserID uint64    `db:"admin_user_id"`
	ScopeType   string    `db:"scope_type"`
	ScopeID     uint64    `db:"scope_id"`
	CreatedBy   uint64    `db:"created_by"`
	CreatedAt   time.Time `db:"created_at"`
}

// TableName 返回管理员数据范围表名。
func (DataScopeEntity) TableName() string { return "admin_data_scope" }

// DataScope 描述管理员被限定的站点与厂商集合；为空表示无范围限制。
type DataScope struct {
	Unrestricted bool
	stations     []uint64
	vendors      []uint64
}

// Read 从数据库非锁定读取指定管理员的数据范围配置。
func Read(ctx context.Context, sqlDB *sql.DB, adminID uint64) (DataScope, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return DataScope{}, err
		}
	}
	return ReadCtx(ctx, adminID)
}

// ReadCtx 从 ctx 携带的数据库连接非锁定读取指定管理员的数据范围配置。
func ReadCtx(ctx context.Context, adminID uint64) (DataScope, error) {
	return readRowsCtx(ctx, adminID, false)
}

// LockCtx 在 ctx 携带的写事务中以 `FOR SHARE` 锁定并读取管理员的数据范围配置，防止并发授权漂移。
func LockCtx(ctx context.Context, adminID uint64) (DataScope, error) {
	return readRowsCtx(ctx, adminID, true)
}

func readRowsCtx(ctx context.Context, adminID uint64, lock bool) (DataScope, error) {
	q := db.Table("admin_data_scope").
		Select("scope_type", "scope_id").
		WhereEq("admin_user_id", adminID)
	if lock {
		q = q.SharedLock()
	}
	rows, err := q.Get[DataScopeEntity](ctx)
	if err != nil {
		return DataScope{}, err
	}
	ds := DataScope{Unrestricted: len(rows) == 0}
	for _, r := range rows {
		switch r.ScopeType {
		case "station":
			ds.stations = append(ds.stations, r.ScopeID)
		case "vendor":
			ds.vendors = append(ds.vendors, r.ScopeID)
		}
	}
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

// ApplyQuery 按数据范围的站点限制向 *db.Query 追加 `stationCol IN (...)` 条件；无站点限制时原样返回。
func (d DataScope) ApplyQuery(q *db.Query, stationCol string) *db.Query {
	if q == nil || len(d.stations) == 0 || stationCol == "" {
		return q
	}
	return q.WhereIn(stationCol, d.stations)
}

// ApplyVendorQuery 按数据范围的厂商限制向 *db.Query 追加 `vendorCol IN (...)` 条件；无厂商限制时原样返回。
func (d DataScope) ApplyVendorQuery(q *db.Query, vendorCol string) *db.Query {
	if q == nil || len(d.vendors) == 0 || vendorCol == "" {
		return q
	}
	return q.WhereIn(vendorCol, d.vendors)
}

// ApplyDevicesQuery 按数据范围的站点与厂商限制向 *db.Query 追加设备过滤条件；alias 为空时不加表别名前缀。
func (d DataScope) ApplyDevicesQuery(q *db.Query, alias string) *db.Query {
	if q == nil {
		return nil
	}
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	return d.ApplyVendorQuery(d.ApplyQuery(q, prefix+"station_id"), prefix+"vendor_id")
}

// ApplyStationsQuery 要求站点在指定集合内；限定厂商时，站点还须有该厂商的有效设备。
func (d DataScope) ApplyStationsQuery(q *db.Query, alias string) *db.Query {
	q = d.ApplyQuery(q, alias+".id")
	if filter, args := d.RestrictVendors("station_device.vendor_id"); filter != "" {
		q = q.WhereRaw("EXISTS (SELECT 1 FROM device_meta station_device WHERE station_device.station_id="+alias+
			".id AND station_device.deleted_at IS NULL"+filter+")", args...)
	}
	return q
}

// ApplyModel 按数据范围的站点限制向 *model.Builder[T] 追加 `stationCol IN (...)` 条件；无站点限制时原样返回。
func ApplyModel[T any](d DataScope, q *model.Builder[T], stationCol string) *model.Builder[T] {
	if q == nil || len(d.stations) == 0 || stationCol == "" {
		return q
	}
	return q.WhereIn(stationCol, d.stations)
}

// ApplyVendorModel 按数据范围的厂商限制向 *model.Builder[T] 追加 `vendorCol IN (...)` 条件；无厂商限制时原样返回。
func ApplyVendorModel[T any](d DataScope, q *model.Builder[T], vendorCol string) *model.Builder[T] {
	if q == nil || len(d.vendors) == 0 || vendorCol == "" {
		return q
	}
	return q.WhereIn(vendorCol, d.vendors)
}

// ApplyDevicesModel 按数据范围的站点与厂商限制向 *model.Builder[T] 追加设备过滤条件；alias 为空时不加表别名前缀。
func ApplyDevicesModel[T any](d DataScope, q *model.Builder[T], alias string) *model.Builder[T] {
	if q == nil {
		return nil
	}
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	return ApplyVendorModel(d, ApplyModel(d, q, prefix+"station_id"), prefix+"vendor_id")
}
