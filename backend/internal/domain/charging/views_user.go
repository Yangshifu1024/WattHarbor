package charging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/serviceclient"
)

// userOrderSummaryCols 查询 C 端订单公共摘要列：
// - business_status：设备履约状态（pending_start/charging/completed/failed/cancelled），不受退款影响；
// - payment_status：已确认到账或退款的资金终态；
// - refund_status：根据在途 refund_record 与 payment_status 实时派生，不在 charge_order 冗余落库。
const userOrderSummaryCols = `c.order_no, c.device_id, c.port_no,
	CAST(c.business_status AS CHAR) AS business_status,
	CAST(c.payment_status AS CHAR) AS payment_status,
	CASE WHEN c.payment_order_id IS NOT NULL AND EXISTS (
		SELECT 1 FROM refund_record r WHERE r.payment_order_id = c.payment_order_id
		AND r.status IN ('pending','processing') AND r.deleted_at IS NULL
	) THEN 'processing'
	WHEN c.payment_status = 'refunded' THEN 'refunded'
	WHEN c.payment_status = 'partial_refunded' THEN 'partial_refunded'
	ELSE 'none' END AS refund_status,
	c.started_at, c.ended_at`

var (
	// ErrUserOrderInvalid 表示用户订单号格式或查询参数无效。
	ErrUserOrderInvalid = errors.New("订单号无效")
	// ErrUserOrderNotFound 表示该用户名下未找到指定订单。
	ErrUserOrderNotFound = errors.New("充电订单不存在")
	// ErrUserOrderStateConflict 表示订单尚未开始或时间窗无效。
	ErrUserOrderStateConflict = errors.New("订单尚未开始充电")
	// ErrUserOrderSpanInvalid 表示订单起止时间边界异常。
	ErrUserOrderSpanInvalid = errors.New("订单时间窗无效")
	// ErrUserCurveTooWide 表示曲线时间窗超过允许跨度或粒度点数上限。
	ErrUserCurveTooWide = errors.New("订单起止时间跨度超过查询上限")
	// ErrUserCurvePointsExceeded 表示细粒度查询点数超过 2000 点。
	ErrUserCurvePointsExceeded = errors.New("订单时间窗超过当前粒度的最大点数，请使用更粗粒度")
)

// UserOrderSummary 描述 C 端订单公共摘要字段。
type UserOrderSummary struct {
	OrderNo        string     `json:"order_no"`
	BusinessStatus string     `json:"business_status"`
	PaymentStatus  string     `json:"payment_status"`
	RefundStatus   string     `json:"refund_status"`
	DeviceID       string     `json:"device_id"`
	PortNo         uint8      `json:"port_no"`
	StartedAt      *time.Time `json:"started_at"`
	EndedAt        *time.Time `json:"ended_at"`
}

func scanUserOrderSummary(s interface{ Scan(...any) error }, sum *UserOrderSummary, extra ...any) error {
	var st, ed sql.NullTime
	dest := []any{
		&sum.OrderNo, &sum.DeviceID, &sum.PortNo, &sum.BusinessStatus, &sum.PaymentStatus, &sum.RefundStatus,
		&st, &ed,
	}
	dest = append(dest, extra...)
	if err := s.Scan(dest...); err != nil {
		return err
	}
	if st.Valid {
		t := st.Time.UTC()
		sum.StartedAt = &t
	}
	if ed.Valid {
		t := ed.Time.UTC()
		sum.EndedAt = &t
	}
	return nil
}

// UserHistoryReply 描述 C 端历史充电订单列表项。
type UserHistoryReply struct {
	OrderID uint64 `json:"order_id"`
	UserOrderSummary
	ChargedKWh     *string `json:"charged_kwh"`
	ChargedSeconds *uint32 `json:"charged_seconds"`
	ElectricCents  *int64  `json:"electric_cents"`
	ServiceCents   *int64  `json:"service_cents"`
	TotalCents     *int64  `json:"total_cents"`
	DiscountCents  int64   `json:"discount_cents"`
}

type userFeeReceipt struct {
	ElectricCents  *int64 `json:"electric_cents"`
	ServiceCents   *int64 `json:"service_cents"`
	TotalCents     *int64 `json:"total_cents"`
	shortfallCents int64
}

// UserCutoffReply 描述订单详细视图内的计费截止点信息。
type UserCutoffReply struct {
	CutoffAt *time.Time `json:"cutoff_at"`
	Reason   string     `json:"reason"`
}

// UserCardOperationReply 描述用户订单关联在线卡操作明细。
type UserCardOperationReply struct {
	OperationID   string `json:"operation_id"`
	DeviceID      string `json:"device_id"`
	EventID       string `json:"event_id"`
	ChargeOrderID uint64 `json:"charge_order_id"`
	CardID        uint64 `json:"card_id"`
	Kind          string `json:"kind"`
	PriceCents    int64  `json:"price_cents"`
	Minutes       uint16 `json:"minutes"`
	Status        string `json:"status"`
}

// UserPaymentReply 描述订单详情关联的支付单摘要。
type UserPaymentReply struct {
	OrderNo       string `json:"order_no"`
	TotalCents    int64  `json:"total_cents"`
	PaidCents     int64  `json:"paid_cents"`
	RefundedCents int64  `json:"refunded_cents"`
	Status        string `json:"status"`
}

// UserRefundReply 描述订单关联的退款记录条目。
type UserRefundReply struct {
	RefundNo    string    `json:"refund_no"`
	RefundCents int64     `json:"refund_cents"`
	Status      string    `json:"status"`
	Reason      *string   `json:"reason"`
	CreatedAt   time.Time `json:"created_at"`
}

// UserOrderDetailReply 描述用户充电订单详情及轮询快照基础结构。
type UserOrderDetailReply struct {
	UserOrderSummary
	ChargedKWh               any                      `json:"charged_kwh"`
	ChargedSeconds           *uint32                  `json:"charged_seconds"`
	DiscountCents            int64                    `json:"discount_cents"`
	ElectricCents            *int64                   `json:"electric_cents,omitempty"`
	ServiceCents             *int64                   `json:"service_cents,omitempty"`
	TotalCents               *int64                   `json:"total_cents,omitempty"`
	ShortfallCents           *int64                   `json:"shortfall_cents,omitempty"`
	Display                  *pricing.Display         `json:"display,omitempty"`
	Offer                    any                      `json:"offer,omitempty"`
	Tariff                   any                      `json:"tariff,omitempty"`
	TariffLines              []string                 `json:"tariff_lines,omitempty"`
	RuleDescription          *string                  `json:"rule_description,omitempty"`
	BillingStatus            string                   `json:"billing_status"`
	CardOperations           []UserCardOperationReply `json:"card_operations"`
	StartConfirmationPending bool                     `json:"start_confirmation_pending"`
	BillingCutoff            UserCutoffReply          `json:"billing_cutoff"`
	Payment                  *UserPaymentReply        `json:"payment,omitempty"`
	Refunds                  *[]UserRefundReply       `json:"refunds,omitempty"`
}

// UserOrderSnapshotReply 描述小程序轮询进行中订单快照。
type UserOrderSnapshotReply struct {
	UserOrderDetailReply
	PollContinue       bool       `json:"poll_continue"`
	NextPollAfterMS    uint16     `json:"next_poll_after_ms"`
	TelemetryAvailable bool       `json:"telemetry_available"`
	ElapsedSeconds     *int64     `json:"elapsed_seconds,omitempty"`
	TelemetryAt        *time.Time `json:"telemetry_at,omitempty"`
	CurrentPowerW      *float64   `json:"current_power_w,omitempty"`
	VoltageV           *float64   `json:"voltage_v,omitempty"`
	TemperatureC       *float64   `json:"temperature_c,omitempty"`
	Live               *Live      `json:"live,omitempty"`
	LiveUnavailable    string     `json:"live_unavailable,omitempty"`
}

// CurvePoint 描述充电功率/电量时序采样点。
type CurvePoint struct {
	TS         string   `json:"ts"`
	PowerW     *float64 `json:"power_w"`
	CurrentA   *float64 `json:"current_a"`
	VoltageV   *float64 `json:"voltage_v"`
	TempC      *float64 `json:"temperature_c"`
	BatterySOC *float64 `json:"battery_soc"`
	MeterKWh   *float64 `json:"meter_kwh"`
}

type gatewayCurveReply struct {
	Series                  []CurvePoint   `json:"series"`
	Summary                 map[string]any `json:"summary"`
	SamplingIntervalSeconds int64          `json:"sampling_interval_seconds"`
}

// UserLiveCurveReply 描述进行中订单固定窗口的实时充电曲线。
type UserLiveCurveReply struct {
	OrderNo                 string       `json:"order_no"`
	Window                  string       `json:"window"`
	From                    time.Time    `json:"from"`
	To                      time.Time    `json:"to"`
	Series                  []CurvePoint `json:"series"`
	Count                   int          `json:"count"`
	SamplingIntervalSeconds int64        `json:"sampling_interval_seconds"`
}

// UserHistoricalCurveReply 描述历史充电订单的按粒度汇总曲线。
type UserHistoricalCurveReply struct {
	OrderID                 uint64         `json:"order_id"`
	OrderNo                 string         `json:"order_no"`
	Granularity             string         `json:"granularity"`
	Series                  []CurvePoint   `json:"series"`
	Summary                 map[string]any `json:"summary"`
	BoundaryApproximate     bool           `json:"boundary_approximate"`
	SamplingIntervalSeconds int64          `json:"sampling_interval_seconds"`
}

// GetUserOngoing 返回用户当前处于 pending_start 或 charging 的最新一笔订单；无进行中返回 nil。
func GetUserOngoing(ctx context.Context, db *sql.DB, userID uint64) (*UserOrderSummary, error) {
	row := db.QueryRowContext(
		ctx,
		`SELECT `+userOrderSummaryCols+` FROM charge_order c
		 WHERE c.deleted_at IS NULL AND c.business_status IN ('pending_start','charging') AND c.user_id = ?
		 ORDER BY c.id DESC LIMIT 1`,
		userID,
	)
	var sum UserOrderSummary
	err := scanUserOrderSummary(row, &sum)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sum, nil
}

// ListUserHistory 分页查询用户充电订单历史并回填计费回执金额。
func ListUserHistory(ctx context.Context, db *sql.DB, userID uint64, page paging.Page, bizStatus, payStatus string) ([]UserHistoryReply, int64, error) {
	where := " FROM charge_order c WHERE c.deleted_at IS NULL AND c.user_id = ?"
	args := []any{userID}
	if bizStatus != "" {
		where += " AND c.business_status = ?"
		args = append(args, bizStatus)
	}
	if payStatus != "" {
		where += " AND c.payment_status = ?"
		args = append(args, payStatus)
	}

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	qArgs := append(append([]any{}, args...), page.Size, page.Offset())
	rows, err := db.QueryContext(
		ctx,
		`SELECT `+userOrderSummaryCols+`, c.id, CAST(c.charged_kwh AS CHAR) AS charged_kwh, c.charged_seconds, c.discount_cents`+
			where+` ORDER BY c.id DESC LIMIT ? OFFSET ?`,
		qArgs...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]UserHistoryReply, 0)
	orderIDs := make([]uint64, 0)
	for rows.Next() {
		var r UserHistoryReply
		var kwh sql.NullString
		var secs sql.NullInt64
		if err := scanUserOrderSummary(rows, &r.UserOrderSummary, &r.OrderID, &kwh, &secs, &r.DiscountCents); err != nil {
			return nil, 0, err
		}
		if kwh.Valid {
			v := kwh.String
			r.ChargedKWh = &v
		}
		if secs.Valid {
			v := uint32(secs.Int64)
			r.ChargedSeconds = &v
		}
		items = append(items, r)
		orderIDs = append(orderIDs, r.OrderID)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(orderIDs) > 0 {
		fees, err := loadUserFeeReceipts(ctx, db, orderIDs)
		if err != nil {
			return nil, 0, fmt.Errorf("费用暂时无法读取: %w", err)
		}
		for i := range items {
			if f, ok := fees[items[i].OrderID]; ok {
				var elec, svc, tot int64
				if f.ElectricCents != nil {
					elec = *f.ElectricCents
				}
				if f.ServiceCents != nil {
					svc = *f.ServiceCents
				}
				if f.TotalCents != nil {
					tot = *f.TotalCents
				}
				items[i].ElectricCents = &elec
				items[i].ServiceCents = &svc
				items[i].TotalCents = &tot
			}
		}
	}
	return items, total, nil
}

func loadUserFeeReceipts(ctx context.Context, db *sql.DB, ids []uint64) (map[uint64]userFeeReceipt, error) {
	placeholders := strings.Repeat("?,", len(ids))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := db.QueryContext(
		ctx,
		fmt.Sprintf("SELECT charge_order_id, result_json, shortfall_cents FROM charge_fee_receipt WHERE charge_order_id IN (%s)", placeholders),
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[uint64]userFeeReceipt, len(ids))
	for rows.Next() {
		var id uint64
		var raw []byte
		var shortfall int64
		if err := rows.Scan(&id, &raw, &shortfall); err != nil {
			return nil, err
		}
		var fee userFeeReceipt
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &fee); err != nil {
				continue
			}
		}
		fee.shortfallCents = shortfall
		out[id] = fee
	}
	return out, rows.Err()
}

type ownedUserOrder struct {
	id             uint64
	summary        UserOrderSummary
	chargedKWh     *string
	chargedSeconds *uint32
	discountCents  int64
	paymentID      *uint64
}

func loadOwnedUserOrder(ctx context.Context, db *sql.DB, userID uint64, rawOrderNo string) (*ownedUserOrder, error) {
	no := strings.TrimSpace(rawOrderNo)
	if len(no) < 1 || len(no) > 64 {
		return nil, ErrUserOrderInvalid
	}
	var o ownedUserOrder
	var kwh sql.NullString
	var secs, pay sql.NullInt64
	row := db.QueryRowContext(
		ctx,
		`SELECT `+userOrderSummaryCols+`, c.id, CAST(c.charged_kwh AS CHAR) AS charged_kwh, c.charged_seconds, c.discount_cents, c.payment_order_id
		 FROM charge_order c WHERE c.deleted_at IS NULL AND c.user_id = ? AND c.order_no = ? LIMIT 1`,
		userID, no,
	)
	err := scanUserOrderSummary(row, &o.summary, &o.id, &kwh, &secs, &o.discountCents, &pay)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUserOrderNotFound
	}
	if err != nil {
		return nil, err
	}
	if kwh.Valid {
		v := kwh.String
		o.chargedKWh = &v
	}
	if secs.Valid {
		v := uint32(secs.Int64)
		o.chargedSeconds = &v
	}
	if pay.Valid && pay.Int64 > 0 {
		v := uint64(pay.Int64)
		o.paymentID = &v
	}
	return &o, nil
}

func buildUserBaseView(ctx context.Context, db *sql.DB, o *ownedUserOrder) (*UserOrderDetailReply, error) {
	fees, err := loadUserFeeReceipts(ctx, db, []uint64{o.id})
	if err != nil {
		return nil, err
	}
	var snapRaw sql.NullString
	var billStatus, cutoffReason sql.NullString
	var cutoffAt sql.NullTime
	if err := db.QueryRowContext(
		ctx,
		`SELECT p.pricing_snapshot, CAST(j.status AS CHAR) AS billing_status, c.cutoff_at, c.reason
		 FROM (SELECT CAST(? AS UNSIGNED) AS id) order_id
		 LEFT JOIN charge_order_pricing p ON p.charge_order_id = order_id.id
		 LEFT JOIN charge_billing_job j ON j.charge_order_id = order_id.id
		 LEFT JOIN charge_billing_cutoff c ON c.charge_order_id = order_id.id`,
		o.id,
	).Scan(&snapRaw, &billStatus, &cutoffAt, &cutoffReason); err != nil {
		return nil, err
	}
	var pres pricing.Presentation
	if snapRaw.Valid {
		pres = pricing.PresentationFromSnapshot(json.RawMessage(snapRaw.String))
	}
	cutoff := UserCutoffReply{}
	if cutoffAt.Valid {
		t := cutoffAt.Time.UTC()
		cutoff.CutoffAt = &t
	}
	if cutoffReason.Valid {
		cutoff.Reason = cutoffReason.String
	}

	opRows, err := db.QueryContext(
		ctx,
		`SELECT operation_id, device_id, event_id, charge_order_id, card_id, price_cents, minutes,
		 CAST(kind AS CHAR) AS kind, CAST(status AS CHAR) AS status
		 FROM card_operation WHERE charge_order_id = ? ORDER BY created_at`,
		o.id,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = opRows.Close() }()

	ops := make([]UserCardOperationReply, 0)
	for opRows.Next() {
		var op UserCardOperationReply
		if err := opRows.Scan(&op.OperationID, &op.DeviceID, &op.EventID, &op.ChargeOrderID, &op.CardID, &op.PriceCents, &op.Minutes, &op.Kind, &op.Status); err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	if err := opRows.Err(); err != nil {
		return nil, err
	}

	var kwhAny any
	if o.chargedKWh != nil {
		kwhAny = *o.chargedKWh
	}
	view := &UserOrderDetailReply{
		UserOrderSummary:         o.summary,
		ChargedKWh:               kwhAny,
		ChargedSeconds:           o.chargedSeconds,
		DiscountCents:            o.discountCents,
		Display:                  pres.Display,
		Offer:                    pres.Offer,
		Tariff:                   pres.Tariff,
		TariffLines:              pres.TariffLines,
		RuleDescription:          pres.RuleDescription,
		BillingStatus:            billStatus.String,
		CardOperations:           ops,
		StartConfirmationPending: o.summary.BusinessStatus == "pending_start",
		BillingCutoff:            cutoff,
	}
	if fee, ok := fees[o.id]; ok {
		var elec, svc, tot int64
		if fee.ElectricCents != nil {
			elec = *fee.ElectricCents
		}
		if fee.ServiceCents != nil {
			svc = *fee.ServiceCents
		}
		if fee.TotalCents != nil {
			tot = *fee.TotalCents
		}
		sh := fee.shortfallCents
		view.ElectricCents = &elec
		view.ServiceCents = &svc
		view.TotalCents = &tot
		view.ShortfallCents = &sh
	}
	return view, nil
}

// GetUserOrderDetail 读取已授权用户订单完整详情（含支付单及退款记录）。
func GetUserOrderDetail(ctx context.Context, db *sql.DB, userID uint64, orderNo string) (*UserOrderDetailReply, error) {
	o, err := loadOwnedUserOrder(ctx, db, userID, orderNo)
	if err != nil {
		return nil, err
	}
	view, err := buildUserBaseView(ctx, db, o)
	if err != nil {
		return nil, err
	}
	if o.paymentID != nil {
		var p UserPaymentReply
		err := db.QueryRowContext(
			ctx,
			`SELECT order_no, total_cents, paid_cents, refunded_cents, CAST(status AS CHAR) AS status
			 FROM payment_order WHERE id = ? AND user_id = ? AND deleted_at IS NULL LIMIT 1`,
			*o.paymentID, userID,
		).Scan(&p.OrderNo, &p.TotalCents, &p.PaidCents, &p.RefundedCents, &p.Status)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			view.Payment = &p
		}
	}
	refRows, err := db.QueryContext(
		ctx,
		`SELECT refund_no, refund_cents, CAST(status AS CHAR) AS status, reason, created_at
		 FROM refund_record WHERE biz_type = 'charge' AND biz_id = ? AND user_id = ? AND deleted_at IS NULL ORDER BY id DESC`,
		o.id, userID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = refRows.Close() }()

	refunds := make([]UserRefundReply, 0)
	for refRows.Next() {
		var r UserRefundReply
		var reason sql.NullString
		if err := refRows.Scan(&r.RefundNo, &r.RefundCents, &r.Status, &reason, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.CreatedAt = r.CreatedAt.UTC()
		if reason.Valid {
			v := reason.String
			r.Reason = &v
		}
		refunds = append(refunds, r)
	}
	if err := refRows.Err(); err != nil {
		return nil, err
	}
	view.Refunds = &refunds
	return view, nil
}

// GetUserOrderSnapshot 查询用户订单轮询快照（含实时遥测观测及估费）。
func GetUserOrderSnapshot(ctx context.Context, db *sql.DB, gw *serviceclient.Client, userID uint64, orderNo string) (*UserOrderSnapshotReply, error) {
	o, err := loadOwnedUserOrder(ctx, db, userID, orderNo)
	if err != nil {
		return nil, err
	}
	view, err := buildUserBaseView(ctx, db, o)
	if err != nil {
		return nil, err
	}
	snap := &UserOrderSnapshotReply{
		UserOrderDetailReply: *view,
		PollContinue:         o.summary.BusinessStatus == "pending_start" || o.summary.BusinessStatus == "charging",
		NextPollAfterMS:      5000,
	}
	if o.summary.BusinessStatus == "charging" && o.summary.StartedAt != nil {
		start := o.summary.StartedAt.UTC()
		liveRes := ReadLive(ctx, db, gw, o.id, o.summary.DeviceID, o.summary.PortNo, start)
		snap.Live = liveRes.View
		snap.LiveUnavailable = liveRes.Unavailable

		now := time.Now().UTC()
		elapsed := max(int64(now.Sub(start).Seconds()), 0)
		snap.ElapsedSeconds = &elapsed

		from := start
		if twoMinAgo := now.Add(-2 * time.Minute); twoMinAgo.After(from) {
			from = twoMinAgo
		}
		if gw != nil && from.Before(now) {
			curve, err := readGatewayCurve(ctx, gw, o, from, now, "auto", "latest")
			if err != nil {
				slog.Warn("最新充电观测暂不可读取", "error", err)
			} else if len(curve.Series) > 0 {
				pt := curve.Series[len(curve.Series)-1]
				if ts, pErr := time.Parse(time.RFC3339Nano, pt.TS); pErr == nil {
					t := ts.UTC()
					snap.TelemetryAt = &t
				}
				snap.CurrentPowerW = pt.PowerW
				snap.VoltageV = pt.VoltageV
				snap.TemperatureC = pt.TempC
				snap.TelemetryAvailable = pt.PowerW != nil || pt.MeterKWh != nil
				if pt.MeterKWh != nil {
					snap.ChargedKWh = *pt.MeterKWh
				}
			}
		}
	}
	return snap, nil
}

// GetUserLiveCurve 读取进行中订单的最近实时充电曲线（window 为 last_30min / last_2h / last_24h）。
func GetUserLiveCurve(ctx context.Context, db *sql.DB, gw *serviceclient.Client, userID uint64, orderNo, window string) (*UserLiveCurveReply, error) {
	o, err := loadOwnedUserOrder(ctx, db, userID, orderNo)
	if err != nil {
		return nil, err
	}
	var dur time.Duration
	switch strings.TrimSpace(window) {
	case "", "last_30min":
		window = "last_30min"
		dur = 30 * time.Minute
	case "last_2h":
		dur = 2 * time.Hour
	case "last_24h":
		dur = 24 * time.Hour
	default:
		return nil, errors.New("window 须为允许的 last_30min、last_2h 或 last_24h")
	}
	if gw == nil {
		return nil, errors.New("未配置 Gateway 曲线服务")
	}
	to := time.Now().UTC()
	from := to.Add(-dur)
	out := &UserLiveCurveReply{
		OrderNo: o.summary.OrderNo,
		Window:  window,
		From:    from,
		To:      to,
		Series:  make([]CurvePoint, 0),
	}
	if o.summary.StartedAt != nil {
		begin := o.summary.StartedAt.UTC()
		if from.After(begin) {
			begin = from
		}
		end := to
		if o.summary.EndedAt != nil && o.summary.EndedAt.UTC().Before(end) {
			end = o.summary.EndedAt.UTC()
		}
		if begin.Before(end) {
			curve, err := readGatewayCurve(ctx, gw, o, begin, end, "auto", "")
			if err != nil {
				return nil, err
			}
			out.Series = curve.Series
			out.Count = len(curve.Series)
			out.SamplingIntervalSeconds = curve.SamplingIntervalSeconds
		}
	}
	return out, nil
}

// GetUserHistoricalCurve 读取历史充电订单曲线（支持 auto / 15min / hourly 粒度）。
func GetUserHistoricalCurve(ctx context.Context, db *sql.DB, gw *serviceclient.Client, userID uint64, orderNo, granularity string) (*UserHistoricalCurveReply, error) {
	o, err := loadOwnedUserOrder(ctx, db, userID, orderNo)
	if err != nil {
		return nil, err
	}
	if o.summary.StartedAt == nil {
		return nil, ErrUserOrderStateConflict
	}
	var bucket int64
	switch granularity {
	case "", "15min":
		granularity = "15min"
		bucket = 900
	case "hourly":
		bucket = 3600
	case "auto":
		bucket = 0
	default:
		return nil, errors.New("granularity 须为 auto、15min 或 hourly")
	}
	start := o.summary.StartedAt.UTC()
	end := time.Now().UTC()
	if o.summary.EndedAt != nil {
		end = o.summary.EndedAt.UTC()
	}
	if !start.Before(end) {
		return nil, ErrUserOrderSpanInvalid
	}
	maxWindow := 3 * 366 * 24 * time.Hour
	if end.Sub(start) > maxWindow {
		return nil, ErrUserCurveTooWide
	}
	if bucket > 0 && floorDiv(end.Unix(), bucket)-floorDiv(start.Unix(), bucket)+1 > int64(maxQueryPoints) {
		return nil, ErrUserCurvePointsExceeded
	}
	if gw == nil {
		return nil, errors.New("未配置 Gateway 曲线服务")
	}
	curve, err := readGatewayCurve(ctx, gw, o, start, end, granularity, "history")
	if err != nil {
		return nil, err
	}
	if curve.Summary == nil {
		curve.Summary = make(map[string]any)
	}
	if o.chargedKWh != nil {
		curve.Summary["total_kwh"] = *o.chargedKWh
	}
	return &UserHistoricalCurveReply{
		OrderID:                 o.id,
		OrderNo:                 o.summary.OrderNo,
		Granularity:             granularity,
		Series:                  curve.Series,
		Summary:                 curve.Summary,
		BoundaryApproximate:     false,
		SamplingIntervalSeconds: curve.SamplingIntervalSeconds,
	}, nil
}

func floorDiv(a, b int64) int64 {
	q := a / b
	r := a % b
	if r < 0 {
		q--
	}
	return q
}

func readGatewayCurve(ctx context.Context, gw *serviceclient.Client, o *ownedUserOrder, from, to time.Time, granularity, view string) (*gatewayCurveReply, error) {
	maxWindow := 3 * 366 * 24 * time.Hour
	if o.id == 0 || o.summary.DeviceID == "" || strings.TrimSpace(o.summary.DeviceID) != o.summary.DeviceID || o.summary.PortNo == 0 || !from.Before(to) || to.Sub(from) > maxWindow {
		return nil, errors.New("订单曲线请求身份或时间无效")
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	q := url.Values{}
	q.Set("charge_order_id", strconv.FormatUint(o.id, 10))
	q.Set("device_id", o.summary.DeviceID)
	q.Set("port_no", strconv.FormatUint(uint64(o.summary.PortNo), 10))
	q.Set("from", from.UTC().Format(time.RFC3339Nano))
	q.Set("to", to.UTC().Format(time.RFC3339Nano))
	q.Set("granularity", granularity)
	if view != "" {
		q.Set("view", view)
	}

	req, err := gw.BuildRequest(
		reqCtx, http.MethodGet,
		[]string{"api", "v1", "internal", "charge-orders", o.summary.OrderNo, "curve"},
		q, nil,
	)
	if err != nil {
		return nil, err
	}
	resp, err := gw.Send(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	curve, err := serviceclient.BoundedJSON[gatewayCurveReply](resp, http.StatusOK, 4<<20)
	if err != nil {
		return nil, err
	}
	if len(curve.Series) > maxQueryPoints || (view == "latest" && len(curve.Series) > 1) || curve.SamplingIntervalSeconds < 0 {
		return nil, errors.New("曲线响应超出限制")
	}
	for i := range curve.Series {
		ts, err := time.Parse(time.RFC3339Nano, curve.Series[i].TS)
		if err != nil {
			return nil, err
		}
		if ts.Before(from) || ts.After(to) {
			return nil, errors.New("曲线时间点超出请求范围")
		}
		if view == "" {
			curve.Series[i].TS = ts.UTC().Format(time.RFC3339Nano)
		}
	}
	return &curve, nil
}
