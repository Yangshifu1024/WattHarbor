package internalapi

import (
	"database/sql"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/web"
)

type processPoint struct {
	ID               uint64    `json:"id"`
	Ts               time.Time `json:"ts"`
	PowerW           float64   `json:"power_w"`
	ChargedKWh       float64   `json:"charged_kwh"`
	RemainingKWh     float64   `json:"remaining_kwh"`
	ChargedSeconds   uint32    `json:"charged_seconds"`
	RemainingSeconds uint32    `json:"remaining_seconds"`
	SignalStrength   uint8     `json:"signal_strength"`
	PortStatus       *uint8    `json:"port_status"`
	VoltageV         *uint16   `json:"voltage_v"`
	TemperatureC     *int16    `json:"temperature_c"`
	DeviceStatus     *uint8    `json:"device_status"`
}

func (h *handler) processGet(r *web.Request) *web.Response {
	orderNo := r.PathValue("order_no")
	if strings.TrimSpace(orderNo) == "" || len(orderNo) > 64 {
		return badReqResp(r, "订单编号无效")
	}
	params := parseQueryParams(r.URL.RawQuery)

	var afterID uint64
	if raw, ok := params.first("after_id"); ok {
		v, okNum := parseUnsigned(raw)
		if !okNum {
			return badReqResp(r, "after_id 须为非负整数")
		}
		afterID = v
	}
	limit := 1000
	if raw, ok := params.first("limit"); ok {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > 2000 {
			return badReqResp(r, "limit 须为1至2000")
		}
		limit = v
	}
	var orderID *uint64
	if raw, ok := params.first("charge_order_id"); ok {
		v, okNum := parseUnsigned(raw)
		if !okNum || v == 0 {
			return badReqResp(r, "charge_order_id 须为有效订单ID")
		}
		orderID = &v
	}
	var deviceID *string
	if raw, ok := params.first("device_id"); ok {
		if strings.TrimSpace(raw) == "" || len(raw) > 64 {
			return badReqResp(r, "设备编号无效")
		}
		deviceID = &raw
	}
	var portNo *uint8
	if raw, ok := params.first("port_no"); ok {
		v, okNum := parseUnsigned(raw)
		if !okNum || v == 0 || v > 255 {
			return badReqResp(r, "port_no 须为有效端口号")
		}
		p := uint8(v)
		portNo = &p
	}

	q := `SELECT id, ts, power_deciwatts, charged_mwh, remaining_mwh, charged_seconds, remaining_seconds,
		signal_strength, port_status, voltage_v, temperature_c, device_status
		FROM charge_process WHERE order_no = ? AND id > ?`
	args := []any{orderNo, afterID}
	if orderID != nil {
		q += ` AND charge_order_id = ?`
		args = append(args, *orderID)
	}
	if deviceID != nil {
		q += ` AND device_id = ?`
		args = append(args, *deviceID)
	}
	if portNo != nil {
		q += ` AND port_no = ?`
		args = append(args, *portNo)
	}
	q += ` ORDER BY id LIMIT ?`
	args = append(args, limit+1)

	rows, err := h.deps.DB.QueryContext(r.Context(), q, args...)
	if err != nil {
		slog.Warn("充电过程查询失败", "error", err)
		return unavailResp(r, 5003, "充电过程暂不可读取")
	}
	defer func() { _ = rows.Close() }()

	items := make([]processPoint, 0)
	for rows.Next() {
		var (
			id, powerDW, chMwh, remMwh, chSecs, remSecs uint64
			ts                                          time.Time
			sig                                         uint8
			pStat, dStat                                sql.NullInt64
			volt                                        sql.NullInt64
			tempC                                       sql.NullInt64
		)
		if err := rows.Scan(&id, &ts, &powerDW, &chMwh, &remMwh, &chSecs, &remSecs, &sig, &pStat, &volt, &tempC, &dStat); err != nil {
			return unavailResp(r, 5003, "充电过程暂不可读取")
		}
		pt := processPoint{
			ID:               id,
			Ts:               ts.UTC(),
			PowerW:           float64(powerDW) / 10.0,
			ChargedKWh:       float64(chMwh) / 1_000_000.0,
			RemainingKWh:     float64(remMwh) / 1_000_000.0,
			ChargedSeconds:   uint32(chSecs),
			RemainingSeconds: uint32(remSecs),
			SignalStrength:   sig,
		}
		if pStat.Valid {
			v := uint8(pStat.Int64)
			pt.PortStatus = &v
		}
		if volt.Valid {
			v := uint16(volt.Int64)
			pt.VoltageV = &v
		}
		if tempC.Valid {
			v := int16(tempC.Int64)
			pt.TemperatureC = &v
		}
		if dStat.Valid {
			v := uint8(dStat.Int64)
			pt.DeviceStatus = &v
		}
		items = append(items, pt)
	}
	if err := rows.Err(); err != nil {
		return unavailResp(r, 5003, "充电过程暂不可读取")
	}

	var nextAfterID *uint64
	if len(items) > limit {
		items = items[:limit]
		lastID := items[len(items)-1].ID
		nextAfterID = &lastID
	}
	return okResp(r, map[string]any{
		"items":         items,
		"next_after_id": nextAfterID,
	})
}

const (
	curveMaxPoints int64 = 2000
	curveMaxWindow       = 3 * 366 * 24 * time.Hour
)

type curvePoint struct {
	Ts           time.Time `json:"ts"`
	PowerW       *float64  `json:"power_w"`
	CurrentA     *float64  `json:"current_a"`
	VoltageV     *float64  `json:"voltage_v"`
	TemperatureC *float64  `json:"temperature_c"`
	BatterySOC   *float64  `json:"battery_soc"`
	MeterKWh     *float64  `json:"meter_kwh"`
}

type curveDTO struct {
	Series                  []curvePoint      `json:"series"`
	Summary                 map[string]string `json:"summary"`
	SamplingIntervalSeconds int64             `json:"sampling_interval_seconds"`
}

func (h *handler) curveGet(r *web.Request) *web.Response {
	orderNo := strings.TrimSpace(r.PathValue("order_no"))
	params := parseQueryParams(r.URL.RawQuery)
	devRaw, _ := params.first("device_id")
	deviceID := strings.TrimSpace(devRaw)
	if orderNo == "" || len(orderNo) > 64 || deviceID == "" || len(deviceID) > 64 {
		return badReqResp(r, "订单采样查询参数无效")
	}
	orderIDRaw, okOID := params.first("charge_order_id")
	orderID, okOIDNum := parseUnsigned(orderIDRaw)
	portRaw, okPort := params.first("port_no")
	portVal, okPortNum := parseUnsigned(portRaw)
	fromRaw, okFrom := params.first("from")
	toRaw, okTo := params.first("to")
	granRaw, okGran := params.first("granularity")
	if !okOID || !okOIDNum || orderID == 0 || !okPort || !okPortNum || portVal == 0 || portVal > 255 || !okFrom || !okTo || !okGran {
		return badReqResp(r, "订单采样查询参数无效")
	}
	fromAt, err1 := time.Parse(time.RFC3339Nano, fromRaw)
	toAt, err2 := time.Parse(time.RFC3339Nano, toRaw)
	if err1 != nil || err2 != nil || !fromAt.Before(toAt) || toAt.Sub(fromAt) > curveMaxWindow {
		return badReqResp(r, "订单采样查询参数无效")
	}
	var reqSecs int64
	switch granRaw {
	case "auto":
		reqSecs = 0
	case "15min":
		reqSecs = 900
	case "hourly":
		reqSecs = 3600
	default:
		return badReqResp(r, "订单采样查询参数无效")
	}
	view := "series"
	if v, ok := params.first("view"); ok {
		if v == "latest" || v == "history" {
			view = v
		}
	}
	portNo := uint8(portVal)

	whereSQL := ` FROM charge_process WHERE order_no = ? AND charge_order_id = ? AND device_id = ? AND port_no = ? AND ts >= ? AND ts <= ?`
	whereArgs := []any{orderNo, orderID, deviceID, portNo, sqlTime(fromAt), sqlTime(toAt)}

	curve, err := func() (curveDTO, error) {
		var interval int64
		if view != "latest" {
			var total int64
			if err := h.deps.DB.QueryRowContext(r.Context(), `SELECT COUNT(*)`+whereSQL, whereArgs...).Scan(&total); err != nil {
				return curveDTO{}, err
			}
			if reqSecs == 0 && total <= curveMaxPoints {
				interval = 0
			} else {
				span := toAt.Unix() - fromAt.Unix()
				interval = span/curveMaxPoints + 1
				if reqSecs > interval {
					interval = reqSecs
				}
			}
		}

		var q string
		var args []any
		if interval > 0 {
			fromSQL := sqlTime(fromAt)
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
			if view == "latest" {
				q += ` ORDER BY ts DESC, id DESC LIMIT 1`
			} else {
				q += ` ORDER BY ts, id LIMIT 2000`
			}
		}

		rows, err := h.deps.DB.QueryContext(r.Context(), q, args...)
		if err != nil {
			return curveDTO{}, err
		}
		defer func() { _ = rows.Close() }()

		series := make([]curvePoint, 0)
		for rows.Next() {
			var ts time.Time
			var pw, vv, tc, mkwh sql.NullFloat64
			if err := rows.Scan(&ts, &pw, &vv, &tc, &mkwh); err != nil {
				return curveDTO{}, err
			}
			pt := curvePoint{Ts: ts.UTC()}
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
			return curveDTO{}, err
		}

		summary := make(map[string]string)
		if view == "history" {
			var maxP, avgP, maxT sql.NullString
			err := h.deps.DB.QueryRowContext(
				r.Context(),
				`SELECT CAST(CAST(MAX(power_deciwatts) / 10 AS DECIMAL(18,6)) AS CHAR),
				 CAST(CAST(AVG(power_deciwatts) / 10 AS DECIMAL(18,6)) AS CHAR),
				 CAST(CAST(MAX(temperature_c) AS DECIMAL(18,6)) AS CHAR)`+whereSQL,
				whereArgs...,
			).Scan(&maxP, &avgP, &maxT)
			if err != nil {
				return curveDTO{}, err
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
		return curveDTO{
			Series:                  series,
			Summary:                 summary,
			SamplingIntervalSeconds: interval,
		}, nil
	}()

	if view == "latest" && (err != nil || len(curve.Series) == 0) && h.deps.Latest != nil {
		if sample, ok := h.deps.Latest.Find(deviceID, portNo, time.Now().UTC()); ok &&
			sample.OrderID == orderID && sample.OrderNo == orderNo &&
			!sample.At.Before(fromAt) && !sample.At.After(toAt) {
			pw := float64(sample.PowerDeciwatts) / 10.0
			vv := float64(sample.VoltageV)
			tc := float64(sample.TemperatureC)
			mkwh := float64(sample.ChargedMwh) / 1_000_000.0
			return okResp(r, curveDTO{
				Series: []curvePoint{{
					Ts:           sample.At.UTC(),
					PowerW:       &pw,
					VoltageV:     &vv,
					TemperatureC: &tc,
					MeterKWh:     &mkwh,
				}},
				Summary:                 map[string]string{},
				SamplingIntervalSeconds: 0,
			})
		}
	}

	if err != nil {
		slog.Warn("读取订单曲线失败", "error", err)
		return unavailResp(r, 5003, "订单曲线暂不可读取")
	}
	return okResp(r, curve)
}
