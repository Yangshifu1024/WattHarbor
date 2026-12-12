package charging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/charging/orderscope"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

const adminStartSource = `(CASE
		WHEN EXISTS (SELECT 1 FROM card_charge cc WHERE cc.charge_order_id=c.id) THEN 'card'
		WHEN p.pay_method='balance' THEN 'balance'
		WHEN p.pay_method='wechat' THEN 'payment' ELSE NULL END)`

// AdminOrderFilters 描述管理端充电订单列表的过滤参数。
type AdminOrderFilters struct {
	BusinessStatus string
	PaymentStatus  string
	StartSource    string
	OrderNo        string
	DeviceID       string
	StationID      *uint64
	StartedFrom    *time.Time
	StartedTo      *time.Time
}

// AdminOrderBilling 描述订单详情关联的计费单号摘要。
type AdminOrderBilling struct {
	CalculationNo string `json:"calculation_no"`
}

// AdminOrderCardPurchase 描述刷卡订单累加购买记录。
type AdminOrderCardPurchase struct {
	PaidCents        int64  `db:"paid_cents" json:"paid_cents"`
	PurchasedMinutes uint16 `db:"purchased_minutes" json:"purchased_minutes"`
	MaxMinutes       uint16 `db:"max_minutes" json:"max_minutes"`
}

// AdminOrderSelectedPackage 描述订单下单时冻结的套餐及展示方案视图。
type AdminOrderSelectedPackage struct {
	Offer       pricing.Offer           `json:"offer"`
	Scheme      json.RawMessage         `json:"scheme,omitempty"`
	BillingMode string                  `json:"billing_mode"`
	RuleVersion uint32                  `json:"rule_version"`
	Card        *AdminOrderCardPurchase `json:"card,omitempty"`
}

// AdminOrder 描述后台订单列表与详情实体。
type AdminOrder struct {
	Live                       *Live                      `json:"live,omitempty"`
	LiveUnavailable            string                     `json:"live_unavailable,omitempty"`
	OrderID                    uint64                     `json:"order_id"`
	OrderNo                    string                     `json:"order_no"`
	UserID                     string                     `json:"user_id"`
	DeviceID                   string                     `json:"device_id"`
	PortNo                     uint8                      `json:"port_no"`
	StationID                  *uint64                    `json:"station_id"`
	StationName                *string                    `json:"station_name"`
	BusinessStatus             string                     `json:"business_status"`
	PaymentStatus              string                     `json:"payment_status"`
	StartSource                *string                    `json:"start_source"`
	SelectedSchemeName         *string                    `json:"selected_scheme_name"`
	SelectedPackageName        *string                    `json:"selected_package_name"`
	CreatedAt                  time.Time                  `json:"created_at"`
	StartedAt                  *time.Time                 `json:"started_at"`
	EndedAt                    *time.Time                 `json:"ended_at"`
	DurationSeconds            *uint32                    `json:"duration_seconds"`
	MeterKWh                   *string                    `json:"meter_kwh"`
	ElectricFeeCents           *int64                     `json:"electric_fee_cents"`
	ServiceFeeCents            *int64                     `json:"service_fee_cents"`
	TotalFeeCents              *int64                     `json:"total_fee_cents"`
	DiscountCents              int64                      `json:"discount_cents"`
	CouponName                 *string                    `json:"coupon_name,omitempty"`
	RefundStatus               string                     `json:"refund_status"`
	PaymentOrderID             *uint64                    `json:"payment_order_id"`
	PaymentOrderNo             *string                    `json:"payment_order_no"`
	PaymentOrderStatus         *string                    `json:"payment_order_status"`
	PaidCents                  *int64                     `json:"paid_cents"`
	RefundedCents              *int64                     `json:"refunded_cents"`
	FailureReason              *string                    `json:"failure_reason"`
	RefundApplicantID          *string                    `json:"refund_applicant_id"`
	InsuranceFeeCents          int64                      `json:"insurance_fee_cents"`
	InsurancePayoutCents       int64                      `json:"insurance_payout_cents"`
	InsuranceRefundStatus      string                     `json:"insurance_refund_status"`
	CanRefundPremium           bool                       `json:"can_refund_premium"`
	InsuranceRefundBlockReason string                     `json:"insurance_refund_block_reason,omitempty"`
	Billing                    *AdminOrderBilling         `json:"billing"`
	SelectedPackage            *AdminOrderSelectedPackage `json:"selected_package"`
}

// AdminOrderEvent 描述充电订单状态流转时间线事件。
type AdminOrderEvent struct {
	EventID string    `db:"event_id" json:"event_id"`
	At      time.Time `db:"occurred_at" json:"at"`
	Event   string    `db:"event" json:"event"`
	Actor   string    `db:"actor" json:"actor"`
	Detail  string    `db:"detail" json:"detail"`
}

// AdminProcessPoint 描述充电过程采样点。
type AdminProcessPoint struct {
	ID               uint64    `json:"id"`
	TS               time.Time `json:"ts"`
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

// AdminProcessReply 描述订单充电过程分页响应。
type AdminProcessReply struct {
	Items       []AdminProcessPoint `json:"items"`
	NextAfterID *uint64             `json:"next_after_id"`
}

// DashboardDay 描述按北京时间统计的单日订单量与已结算金额（分）。
type DashboardDay struct {
	Day             string `json:"day"`
	CompletedOrders int64  `json:"completed_orders"`
	SettledCents    int64  `json:"settled_cents"`
}

// DashboardInsurance 描述运营看板的净生效充电保费汇总（严格以 started_at IS NOT NULL 判定生效）。
type DashboardInsurance struct {
	InsuredOrdersCount int64 `json:"insured_orders_count"`
	PremiumIncomeCents int64 `json:"premium_income_cents"`
}

// DashboardMetrics 描述管理后台经营看板汇总统计。
type DashboardMetrics struct {
	ChargingOrders       int64              `json:"charging_orders"`
	TodayOrders          int64              `json:"today_orders"`
	TotalUsers           int64              `json:"total_users"`
	NewUsers             int64              `json:"new_users"`
	TodayChargingUsers   int64              `json:"today_charging_users"`
	StationCount         int64              `json:"station_count"`
	DeviceCount          int64              `json:"device_count"`
	TodayOrderUsers      int64              `json:"today_order_users"`
	TodayCompletedOrders int64              `json:"today_completed_orders"`
	TodaySettledCents    int64              `json:"today_settled_cents"`
	ActiveAlerts         int64              `json:"active_alerts"`
	Insurance            DashboardInsurance `json:"insurance"`
	DailyTrend           []DashboardDay     `json:"daily_trend"`
	UpdatedAt            time.Time          `json:"updated_at"`
}

type adminOrderRowEntity struct {
	OrderID               uint64         `db:"order_id"`
	OrderNo               string         `db:"order_no"`
	UserID                uint64         `db:"user_id"`
	DeviceID              string         `db:"device_id"`
	PortNo                uint8          `db:"port_no"`
	StationID             sql.NullInt64  `db:"station_id"`
	StationName           sql.NullString `db:"station_name"`
	BusinessStatus        string         `db:"business_status"`
	PaymentStatus         string         `db:"payment_status"`
	StartSource           sql.NullString `db:"start_source"`
	CreatedAt             time.Time      `db:"created_at"`
	StartedAt             sql.NullTime   `db:"started_at"`
	EndedAt               sql.NullTime   `db:"ended_at"`
	DurationSeconds       sql.NullInt64  `db:"duration_seconds"`
	MeterKWh              sql.NullString `db:"meter_kwh"`
	ElectricFeeCents      sql.NullInt64  `db:"electric_fee_cents"`
	ServiceFeeCents       sql.NullInt64  `db:"service_fee_cents"`
	TotalFeeCents         sql.NullInt64  `db:"total_fee_cents"`
	DiscountCents         int64          `db:"discount_cents"`
	PaymentOrderID        sql.NullInt64  `db:"payment_order_id"`
	PaymentOrderNo        sql.NullString `db:"payment_order_no"`
	PaymentOrderStatus    sql.NullString `db:"payment_order_status"`
	PaidCents             sql.NullInt64  `db:"paid_cents"`
	RefundedCents         sql.NullInt64  `db:"refunded_cents"`
	FailureReason         sql.NullString `db:"failure_reason"`
	RefundStatus          string         `db:"refund_status"`
	InsuranceFeeCents     int64          `db:"insurance_fee_cents"`
	InsurancePayoutCents  int64          `db:"insurance_payout_cents"`
	InsuranceRefundStatus string         `db:"insurance_refund_status"`
}

type selectedPricingEntity struct {
	ChargeOrderID uint64 `db:"charge_order_id"`
	Snapshot      []byte `db:"pricing_snapshot"`
}

type adminProcessOrderEntity struct {
	OrderNo  string `db:"order_no"`
	DeviceID string `db:"device_id"`
	PortNo   uint8  `db:"port_no"`
}

type dashboardHeadEntity struct {
	ChargingOrders     int64 `db:"charging_orders"`
	TodayOrders        int64 `db:"today_orders"`
	TodayOrderUsers    int64 `db:"today_order_users"`
	TodayChargingUsers int64 `db:"today_charging_users"`
	TotalUsers         int64 `db:"total_users"`
	NewUsers           int64 `db:"new_users"`
	StationCount       int64 `db:"station_count"`
	DeviceCount        int64 `db:"device_count"`
	ActiveAlerts       int64 `db:"active_alerts"`
}

type dashboardTrendEntity struct {
	Day      string `db:"day"`
	Orders   int64  `db:"orders"`
	CentsStr string `db:"cents_str"`
}

type dashboardInsuranceEntity struct {
	InsuredOrdersCount int64  `db:"insured_orders_count"`
	PremiumIncomeStr   string `db:"premium_income_str"`
}

func (r adminOrderRowEntity) toAdminOrder() AdminOrder {
	o := AdminOrder{
		OrderID:               r.OrderID,
		OrderNo:               r.OrderNo,
		UserID:                strconv.FormatUint(r.UserID, 10),
		DeviceID:              r.DeviceID,
		PortNo:                r.PortNo,
		BusinessStatus:        r.BusinessStatus,
		PaymentStatus:         r.PaymentStatus,
		DiscountCents:         r.DiscountCents,
		CreatedAt:             r.CreatedAt.UTC(),
		RefundStatus:          r.RefundStatus,
		InsuranceFeeCents:     r.InsuranceFeeCents,
		InsurancePayoutCents:  r.InsurancePayoutCents,
		InsuranceRefundStatus: r.InsuranceRefundStatus,
	}
	if r.StationID.Valid {
		v := uint64(r.StationID.Int64)
		o.StationID = &v
	}
	if r.StationName.Valid {
		v := r.StationName.String
		o.StationName = &v
	}
	if r.StartSource.Valid {
		v := r.StartSource.String
		o.StartSource = &v
	}
	if r.StartedAt.Valid {
		t := r.StartedAt.Time.UTC()
		o.StartedAt = &t
	}
	if r.EndedAt.Valid {
		t := r.EndedAt.Time.UTC()
		o.EndedAt = &t
	}
	if r.DurationSeconds.Valid {
		v := uint32(r.DurationSeconds.Int64)
		o.DurationSeconds = &v
	}
	if r.MeterKWh.Valid {
		v := r.MeterKWh.String
		o.MeterKWh = &v
	}
	if r.ElectricFeeCents.Valid {
		v := r.ElectricFeeCents.Int64
		o.ElectricFeeCents = &v
	}
	if r.ServiceFeeCents.Valid {
		v := r.ServiceFeeCents.Int64
		o.ServiceFeeCents = &v
	}
	if r.TotalFeeCents.Valid {
		v := r.TotalFeeCents.Int64
		o.TotalFeeCents = &v
	}
	if r.PaymentOrderID.Valid {
		v := uint64(r.PaymentOrderID.Int64)
		o.PaymentOrderID = &v
	}
	if r.PaymentOrderNo.Valid {
		v := r.PaymentOrderNo.String
		o.PaymentOrderNo = &v
	}
	if r.PaymentOrderStatus.Valid {
		v := r.PaymentOrderStatus.String
		o.PaymentOrderStatus = &v
	}
	if r.PaidCents.Valid {
		v := r.PaidCents.Int64
		o.PaidCents = &v
	}
	if r.RefundedCents.Valid {
		v := r.RefundedCents.Int64
		o.RefundedCents = &v
	}
	if r.FailureReason.Valid {
		v := r.FailureReason.String
		o.FailureReason = &v
	}
	return o
}

func applyAdminOrderFilters(q *db.Query, f AdminOrderFilters) *db.Query {
	if f.BusinessStatus != "" {
		q = q.WhereEq("c.business_status", f.BusinessStatus)
	}
	if f.PaymentStatus != "" {
		q = q.WhereEq("c.payment_status", f.PaymentStatus)
	}
	if f.OrderNo != "" {
		q = q.WhereEq("c.order_no", f.OrderNo)
	}
	if f.DeviceID != "" {
		q = q.WhereEq("c.device_id", f.DeviceID)
	}
	if f.StartSource != "" {
		q = q.WhereRaw(adminStartSource+" = ?", f.StartSource)
	}
	if f.StationID != nil {
		q = q.WhereEq("i.station_id", *f.StationID)
	}
	if f.StartedFrom != nil || f.StartedTo != nil {
		q = q.WhereGroup(func(q *db.Query) *db.Query {
			return q.WhereGroup(func(q *db.Query) *db.Query {
				return applyAdminOrderBounds(q.WhereNotNull("c.started_at"), "c.started_at", f.StartedFrom, f.StartedTo)
			}).OrWhereGroup(func(q *db.Query) *db.Query {
				return applyAdminOrderBounds(q.WhereNull("c.started_at"), "c.created_at", f.StartedFrom, f.StartedTo)
			})
		})
	}
	return q
}

func applyAdminOrderBounds(q *db.Query, col string, from, to *time.Time) *db.Query {
	if from != nil {
		q = q.WhereGe(col, dbtime.FormatMySQLParam(*from))
	}
	if to != nil {
		q = q.WhereLe(col, dbtime.FormatMySQLParam(*to))
	}
	return q
}

func adminOrderPaymentJoinOn(q *db.Query) *db.Query {
	return q.LeftJoinOn("payment_order as p", func(q *db.Query) *db.Query {
		return q.WhereColumn("p.id", "=", "c.payment_order_id").
			WhereColumn("p.user_id", "=", "c.user_id").
			WhereNull("p.deleted_at")
	})
}

func adminOrderIntentJoinOn(q *db.Query) *db.Query {
	return q.LeftJoinOn("charge_payment_intent as i", func(q *db.Query) *db.Query {
		return q.WhereColumn("i.charge_order_id", "=", "c.id").
			WhereColumn("i.user_id", "=", "c.user_id").
			WhereColumn("i.device_id", "=", "c.device_id")
	})
}

func adminOrderDetailQuery() *db.Query {
	return adminOrderIntentJoinOn(adminOrderPaymentJoinOn(db.Table("charge_order as c"))).
		LeftJoinOn("station as s", func(q *db.Query) *db.Query {
			return q.WhereColumn("s.id", "=", "i.station_id").WhereNull("s.deleted_at")
		}).
		Select("c.id as order_id", "c.order_no", "c.user_id", "c.device_id", "c.port_no", "i.station_id", "s.name as station_name",
			"c.created_at", "c.started_at", "c.ended_at", "c.charged_seconds as duration_seconds",
			"c.electric_cents as electric_fee_cents", "c.service_cents as service_fee_cents", "c.total_cents as total_fee_cents",
			"c.discount_cents", "c.insurance_fee_cents", "c.insurance_payout_cents",
			"c.payment_order_id", "p.order_no as payment_order_no", "p.paid_cents", "p.refunded_cents", "c.failure_reason").
		SelectRaw("CAST(c.business_status AS CHAR) AS business_status").
		SelectRaw("CAST(c.payment_status AS CHAR) AS payment_status").
		SelectRaw(adminStartSource + " AS start_source").
		SelectRaw("CAST(c.charged_kwh AS CHAR) AS meter_kwh").
		SelectRaw("CAST(p.status AS CHAR) AS payment_order_status").
		SelectRaw(`CASE WHEN EXISTS (SELECT 1 FROM refund_record r WHERE r.payment_order_id=p.id
			AND r.status IN ('pending','processing') AND r.deleted_at IS NULL) THEN 'processing'
		WHEN c.payment_status='refunded' THEN 'refunded'
		WHEN p.refunded_cents>0 OR c.payment_status='partial_refunded' THEN 'partial_refunded'
		ELSE 'none' END AS refund_status`).
		SelectRaw(`CASE WHEN EXISTS (SELECT 1 FROM refund_record r WHERE r.payment_order_id=p.id
			AND r.insurance_fee_cents > 0 AND r.status='success' AND r.deleted_at IS NULL) THEN 'refunded'
		WHEN EXISTS (SELECT 1 FROM refund_record r WHERE r.payment_order_id=p.id
			AND r.insurance_fee_cents > 0 AND r.status='pending' AND r.execution_policy='manual_review' AND r.deleted_at IS NULL) THEN 'pending_review'
		WHEN EXISTS (SELECT 1 FROM refund_record r WHERE r.payment_order_id=p.id
			AND r.insurance_fee_cents > 0 AND r.status IN ('pending','processing') AND r.deleted_at IS NULL) THEN 'processing'
		ELSE 'none' END AS insurance_refund_status`)
}

func adminOrderPageQuery(filters AdminOrderFilters, ds scope.DataScope) *db.Query {
	q := db.Table("charge_order as c").WhereNull("c.deleted_at")
	if filters.StartSource != "" {
		q = adminOrderPaymentJoinOn(q)
	}
	if filters.StationID != nil {
		q = adminOrderIntentJoinOn(q)
	}
	return orderscope.Apply(applyAdminOrderFilters(q, filters), ds, "c")
}

// ListAdminOrders 分页查询管理端充电订单并为进行中订单填充实时估算费用。
func ListAdminOrders(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, page paging.Page, filters AdminOrderFilters, ds scope.DataScope) ([]AdminOrder, int64, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, 0, err
	}
	filtered := adminOrderPageQuery(filters, ds)
	pageIDs := filtered.Select("c.id").OrderByDesc("c.created_at").OrderByDesc("c.id").
		Limit(int(page.Size)).Offset(int(page.Offset()))
	// OFFSET 只作用在符合条件的订单 ID 上，支付、站点、退款等详情投影仅对这一页读取。
	rows, err := adminOrderDetailQuery().
		JoinSub(pageIDs, "requested_page", "c.id", "=", "requested_page.id").
		OrderByDesc("c.created_at").OrderByDesc("c.id").
		Get[adminOrderRowEntity](ctx)
	if err != nil {
		return nil, 0, err
	}
	// 非空尾页以及空的第一页可以直接推导总数，满页与超出末页的请求仍保留精确计数。
	total := int64(page.Offset()) + int64(len(rows))
	if len(rows) == int(page.Size) || (len(rows) == 0 && page.Offset() != 0) {
		counted, countErr := filtered.Count(ctx)
		if countErr != nil {
			return nil, 0, countErr
		}
		total = int64(counted)
	}

	items := make([]AdminOrder, 0, len(rows))
	orderIDs := make([]uint64, 0, len(rows))
	for _, r := range rows {
		items = append(items, r.toAdminOrder())
		orderIDs = append(orderIDs, r.OrderID)
	}
	selected, err := loadSelectedPackagesCtx(ctx, orderIDs)
	if err != nil {
		return nil, 0, err
	}
	for i := range items {
		if sel, ok := selected[items[i].OrderID]; ok {
			fillSelectedNames(&items[i], &sel)
		}
	}
	fillAdminLive(ctx, sqlDB, gw, items)
	return items, total, nil
}

// GetAdminOrderDetail 查询单个管理端充电订单详情（含冻结套餐、刷卡摘要、计费单号及实时估费）。
func GetAdminOrderDetail(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, orderID uint64, refundApplicantID *uint64, ds scope.DataScope) (*AdminOrder, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	row, err := orderscope.Apply(adminOrderDetailQuery().WhereNull("c.deleted_at").WhereEq("c.id", orderID), ds, "c").
		First[adminOrderRowEntity](ctx)
	if err != nil {
		return nil, err
	}
	o := row.toAdminOrder()
	selectedMap, err := loadSelectedPackagesCtx(ctx, []uint64{orderID})
	if err != nil {
		return nil, err
	}
	if sel, ok := selectedMap[orderID]; ok {
		card, cErr := db.Table("card_charge").
			Select("paid_cents", "purchased_minutes", "max_minutes").
			WhereEq("charge_order_id", orderID).
			First[AdminOrderCardPurchase](ctx)
		if cErr != nil && !db.IsNotFound(cErr) {
			return nil, cErr
		}
		if cErr == nil {
			sel.Card = &card
		}
		fillSelectedNames(&o, &sel)
		o.SelectedPackage = &sel
	}
	if refundApplicantID != nil {
		s := strconv.FormatUint(*refundApplicantID, 10)
		o.RefundApplicantID = &s
	}
	calcNo, bErr := db.Table("charge_fee_receipt").
		WhereEq("charge_order_id", orderID).
		Value[sql.NullString](ctx, "calculation_no")
	if bErr != nil && !db.IsNotFound(bErr) {
		return nil, bErr
	}
	if bErr == nil && strings.TrimSpace(calcNo.String) != "" {
		o.Billing = &AdminOrderBilling{CalculationNo: strings.TrimSpace(calcNo.String)}
	}
	if o.PaymentOrderID != nil && o.DiscountCents > 0 {
		couponName, cErr := loadOrderCouponNameCtx(ctx, *o.PaymentOrderID)
		if cErr != nil {
			return nil, cErr
		}
		o.CouponName = couponName
	}
	invStatus, invErr := loadOrderActiveInvoiceStatusCtx(ctx, orderID)
	if invErr != nil {
		return nil, invErr
	}
	o.CanRefundPremium, o.InsuranceRefundBlockReason = evalAdminPremiumRefundEligibility(o, o.Billing != nil, invStatus)

	slice := []AdminOrder{o}
	fillAdminLive(ctx, sqlDB, gw, slice)
	return &slice[0], nil
}

func loadOrderActiveInvoiceStatusCtx(ctx context.Context, orderID uint64) (string, error) {
	st, err := db.Table("invoice_request").
		SelectRaw("CAST(review_status AS CHAR) AS review_status").
		WhereEq("biz_type", "charge").
		WhereEq("biz_id", orderID).
		WhereNe("review_status", "rejected").
		WhereNull("deleted_at").
		OrderByDesc("id").
		Value[string](ctx, "review_status")
	if db.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return st, nil
}

func evalAdminPremiumRefundEligibility(o AdminOrder, hasReceipt bool, activeInvoiceStatus string) (bool, string) {
	if o.InsuranceFeeCents <= 0 {
		return false, "not_insured"
	}
	if o.StartedAt == nil {
		return false, "not_started"
	}
	if o.BusinessStatus != "completed" {
		return false, "order_not_completed"
	}
	if !hasReceipt {
		return false, "order_unsettled"
	}
	if o.InsuranceRefundStatus == "refunded" {
		return false, "already_refunded"
	}
	if o.InsuranceRefundStatus == "pending_review" || o.InsuranceRefundStatus == "processing" {
		return false, "refund_in_progress"
	}
	if activeInvoiceStatus == "issued" {
		return false, "invoice_issued"
	}
	if activeInvoiceStatus != "" {
		return false, "invoice_pending"
	}
	return true, ""
}

func loadOrderCouponNameCtx(ctx context.Context, paymentOrderID uint64) (*string, error) {
	name, err := db.SelectOne[sql.NullString](
		ctx,
		`SELECT cp.name FROM coupon_redemption cr
		 JOIN coupon cp ON cp.id = cr.coupon_id
		 WHERE cr.biz_type = 'charge' AND cr.biz_id = ? LIMIT 1`,
		paymentOrderID,
	)
	if db.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !name.Valid {
		return nil, nil
	}
	trimmed := strings.TrimSpace(name.String)
	if trimmed == "" {
		return nil, nil
	}
	return &trimmed, nil
}

func fillAdminLive(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, orders []AdminOrder) {
	var indices []int
	var targets []TargetOrder
	for i := range orders {
		if orders[i].BusinessStatus == "charging" && orders[i].StartedAt != nil {
			indices = append(indices, i)
			targets = append(targets, TargetOrder{
				ID:        orders[i].OrderID,
				DeviceID:  orders[i].DeviceID,
				PortNo:    orders[i].PortNo,
				StartedAt: *orders[i].StartedAt,
			})
		}
	}
	if len(targets) == 0 {
		return
	}
	res := ReadLiveBatch(ctx, sqlDB, gw, targets)
	for i, idx := range indices {
		orders[idx].Live = res[i].View
		orders[idx].LiveUnavailable = res[i].Unavailable
	}
}

func loadSelectedPackagesCtx(ctx context.Context, ids []uint64) (map[uint64]AdminOrderSelectedPackage, error) {
	out := make(map[uint64]AdminOrderSelectedPackage)
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := db.Table("charge_order_pricing").
		Select("charge_order_id", "pricing_snapshot").
		WhereIn("charge_order_id", ids).
		Get[selectedPricingEntity](ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if sel, ok := decodeSelectedPackage(r.Snapshot); ok {
			out[r.ChargeOrderID] = sel
		}
	}
	return out, nil
}

func decodeSelectedPackage(raw []byte) (AdminOrderSelectedPackage, bool) {
	var snap struct {
		Rule struct {
			Version uint32 `json:"version"`
			Spec    struct {
				Mode   string          `json:"mode"`
				Scheme json.RawMessage `json:"scheme"`
			} `json:"spec"`
		} `json:"rule"`
		Offer *pricing.Offer `json:"offer"`
	}
	if err := json.Unmarshal(raw, &snap); err != nil || snap.Offer == nil || !snap.Offer.Valid() {
		return AdminOrderSelectedPackage{}, false
	}
	var schemeOut json.RawMessage
	if len(snap.Rule.Spec.Scheme) > 0 && string(snap.Rule.Spec.Scheme) != "null" {
		if view, ok := normalizeOrderSchemeView(snap.Rule.Spec.Scheme); ok {
			schemeOut = view
		} else {
			return AdminOrderSelectedPackage{}, false
		}
	}
	return AdminOrderSelectedPackage{
		Offer:       *snap.Offer,
		Scheme:      schemeOut,
		BillingMode: snap.Rule.Spec.Mode,
		RuleVersion: snap.Rule.Version,
	}, true
}

func normalizeOrderSchemeView(raw json.RawMessage) (json.RawMessage, bool) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, false
	}
	noPackages := m["packages"] == nil
	if noPackages {
		m["packages"] = []any{}
	}
	noPeriods := false
	if amount, ok := m["amount"].(map[string]any); ok {
		if amount["periods"] == nil {
			noPeriods = true
			amount["periods"] = []any{}
		}
		if periods, ok := amount["periods"].([]any); ok {
			for _, p := range periods {
				if pm, ok := p.(map[string]any); ok && pm["tiers"] == nil {
					delete(pm, "tiers")
				}
			}
		}
	}
	patched, err := json.Marshal(m)
	if err != nil {
		return nil, false
	}
	var scheme pricing.Scheme
	if err := json.Unmarshal(patched, &scheme); err != nil {
		return nil, false
	}
	dispBytes, err := json.Marshal(scheme)
	if err != nil {
		return nil, false
	}
	var dispMap map[string]any
	if err := json.Unmarshal(dispBytes, &dispMap); err != nil {
		return nil, false
	}
	if noPackages {
		dispMap["packages"] = nil
	}
	if noPeriods {
		if am, ok := dispMap["amount"].(map[string]any); ok {
			am["periods"] = nil
		}
	}
	finalRaw, err := json.Marshal(dispMap)
	if err != nil {
		return nil, false
	}
	return json.RawMessage(finalRaw), true
}

func fillSelectedNames(o *AdminOrder, sel *AdminOrderSelectedPackage) {
	if sel == nil {
		return
	}
	if len(sel.Scheme) > 0 {
		var s struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(sel.Scheme, &s) == nil {
			if name := strings.TrimSpace(s.Name); name != "" {
				o.SelectedSchemeName = &name
			}
		}
	}
	if name := strings.TrimSpace(sel.Offer.Name); name != "" {
		o.SelectedPackageName = &name
	}
}

// GetAdminOrderTimeline 查询订单事件时间线；订单不存在返回 sql.ErrNoRows。
func GetAdminOrderTimeline(ctx context.Context, sqlDB *sql.DB, orderID uint64, ds scope.DataScope) ([]AdminOrderEvent, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	if err := orderscope.RequireCtx(ctx, orderID, ds); err != nil {
		return nil, err
	}
	items, err := db.Table("charge_event_log").
		Select("event_id", "occurred_at", "event", "actor", "detail").
		WhereEq("charge_order_id", orderID).
		OrderBy("occurred_at").
		OrderBy("id").
		Get[AdminOrderEvent](ctx)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return make([]AdminOrderEvent, 0), nil
	}
	for i := range items {
		items[i].At = items[i].At.UTC()
	}
	return items, nil
}

// GetAdminOrderProcess 从 Gateway 读取管理端完整计量采样过程。
func GetAdminOrderProcess(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, orderID uint64, afterID uint64, limit uint16, ds scope.DataScope) (*AdminProcessReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	ord, err := orderscope.Apply(db.Table("charge_order as c"), ds, "c").
		Select("c.order_no", "c.device_id", "c.port_no").
		WhereEq("c.id", orderID).
		WhereNull("c.deleted_at").
		First[adminProcessOrderEntity](ctx)
	if err != nil {
		return nil, err
	}
	if gw == nil {
		return nil, errors.New("gateway 未配置")
	}
	if len(ord.OrderNo) < 1 || len(ord.OrderNo) > 64 || strings.TrimSpace(ord.OrderNo) != ord.OrderNo ||
		len(ord.DeviceID) < 1 || len(ord.DeviceID) > 64 || strings.TrimSpace(ord.DeviceID) != ord.DeviceID || ord.PortNo == 0 {
		return nil, errors.New("订单过程身份无效")
	}

	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	q := url.Values{}
	q.Set("charge_order_id", strconv.FormatUint(orderID, 10))
	q.Set("device_id", ord.DeviceID)
	q.Set("port_no", strconv.FormatUint(uint64(ord.PortNo), 10))
	q.Set("after_id", strconv.FormatUint(afterID, 10))
	q.Set("limit", strconv.FormatUint(uint64(limit), 10))

	req, err := gw.BuildRequest(
		reqCtx, http.MethodGet,
		[]string{"api", "v1", "internal", "charge-orders", ord.OrderNo, "process"},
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

	reply, err := serviceclient.BoundedJSON[AdminProcessReply](resp, http.StatusOK, 4<<20)
	if err != nil {
		return nil, err
	}
	if len(reply.Items) > int(limit) {
		return nil, errors.New("过程采样超过页长")
	}
	zero := pricing.GoZeroTime()
	last := afterID
	for i := range reply.Items {
		reply.Items[i].TS = reply.Items[i].TS.UTC()
		if reply.Items[i].ID <= last || reply.Items[i].TS.Equal(zero) {
			return nil, errors.New("过程采样顺序或时间无效")
		}
		last = reply.Items[i].ID
	}
	if reply.NextAfterID != nil && (len(reply.Items) == 0 || *reply.NextAfterID != last) {
		return nil, errors.New("过程采样游标无效")
	}
	if reply.Items == nil {
		reply.Items = make([]AdminProcessPoint, 0)
	}
	return &reply, nil
}

// GetDashboardMetrics 按北京时间日界归集运营看板核心指标与近 7 日成交趋势。
func GetDashboardMetrics(ctx context.Context, sqlDB *sql.DB, nowUTC time.Time, ds scope.DataScope) (*DashboardMetrics, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	beijing := time.FixedZone("Asia/Shanghai", 8*3600)
	local := nowUTC.UTC().In(beijing)
	localMidnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, beijing)
	startUTC := localMidnight.UTC()
	endUTC := startUTC.Add(24 * time.Hour)
	firstUTC := startUTC.Add(-6 * 24 * time.Hour)

	startStr := dbtime.FormatMySQLParam(startUTC)
	endStr := dbtime.FormatMySQLParam(endUTC)
	firstStr := dbtime.FormatMySQLParam(firstUTC)

	// 站点与厂商范围由订单与设备各自的归属规则判定。范围账号的用户指标仅统计有可见订单的用户。
	orderSQL, orderArgs := orderscope.Predicate(ds, "o")
	deviceSQL, deviceArgs := ds.RestrictDevices("d")
	stationSQL, stationArgs := ds.RestrictStations("s.id")
	visibleUsers := ""
	visibleAlerts := ""
	if !ds.Unrestricted {
		visibleUsers = " AND EXISTS (SELECT 1 FROM visible_orders o WHERE o.user_id=u.id)"
		visibleAlerts = " AND EXISTS (SELECT 1 FROM visible_devices d WHERE d.device_id=a.device_id)"
		if len(ds.VendorIDs()) != 0 {
			stationSQL += " AND EXISTS (SELECT 1 FROM visible_devices d WHERE d.station_id=s.id)"
		}
	}
	headSQL := `WITH visible_orders AS (SELECT o.id,o.user_id,o.business_status,o.created_at,o.started_at
		FROM charge_order o WHERE o.deleted_at IS NULL` + orderSQL + `),
		visible_devices AS (SELECT d.device_id,d.station_id FROM device_meta d WHERE d.deleted_at IS NULL` + deviceSQL + `)
		SELECT
		 (SELECT COUNT(*) FROM visible_orders WHERE business_status='charging') AS charging_orders,
		 (SELECT COUNT(*) FROM visible_orders WHERE created_at>=? AND created_at<?) AS today_orders,
		 (SELECT COUNT(DISTINCT user_id) FROM visible_orders WHERE created_at>=? AND created_at<?) AS today_order_users,
		 (SELECT COUNT(DISTINCT user_id) FROM visible_orders WHERE started_at>=? AND started_at<?) AS today_charging_users,
		 (SELECT COUNT(*) FROM user u WHERE u.deleted_at IS NULL` + visibleUsers + `) AS total_users,
		 (SELECT COUNT(*) FROM user u WHERE u.deleted_at IS NULL AND u.created_at>=? AND u.created_at<?` + visibleUsers + `) AS new_users,
		 (SELECT COUNT(*) FROM station s WHERE s.deleted_at IS NULL` + stationSQL + `) AS station_count,
		 (SELECT COUNT(*) FROM visible_devices) AS device_count,
		 (SELECT COUNT(*) FROM alert_event a WHERE a.status IN ('active','acknowledged')` + visibleAlerts + `) AS active_alerts`
	headArgs := append(append(slices.Clone(orderArgs), deviceArgs...), startStr, endStr, startStr, endStr, startStr, endStr, startStr, endStr)
	head, err := db.SelectOne[dashboardHeadEntity](ctx, headSQL, append(headArgs, stationArgs...)...)
	if err != nil {
		return nil, err
	}

	trendRows, err := db.Select[dashboardTrendEntity](
		ctx,
		`SELECT DATE_FORMAT(DATE_ADD(ended_at, INTERVAL 8 HOUR), '%Y-%m-%d') AS day,
		 COUNT(*) AS orders, CAST(SUM(total_cents) AS CHAR) AS cents_str FROM charge_order o
		 WHERE o.deleted_at IS NULL AND o.ended_at>=? AND o.ended_at<? AND o.total_cents IS NOT NULL`+orderSQL+` GROUP BY day`,
		append([]any{firstStr, endStr}, orderArgs...)...,
	)
	if err != nil {
		return nil, err
	}

	type dayAggEntity struct {
		orders int64
		cents  int64
	}
	saved := make(map[string]dayAggEntity, 7)
	for _, tr := range trendRows {
		cents, pErr := strconv.ParseInt(tr.CentsStr, 10, 64)
		if pErr != nil {
			return nil, pErr
		}
		saved[tr.Day] = dayAggEntity{orders: tr.Orders, cents: cents}
	}

	trend := make([]DashboardDay, 0, 7)
	for offset := 6; offset >= 0; offset-- {
		d := localMidnight.AddDate(0, 0, -offset).Format("2006-01-02")
		agg := saved[d]
		trend = append(trend, DashboardDay{
			Day:             d,
			CompletedOrders: agg.orders,
			SettledCents:    agg.cents,
		})
	}
	todayItem := trend[len(trend)-1]
	insRow, err := db.SelectOne[dashboardInsuranceEntity](
		ctx,
		`WITH effective_insured AS (
			SELECT o.id, o.payment_order_id, o.insurance_fee_cents
			FROM charge_order o
			WHERE o.deleted_at IS NULL AND o.started_at IS NOT NULL AND o.insurance_fee_cents > 0`+orderSQL+`
		),
		ins_refunded AS (
			SELECT r.payment_order_id, r.biz_id, COALESCE(SUM(r.insurance_fee_cents), 0) AS refunded_cents
			FROM refund_record r
			JOIN effective_insured e ON e.payment_order_id = r.payment_order_id AND e.id = r.biz_id
			WHERE r.biz_type = 'charge' AND r.status = 'success' AND r.insurance_fee_cents > 0 AND r.deleted_at IS NULL
			GROUP BY r.payment_order_id, r.biz_id
		)
		SELECT
			CAST(COALESCE(SUM(CASE WHEN COALESCE(ir.refunded_cents, 0) > 0 THEN 0 ELSE 1 END), 0) AS SIGNED) AS insured_orders_count,
			CAST(COALESCE(SUM(GREATEST(CAST(e.insurance_fee_cents AS SIGNED) - COALESCE(ir.refunded_cents, 0), 0)), 0) AS CHAR) AS premium_income_str
		FROM effective_insured e
		LEFT JOIN ins_refunded ir ON ir.payment_order_id = e.payment_order_id AND ir.biz_id = e.id`,
		orderArgs...,
	)
	if err != nil {
		return nil, err
	}
	insIncome, pErr := strconv.ParseInt(insRow.PremiumIncomeStr, 10, 64)
	if pErr != nil {
		return nil, pErr
	}
	return &DashboardMetrics{
		ChargingOrders:       head.ChargingOrders,
		TodayOrders:          head.TodayOrders,
		TotalUsers:           head.TotalUsers,
		NewUsers:             head.NewUsers,
		TodayChargingUsers:   head.TodayChargingUsers,
		StationCount:         head.StationCount,
		DeviceCount:          head.DeviceCount,
		TodayOrderUsers:      head.TodayOrderUsers,
		TodayCompletedOrders: todayItem.CompletedOrders,
		TodaySettledCents:    todayItem.SettledCents,
		ActiveAlerts:         head.ActiveAlerts,
		Insurance: DashboardInsurance{
			InsuredOrdersCount: insRow.InsuredOrdersCount,
			PremiumIncomeCents: insIncome,
		},
		DailyTrend: trend,
		UpdatedAt:  nowUTC.UTC(),
	}, nil
}
