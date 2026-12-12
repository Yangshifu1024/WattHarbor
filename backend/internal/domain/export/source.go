// Package export 实现后台数据导出（CSV/XLSX）、数据范围/字段脱敏证明校验、范围断点下载与到期清理。
package export

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/charging/orderscope"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
)

// MaxRows 单次同步导出允许的最大数据行数。
const MaxRows = 50_000

// Column 定义导出列头（中文标题与数据库列名）。
type Column struct {
	Title string
	Field string
}

// Resource 定义允许导出的白名单资源及其所需权限、表名与固定列集合。
type Resource struct {
	Name       string
	Permission rbac.Permission
	Table      string
	Columns    []Column
}

// AllResources 按固定顺序返回系统支持导出的资源目录。
var AllResources = []Resource{
	{
		Name:       "bills",
		Permission: rbac.PermFinanceRead,
		Table:      "charge_bill",
		Columns: []Column{
			{Title: "账单号", Field: "bill_no"},
			{Title: "订单ID", Field: "charge_order_id"},
			{Title: "用户ID", Field: "user_id"},
			{Title: "设备号", Field: "device_id"},
			{Title: "电费(分)", Field: "electric_cents"},
			{Title: "服务费(分)", Field: "service_cents"},
			{Title: "充电保费(分)", Field: "insurance_fee_cents"},
			{Title: "合计(分)", Field: "total_cents"},
			{Title: "退款(分)", Field: "refund_cents"},
			{Title: "状态", Field: "status"},
			{Title: "开具时间", Field: "issued_at"},
		},
	},
	{
		Name:       "devices",
		Permission: rbac.PermDeviceRead,
		Table:      "device_meta",
		Columns: []Column{
			{Title: "设备号", Field: "device_id"},
			{Title: "型号", Field: "model"},
			{Title: "站点", Field: "station_id"},
			{Title: "厂商", Field: "vendor_id"},
			{Title: "状态", Field: "status"},
			{Title: "记录 ID", Field: "id"},
		},
	},
	{
		Name:       "orders",
		Permission: rbac.PermOrderRead,
		Table:      "charge_order",
		Columns: []Column{
			{Title: "订单号", Field: "order_no"},
			{Title: "用户", Field: "user_id"},
			{Title: "设备", Field: "device_id"},
			{Title: "端口", Field: "port_no"},
			{Title: "业务状态", Field: "business_status"},
			{Title: "支付状态", Field: "payment_status"},
			{Title: "开始时间", Field: "started_at"},
			{Title: "结束时间", Field: "ended_at"},
			{Title: "电费(分)", Field: "electric_cents"},
			{Title: "服务费(分)", Field: "service_cents"},
			{Title: "充电保费(分)", Field: "insurance_fee_cents"},
			{Title: "合计(分)", Field: "total_cents"},
			{Title: "记录 ID", Field: "id"},
		},
	},
	{
		Name:       "stations",
		Permission: rbac.PermStationRead,
		Table:      "station",
		Columns: []Column{
			{Title: "名称", Field: "name"},
			{Title: "地址", Field: "address"},
			{Title: "状态", Field: "status"},
			{Title: "记录 ID", Field: "id"},
		},
	},
}

// FindResource 按资源编码查找白名单导出资源定义。
func FindResource(name string) (*Resource, bool) {
	for i := range AllResources {
		if AllResources[i].Name == name {
			return &AllResources[i], true
		}
	}
	return nil, false
}

// ParseBillPeriod 按北京时间解析账单导出的起止日期（最多 31 天），返回含起日、不含结束次日的 UTC 区间。
func ParseBillPeriod(filter map[string]any) (from, toExclusive time.Time, ok bool) {
	if len(filter) != 2 {
		return time.Time{}, time.Time{}, false
	}
	fromStr, ok1 := filter["from"].(string)
	toStr, ok2 := filter["to"].(string)
	if !ok1 || !ok2 {
		return time.Time{}, time.Time{}, false
	}
	beijing := time.FixedZone("Asia/Shanghai", 8*3600)
	f, err1 := time.ParseInLocation("2006-01-02", fromStr, beijing)
	t, err2 := time.ParseInLocation("2006-01-02", toStr, beijing)
	if err1 != nil || err2 != nil {
		return time.Time{}, time.Time{}, false
	}
	days := int64(t.Sub(f) / (24 * time.Hour))
	if days < 0 || days > 30 {
		return time.Time{}, time.Time{}, false
	}
	return f.UTC(), t.AddDate(0, 0, 1).UTC(), true
}

// ParseIDRange 解析订单、设备和站点的记录主键闭区间；缺省端点表示该侧不限。
// HTTP 传十进制字符串，避免 JS 数字转换丢失大整数精度。
func ParseIDRange(filter map[string]any) (uint64, uint64, error) {
	var low, high uint64
	for key, value := range filter {
		text, ok := value.(string)
		id, err := strconv.ParseUint(text, 10, 64)
		if !ok || err != nil || id == 0 {
			return 0, 0, errors.New("导出编号须为正整数")
		}
		switch key {
		case "min_id":
			low = id
		case "max_id":
			high = id
		default:
			return 0, 0, errors.New("不支持的导出筛选字段")
		}
	}
	if high != 0 && low > high {
		return 0, 0, errors.New("结束编号不能小于起始编号")
	}
	return low, high, nil
}

func isTimeColumn(col string) bool {
	return col == "started_at" || col == "ended_at" || col == "issued_at"
}

func exportFrom(name string) (string, bool) {
	switch name {
	case "bills":
		return "charge_bill as r", true
	case "devices":
		return "device_meta as r", true
	case "orders":
		return "charge_order as r", true
	case "stations":
		return "station as r", true
	default:
		return "", false
	}
}

func addExportColumn(q *db.Query, field string) (*db.Query, error) {
	switch field {
	case "issued_at":
		return q.Select("r.issued_at"), nil
	case "started_at":
		return q.Select("r.started_at"), nil
	case "ended_at":
		return q.Select("r.ended_at"), nil
	case "bill_no":
		return q.SelectRaw("CAST(`r`.`bill_no` AS CHAR) AS `bill_no`"), nil
	case "charge_order_id":
		return q.SelectRaw("CAST(`r`.`charge_order_id` AS CHAR) AS `charge_order_id`"), nil
	case "user_id":
		return q.SelectRaw("CAST(`r`.`user_id` AS CHAR) AS `user_id`"), nil
	case "device_id":
		return q.SelectRaw("CAST(`r`.`device_id` AS CHAR) AS `device_id`"), nil
	case "electric_cents":
		return q.SelectRaw("CAST(`r`.`electric_cents` AS CHAR) AS `electric_cents`"), nil
	case "service_cents":
		return q.SelectRaw("CAST(`r`.`service_cents` AS CHAR) AS `service_cents`"), nil
	case "insurance_fee_cents":
		return q.SelectRaw("CAST(`r`.`insurance_fee_cents` AS CHAR) AS `insurance_fee_cents`"), nil
	case "total_cents":
		return q.SelectRaw("CAST(`r`.`total_cents` AS CHAR) AS `total_cents`"), nil
	case "refund_cents":
		return q.SelectRaw("CAST(`r`.`refund_cents` AS CHAR) AS `refund_cents`"), nil
	case "status":
		return q.SelectRaw("CAST(`r`.`status` AS CHAR) AS `status`"), nil
	case "model":
		return q.SelectRaw("CAST(`r`.`model` AS CHAR) AS `model`"), nil
	case "station_id":
		return q.SelectRaw("CAST(`r`.`station_id` AS CHAR) AS `station_id`"), nil
	case "vendor_id":
		return q.SelectRaw("CAST(`r`.`vendor_id` AS CHAR) AS `vendor_id`"), nil
	case "id":
		return q.SelectRaw("CAST(`r`.`id` AS CHAR) AS `id`"), nil
	case "order_no":
		return q.SelectRaw("CAST(`r`.`order_no` AS CHAR) AS `order_no`"), nil
	case "port_no":
		return q.SelectRaw("CAST(`r`.`port_no` AS CHAR) AS `port_no`"), nil
	case "business_status":
		return q.SelectRaw("CAST(`r`.`business_status` AS CHAR) AS `business_status`"), nil
	case "payment_status":
		return q.SelectRaw("CAST(`r`.`payment_status` AS CHAR) AS `payment_status`"), nil
	case "name":
		return q.SelectRaw("CAST(`r`.`name` AS CHAR) AS `name`"), nil
	case "address":
		return q.SelectRaw("CAST(`r`.`address` AS CHAR) AS `address`"), nil
	default:
		return nil, errors.New("未知导出列")
	}
}

func formatExportTime(t time.Time) string {
	utc := t.UTC()
	base := utc.Format("2006-01-02 15:04:05")
	ns := utc.Nanosecond()
	if ns == 0 {
		return base + " +0000 UTC"
	}
	frac := strings.TrimRight(fmt.Sprintf("%09d", ns), "0")
	return base + "." + frac + " +0000 UTC"
}

// QueryRecordsCtx 在当前上下文事务与数据范围/字段脱敏约束下通过 Laravel Query Builder 查询导出数据集（最多读取 MaxRows+1 行）。
func QueryRecordsCtx(ctx context.Context, res *Resource, ds scope.DataScope, filter map[string]any, masks []string) ([][]string, error) {
	if res == nil {
		return nil, errors.New("未知导出资源")
	}

	table, ok := exportFrom(res.Name)
	if !ok {
		return nil, errors.New("未登记的导出资源")
	}
	q := db.Table(table)
	var err error
	for _, col := range res.Columns {
		q, err = addExportColumn(q, col.Field)
		if err != nil {
			return nil, err
		}
	}

	if res.Name != "bills" {
		q = q.WhereNull("r.deleted_at")
		low, high, err := ParseIDRange(filter)
		if err != nil {
			return nil, err
		}
		if low != 0 {
			q = q.WhereGe("r.id", low)
		}
		if high != 0 {
			q = q.WhereLe("r.id", high)
		}
		q = q.OrderBy("r.id")
	}

	switch res.Name {
	case "orders":
		q = orderscope.Apply(q, ds, "r")
	case "stations":
		q = ds.ApplyStationsQuery(q, "r")
	case "devices":
		q = ds.ApplyDevicesQuery(q, "r")
	case "bills":
		from, to, ok := ParseBillPeriod(filter)
		if !ok {
			return nil, errors.New("账单时间范围缺失")
		}
		q = q.WhereGe("r.issued_at", from.UTC().Format("2006-01-02 15:04:05.000000")).
			WhereLt("r.issued_at", to.UTC().Format("2006-01-02 15:04:05.000000"))
	default:
		return nil, errors.New("未登记的导出资源")
	}
	q = q.Limit(MaxRows + 1)

	querySQL, queryArgs, err := q.ToSQL(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.From(ctx).QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	return scanExportRows(rows, res, masks)
}

func scanExportRows(rows *sql.Rows, res *Resource, masks []string) ([][]string, error) {
	maskSet := make(map[string]struct{}, len(masks))
	for _, m := range masks {
		maskSet[m] = struct{}{}
	}

	colCount := len(res.Columns)
	out := make([][]string, 0)
	for rows.Next() {
		rawVals := make([]any, colCount)
		timeVals := make([]sql.NullTime, colCount)
		strVals := make([]sql.NullString, colCount)
		for i, col := range res.Columns {
			if isTimeColumn(col.Field) {
				rawVals[i] = &timeVals[i]
			} else {
				rawVals[i] = &strVals[i]
			}
		}
		if err := rows.Scan(rawVals...); err != nil {
			return nil, err
		}
		line := make([]string, colCount)
		for i, col := range res.Columns {
			if _, masked := maskSet[col.Field]; masked {
				line[i] = "***"
				continue
			}
			if isTimeColumn(col.Field) {
				if timeVals[i].Valid {
					line[i] = formatExportTime(timeVals[i].Time)
				}
			} else if strVals[i].Valid {
				line[i] = strVals[i].String
			}
		}
		out = append(out, line)
	}
	return out, rows.Err()
}
