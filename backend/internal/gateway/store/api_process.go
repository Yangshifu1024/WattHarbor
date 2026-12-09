package store

import (
	"context"
	"database/sql"
	"time"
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
func ListChargeProcess(ctx context.Context, db *sql.DB, in ChargeProcessRequest) ([]ChargeProcessEntity, error) {
	q := `SELECT id, ts, power_deciwatts, charged_mwh, remaining_mwh, charged_seconds, remaining_seconds,
		signal_strength, port_status, voltage_v, temperature_c, device_status
		FROM charge_process WHERE order_no = ? AND id > ?`
	args := []any{in.OrderNo, in.AfterID}
	if in.OrderID != nil {
		q += ` AND charge_order_id = ?`
		args = append(args, *in.OrderID)
	}
	if in.DeviceID != nil {
		q += ` AND device_id = ?`
		args = append(args, *in.DeviceID)
	}
	if in.PortNo != nil {
		q += ` AND port_no = ?`
		args = append(args, *in.PortNo)
	}
	q += ` ORDER BY id LIMIT ?`
	args = append(args, in.Limit)

	rows, err := db.QueryContext(ctx, q, args...)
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
func ChargeCurve(ctx context.Context, db *sql.DB, in ChargeCurveRequest) (ChargeCurveReply, error) {
	whereSQL := ` FROM charge_process WHERE order_no = ? AND charge_order_id = ? AND device_id = ? AND port_no = ? AND ts >= ? AND ts <= ?`
	whereArgs := []any{in.OrderNo, in.OrderID, in.DeviceID, in.PortNo, mysqlTime(in.From), mysqlTime(in.To)}

	var interval int64
	if in.View != "latest" {
		var total int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*)`+whereSQL, whereArgs...).Scan(&total); err != nil {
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

	var q string
	var args []any
	if interval > 0 {
		fromSQL := mysqlTime(in.From)
		q = `SELECT MIN(ts), CAST(AVG(power_deciwatts) / 10 AS DOUBLE), CAST(AVG(voltage_v) AS DOUBLE),
			 CAST(AVG(temperature_c) AS DOUBLE), CAST(MAX(CASE WHEN sample_rank = 1 THEN charged_mwh END) / 1000000 AS DOUBLE)
			 FROM (SELECT ts, power_deciwatts, voltage_v, temperature_c, charged_mwh,
			   FLOOR(TIMESTAMPDIFF(SECOND, ?, ts) / ?) AS bucket_no,
			   ROW_NUMBER() OVER (PARTITION BY FLOOR(TIMESTAMPDIFF(SECOND, ?, ts) / ?) ORDER BY ts DESC, id DESC) AS sample_rank` +
			whereSQL + `) AS samples GROUP BY bucket_no ORDER BY bucket_no LIMIT 2000`
		args = append(args, fromSQL, interval, fromSQL, interval)
		args = append(args, whereArgs...)
	} else {
		q = `SELECT ts, CAST(power_deciwatts / 10 AS DOUBLE), CAST(voltage_v AS DOUBLE),
			 CAST(temperature_c AS DOUBLE), CAST(charged_mwh / 1000000 AS DOUBLE)` + whereSQL
		args = append(args, whereArgs...)
		if in.View == "latest" {
			q += ` ORDER BY ts DESC, id DESC LIMIT 1`
		} else {
			q += ` ORDER BY ts, id LIMIT 2000`
		}
	}

	rows, err := db.QueryContext(ctx, q, args...)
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
		err := db.QueryRowContext(
			ctx,
			`SELECT CAST(CAST(MAX(power_deciwatts) / 10 AS DECIMAL(18,6)) AS CHAR),
			 CAST(CAST(AVG(power_deciwatts) / 10 AS DECIMAL(18,6)) AS CHAR),
			 CAST(CAST(MAX(temperature_c) AS DECIMAL(18,6)) AS CHAR)`+whereSQL,
			whereArgs...,
		).Scan(&maxP, &avgP, &maxT)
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
