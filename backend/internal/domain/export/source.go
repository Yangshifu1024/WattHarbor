// Package export 实现后台数据导出（CSV/XLSX）、数据范围/字段脱敏证明校验、范围断点下载与到期清理。
package export

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.laravel.com/db"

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
			{Title: "合计(分)", Field: "total_cents"},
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

// ParseBillPeriod 解析账单导出的严格双键日期区间（from/to 须在 31 天跨度内），返回 [from, to+1day) UTC 区间。
func ParseBillPeriod(filter map[string]any) (from, toExclusive time.Time, ok bool) {
	if len(filter) != 2 {
		return time.Time{}, time.Time{}, false
	}
	fromStr, ok1 := filter["from"].(string)
	toStr, ok2 := filter["to"].(string)
	if !ok1 || !ok2 {
		return time.Time{}, time.Time{}, false
	}
	f, err1 := time.Parse("2006-01-02", fromStr)
	t, err2 := time.Parse("2006-01-02", toStr)
	if err1 != nil || err2 != nil {
		return time.Time{}, time.Time{}, false
	}
	days := int64(t.Sub(f) / (24 * time.Hour))
	if days < 0 || days > 30 {
		return time.Time{}, time.Time{}, false
	}
	return f.UTC(), t.UTC().AddDate(0, 0, 1), true
}

func isTimeColumn(col string) bool {
	return col == "started_at" || col == "ended_at" || col == "issued_at"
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
func QueryRecordsCtx(ctx context.Context, res *Resource, ds scope.DataScope, period *[2]time.Time, masks []string) ([][]string, error) {
	if res == nil {
		return nil, errors.New("未知导出资源")
	}

	q := db.Table(res.Table + " as r")
	for _, col := range res.Columns {
		if isTimeColumn(col.Field) {
			q = q.Select("r." + col.Field)
		} else {
			q = q.SelectRaw("CAST(r." + col.Field + " AS CHAR) AS " + col.Field)
		}
	}

	stationIDs := ds.StationIDs()
	if res.Name == "orders" && len(stationIDs) > 0 {
		q = q.JoinOn("charge_payment_intent as i", func(j *db.Query) *db.Query {
			return j.WhereColumn("i.charge_order_id", "=", "r.id").
				WhereColumn("i.user_id", "=", "r.user_id").
				WhereColumn("i.device_id", "=", "r.device_id")
		})
	}
	if res.Name != "bills" {
		q = q.WhereNull("r.deleted_at")
	}

	switch res.Name {
	case "orders":
		if frag, a := ds.RestrictStations("i.station_id"); frag != "" {
			q = q.WhereRaw(strings.TrimPrefix(frag, " AND "), a...)
		}
	case "stations":
		if frag, a := ds.RestrictStations("r.id"); frag != "" {
			q = q.WhereRaw(strings.TrimPrefix(frag, " AND "), a...)
		}
	case "devices":
		if fragS, aS := ds.RestrictStations("r.station_id"); fragS != "" {
			q = q.WhereRaw(strings.TrimPrefix(fragS, " AND "), aS...)
		}
		if fragV, aV := ds.RestrictVendors("r.vendor_id"); fragV != "" {
			q = q.WhereRaw(strings.TrimPrefix(fragV, " AND "), aV...)
		}
	case "bills":
		if period == nil {
			return nil, errors.New("账单时间范围缺失")
		}
		q = q.WhereGe("r.issued_at", period[0].UTC().Format("2006-01-02 15:04:05.000000")).
			WhereLt("r.issued_at", period[1].UTC().Format("2006-01-02 15:04:05.000000"))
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
