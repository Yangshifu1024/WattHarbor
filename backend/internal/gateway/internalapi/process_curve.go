package internalapi

import (
	"log/slog"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/web"

	"wattharbor/internal/gateway/store"
)

type processPointReply struct {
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

	rows, err := store.ListChargeProcess(r.Context(), h.deps.DB, store.ChargeProcessRequest{
		OrderNo:  orderNo,
		AfterID:  afterID,
		OrderID:  orderID,
		DeviceID: deviceID,
		PortNo:   portNo,
		Limit:    limit + 1,
	})
	if err != nil {
		slog.Warn("充电过程查询失败", "error", err)
		return unavailResp(r, 5003, "充电过程暂不可读取")
	}

	items := make([]processPointReply, 0, len(rows))
	for _, row := range rows {
		pt := processPointReply{
			ID:               row.ID,
			Ts:               row.Ts.UTC(),
			PowerW:           float64(row.PowerDeciwatts) / 10.0,
			ChargedKWh:       float64(row.ChargedMwh) / 1_000_000.0,
			RemainingKWh:     float64(row.RemainingMwh) / 1_000_000.0,
			ChargedSeconds:   uint32(row.ChargedSeconds),
			RemainingSeconds: uint32(row.RemainingSeconds),
			SignalStrength:   row.SignalStrength,
		}
		if row.PortStatus.Valid {
			v := uint8(row.PortStatus.Int64)
			pt.PortStatus = &v
		}
		if row.VoltageV.Valid {
			v := uint16(row.VoltageV.Int64)
			pt.VoltageV = &v
		}
		if row.TemperatureC.Valid {
			v := int16(row.TemperatureC.Int64)
			pt.TemperatureC = &v
		}
		if row.DeviceStatus.Valid {
			v := uint8(row.DeviceStatus.Int64)
			pt.DeviceStatus = &v
		}
		items = append(items, pt)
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

// curveMaxWindow 是单次曲线查询允许的最大时间跨度。
const curveMaxWindow = 3 * 366 * 24 * time.Hour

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

	curve, err := store.ChargeCurve(r.Context(), h.deps.DB, store.ChargeCurveRequest{
		OrderNo:         orderNo,
		OrderID:         orderID,
		DeviceID:        deviceID,
		PortNo:          portNo,
		From:            fromAt,
		To:              toAt,
		IntervalSeconds: reqSecs,
		View:            view,
	})

	if view == "latest" && (err != nil || len(curve.Series) == 0) && h.deps.Latest != nil {
		if sample, ok := h.deps.Latest.Find(deviceID, portNo, time.Now().UTC()); ok &&
			sample.OrderID == orderID && sample.OrderNo == orderNo &&
			!sample.At.Before(fromAt) && !sample.At.After(toAt) {
			pw := float64(sample.PowerDeciwatts) / 10.0
			vv := float64(sample.VoltageV)
			tc := float64(sample.TemperatureC)
			mkwh := float64(sample.ChargedMwh) / 1_000_000.0
			return okResp(r, store.ChargeCurveReply{
				Series: []store.ChargeCurvePointReply{{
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
