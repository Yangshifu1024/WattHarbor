package store

import (
	"context"
	"database/sql"
	"time"

	"go.laravel.com/db"
)

// ChargeProcessRequest 是订单充电过程分页查询条件；指针字段为 nil 表示不按该列过滤。
type ChargeProcessRequest struct {
	OrderNo  string
	AfterID  uint64
	OrderID  *uint64
	DeviceID *string
	PortNo   *uint8
	// Limit 为 SQL LIMIT 值（调用方通常多取 1 条判断下一页）。
	Limit int
}

// ChargeProcessEntity 是 charge_process 的一行原始列值：功率单位 0.1W，电量单位 mWh，时长单位秒；
// 可空列以 sql.NullInt64 表示。
type ChargeProcessEntity struct {
	ID               uint64
	Ts               time.Time
	PowerDeciwatts   uint64
	ChargedMwh       uint64
	RemainingMwh     uint64
	ChargedSeconds   uint64
	RemainingSeconds uint64
	SignalStrength   uint8
	PortStatus       sql.NullInt64
	VoltageV         sql.NullInt64
	TemperatureC     sql.NullInt64
	DeviceStatus     sql.NullInt64
}

// ListChargeProcess 按主键升序读取订单主键大于 AfterID 的充电过程采样。
func ListChargeProcess(ctx context.Context, sqlDB *sql.DB, in ChargeProcessRequest) ([]ChargeProcessEntity, error) {
	q := db.Table("charge_process").
		Select("id", "ts", "power_deciwatts", "charged_mwh", "remaining_mwh", "charged_seconds", "remaining_seconds",
			"signal_strength", "port_status", "voltage_v", "temperature_c", "device_status").
		WhereEq("order_no", in.OrderNo).
		Where("id", ">", in.AfterID)
	if in.OrderID != nil {
		q = q.WhereEq("charge_order_id", *in.OrderID)
	}
	if in.DeviceID != nil {
		q = q.WhereEq("device_id", *in.DeviceID)
	}
	if in.PortNo != nil {
		q = q.WhereEq("port_no", *in.PortNo)
	}
	_, text, args, err := builderSQL(ctx, sqlDB, q.OrderBy("id").Limit(in.Limit))
	if err != nil {
		return nil, err
	}
	rows, err := sqlDB.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]ChargeProcessEntity, 0)
	for rows.Next() {
		var e ChargeProcessEntity
		if err := rows.Scan(&e.ID, &e.Ts, &e.PowerDeciwatts, &e.ChargedMwh, &e.RemainingMwh, &e.ChargedSeconds,
			&e.RemainingSeconds, &e.SignalStrength, &e.PortStatus, &e.VoltageV, &e.TemperatureC, &e.DeviceStatus); err != nil {
			return nil, err
		}
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// curveMaxPoints 是单条曲线返回的最大点数，超过时按时间桶降采样。
const curveMaxPoints int64 = 2000

// ChargeCurveRequest 是订单功率曲线查询条件。
type ChargeCurveRequest struct {
	OrderNo  string
	OrderID  uint64
	DeviceID string
	PortNo   uint8
	From, To time.Time
	// IntervalSeconds 为请求的最小采样间隔（秒），0 表示自动。
	IntervalSeconds int64
	// View 取 series、latest 或 history；latest 只取最新一点，history 额外返回汇总。
	View string
}

// ChargeCurvePointReply 是曲线上的一点：功率 W、电压 V、温度 ℃、累计电量 kWh；NULL 列输出 null。
type ChargeCurvePointReply struct {
	Ts           time.Time `json:"ts"`
	PowerW       *float64  `json:"power_w"`
	CurrentA     *float64  `json:"current_a"`
	VoltageV     *float64  `json:"voltage_v"`
	TemperatureC *float64  `json:"temperature_c"`
	BatterySOC   *float64  `json:"battery_soc"`
	MeterKWh     *float64  `json:"meter_kwh"`
}

// ChargeCurveReply 是订单曲线响应：点序列、history 视图的十进制字符串汇总及实际采样间隔（秒，0 为原始点）。
type ChargeCurveReply struct {
	Series                  []ChargeCurvePointReply `json:"series"`
	Summary                 map[string]string       `json:"summary"`
	SamplingIntervalSeconds int64                   `json:"sampling_interval_seconds"`
}

// ChargeCurve 读取订单在 [From, To] 内的功率曲线：非 latest 视图先计数，
// 点数超过上限或指定了间隔时按时间桶聚合（桶内取平均功率/电压/温度及最后一点电量），最多 2000 点。
func chargeCurveFilter(in ChargeCurveRequest) *db.Query {
	return db.Table("charge_process").
		WhereEq("order_no", in.OrderNo).
		WhereEq("charge_order_id", in.OrderID).
		WhereEq("device_id", in.DeviceID).
		WhereEq("port_no", in.PortNo).
		WhereGe("ts", mysqlTime(in.From)).
		WhereLe("ts", mysqlTime(in.To))
}

func ChargeCurve(ctx context.Context, sqlDB *sql.DB, in ChargeCurveRequest) (ChargeCurveReply, error) {
	var interval int64
	if in.View != "latest" {
		_, countSQL, countArgs, err := builderSQL(ctx, sqlDB, chargeCurveFilter(in).SelectRaw("COUNT(*)"))
		if err != nil {
			return ChargeCurveReply{}, err
		}
		var total int64
		if err := sqlDB.QueryRowContext(ctx, countSQL, countArgs...).Scan(&total); err != nil {
			return ChargeCurveReply{}, err
		}
		if in.IntervalSeconds == 0 && total <= curveMaxPoints {
			interval = 0
		} else {
			span := in.To.Unix() - in.From.Unix()
			interval = span/curveMaxPoints + 1
			if in.IntervalSeconds > interval {
				interval = in.IntervalSeconds
			}
		}
	}

	var seriesQuery *db.Query
	if interval > 0 {
		fromSQL := mysqlTime(in.From)
		inner := chargeCurveFilter(in).
			Select("ts", "power_deciwatts", "voltage_v", "temperature_c", "charged_mwh").
			SelectRaw("FLOOR(TIMESTAMPDIFF(SECOND, ?, ts) / ?) AS bucket_no", fromSQL, interval).
			SelectRaw("ROW_NUMBER() OVER (PARTITION BY FLOOR(TIMESTAMPDIFF(SECOND, ?, ts) / ?) ORDER BY ts DESC, id DESC) AS sample_rank", fromSQL, interval)
		seriesQuery = db.TableSub(inner, "samples").
			SelectRaw("MIN(ts)").
			SelectRaw("CAST(AVG(power_deciwatts) / 10 AS DOUBLE)").
			SelectRaw("CAST(AVG(voltage_v) AS DOUBLE)").
			SelectRaw("CAST(AVG(temperature_c) AS DOUBLE)").
			SelectRaw("CAST(MAX(CASE WHEN sample_rank = 1 THEN charged_mwh END) / 1000000 AS DOUBLE)").
			GroupBy("bucket_no").
			OrderBy("bucket_no").
			Limit(2000)
	} else {
		seriesQuery = chargeCurveFilter(in).
			Select("ts").
			SelectRaw("CAST(power_deciwatts / 10 AS DOUBLE)").
			SelectRaw("CAST(voltage_v AS DOUBLE)").
			SelectRaw("CAST(temperature_c AS DOUBLE)").
			SelectRaw("CAST(charged_mwh / 1000000 AS DOUBLE)")
		if in.View == "latest" {
			seriesQuery = seriesQuery.OrderByDesc("ts").OrderByDesc("id").Limit(1)
		} else {
			seriesQuery = seriesQuery.OrderBy("ts").OrderBy("id").Limit(2000)
		}
	}
	_, text, args, err := builderSQL(ctx, sqlDB, seriesQuery)
	if err != nil {
		return ChargeCurveReply{}, err
	}
	rows, err := sqlDB.QueryContext(ctx, text, args...)
	if err != nil {
		return ChargeCurveReply{}, err
	}
	defer func() { _ = rows.Close() }()

	series := make([]ChargeCurvePointReply, 0)
	for rows.Next() {
		var ts time.Time
		var pw, vv, tc, mkwh sql.NullFloat64
		if err := rows.Scan(&ts, &pw, &vv, &tc, &mkwh); err != nil {
			return ChargeCurveReply{}, err
		}
		pt := ChargeCurvePointReply{Ts: ts.UTC()}
		if pw.Valid {
			v := pw.Float64
			pt.PowerW = &v
		}
		if vv.Valid {
			v := vv.Float64
			pt.VoltageV = &v
		}
		if tc.Valid {
			v := tc.Float64
			pt.TemperatureC = &v
		}
		if mkwh.Valid {
			v := mkwh.Float64
			pt.MeterKWh = &v
		}
		series = append(series, pt)
	}
	if err := rows.Err(); err != nil {
		return ChargeCurveReply{}, err
	}

	summary := make(map[string]string)
	if in.View == "history" {
		var maxP, avgP, maxT sql.NullString
		_, summarySQL, summaryArgs, err := builderSQL(ctx, sqlDB, chargeCurveFilter(in).
			SelectRaw("CAST(CAST(MAX(power_deciwatts) / 10 AS DECIMAL(18,6)) AS CHAR)").
			SelectRaw("CAST(CAST(AVG(power_deciwatts) / 10 AS DECIMAL(18,6)) AS CHAR)").
			SelectRaw("CAST(CAST(MAX(temperature_c) AS DECIMAL(18,6)) AS CHAR)"))
		if err != nil {
			return ChargeCurveReply{}, err
		}
		err = sqlDB.QueryRowContext(ctx, summarySQL, summaryArgs...).Scan(&maxP, &avgP, &maxT)
		if err != nil {
			return ChargeCurveReply{}, err
		}
		if maxP.Valid {
			summary["max_power_w"] = maxP.String
		}
		if avgP.Valid {
			summary["avg_power_w"] = avgP.String
		}
		if maxT.Valid {
			summary["max_temperature_c"] = maxT.String
		}
	}
	return ChargeCurveReply{
		Series:                  series,
		Summary:                 summary,
		SamplingIntervalSeconds: interval,
	}, nil
}
