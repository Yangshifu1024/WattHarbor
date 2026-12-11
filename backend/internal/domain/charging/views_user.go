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

	"go.laravel.com/db"

	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

// userOrderSummaryCols 查询 C 端订单公共摘要列：
// - business_status：设备履约状态（pending_start/charging/completed/failed/cancelled），不受退款影响；
// - payment_status：已确认到账或退款的资金终态；
// - refund_status：根据在途 refund_record 与 payment_status 实时派生，不在 charge_order 冗余落库。
const userOrderRefundStatusSQL = `CASE WHEN c.payment_order_id IS NOT NULL AND EXISTS (
		SELECT 1 FROM refund_record r WHERE r.payment_order_id = c.payment_order_id
		AND r.status IN ('pending','processing') AND r.deleted_at IS NULL
	) THEN 'processing'
	WHEN c.payment_status = 'refunded' THEN 'refunded'
	WHEN c.payment_status = 'partial_refunded' THEN 'partial_refunded'
	ELSE 'none' END AS refund_status`

const userOrderInsuranceRefundStatusSQL = `CASE WHEN c.payment_order_id IS NOT NULL AND EXISTS (
		SELECT 1 FROM refund_record r WHERE r.payment_order_id = c.payment_order_id
		AND r.insurance_fee_cents > 0 AND r.status = 'success' AND r.deleted_at IS NULL
	) THEN 'refunded'
	WHEN c.payment_order_id IS NOT NULL AND EXISTS (
		SELECT 1 FROM refund_record r WHERE r.payment_order_id = c.payment_order_id
		AND r.insurance_fee_cents > 0 AND r.status IN ('pending','processing') AND r.deleted_at IS NULL
	) THEN 'processing'
	ELSE 'none' END AS insurance_refund_status`

func userOrderSummaryQuery() *db.Query {
	return db.Table("charge_order as c").
		Select("c.order_no", "c.device_id", "c.port_no", "c.started_at", "c.ended_at",
			"c.insurance_fee_cents", "c.insurance_payout_cents").
		SelectRaw("CAST(c.business_status AS CHAR) AS business_status").
		SelectRaw("CAST(c.payment_status AS CHAR) AS payment_status").
		SelectRaw(userOrderRefundStatusSQL).
		SelectRaw(userOrderInsuranceRefundStatusSQL).
		WhereNull("c.deleted_at")
}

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
	OrderNo               string     `json:"order_no"`
	BusinessStatus        string     `json:"business_status"`
	PaymentStatus         string     `json:"payment_status"`
	RefundStatus          string     `json:"refund_status"`
	InsuranceFeeCents     int64      `json:"insurance_fee_cents"`
	InsurancePayoutCents  int64      `json:"insurance_payout_cents"`
	InsuranceRefundStatus string     `json:"insurance_refund_status"`
	DeviceID              string     `json:"device_id"`
	PortNo                uint8      `json:"port_no"`
	StartedAt             *time.Time `json:"started_at"`
	EndedAt               *time.Time `json:"ended_at"`
}

type userOrderSummaryEntity struct {
	OrderNo               string       `db:"order_no"`
	DeviceID              string       `db:"device_id"`
	PortNo                uint8        `db:"port_no"`
	BusinessStatus        string       `db:"business_status"`
	PaymentStatus         string       `db:"payment_status"`
	RefundStatus          string       `db:"refund_status"`
	InsuranceFeeCents     int64        `db:"insurance_fee_cents"`
	InsurancePayoutCents  int64        `db:"insurance_payout_cents"`
	InsuranceRefundStatus string       `db:"insurance_refund_status"`
	StartedAt             sql.NullTime `db:"started_at"`
	EndedAt               sql.NullTime `db:"ended_at"`
}

func (r userOrderSummaryEntity) toSummary() UserOrderSummary {
	s := UserOrderSummary{
		OrderNo:               r.OrderNo,
		BusinessStatus:        r.BusinessStatus,
		PaymentStatus:         r.PaymentStatus,
		RefundStatus:          r.RefundStatus,
		InsuranceFeeCents:     r.InsuranceFeeCents,
		InsurancePayoutCents:  r.InsurancePayoutCents,
		InsuranceRefundStatus: r.InsuranceRefundStatus,
		DeviceID:              r.DeviceID,
		PortNo:                r.PortNo,
	}
	if r.StartedAt.Valid {
		t := r.StartedAt.Time.UTC()
		s.StartedAt = &t
	}
	if r.EndedAt.Valid {
		t := r.EndedAt.Time.UTC()
		s.EndedAt = &t
	}
	return s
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

type userHistoryRowEntity struct {
	OrderNo               string         `db:"order_no"`
	DeviceID              string         `db:"device_id"`
	PortNo                uint8          `db:"port_no"`
	BusinessStatus        string         `db:"business_status"`
	PaymentStatus         string         `db:"payment_status"`
	RefundStatus          string         `db:"refund_status"`
	InsuranceFeeCents     int64          `db:"insurance_fee_cents"`
	InsurancePayoutCents  int64          `db:"insurance_payout_cents"`
	InsuranceRefundStatus string         `db:"insurance_refund_status"`
	StartedAt             sql.NullTime   `db:"started_at"`
	EndedAt               sql.NullTime   `db:"ended_at"`
	OrderID               uint64         `db:"id"`
	ChargedKWh            sql.NullString `db:"charged_kwh"`
	ChargedSeconds        sql.NullInt64  `db:"charged_seconds"`
	DiscountCents         int64          `db:"discount_cents"`
}

type ownedUserOrderRowEntity struct {
	OrderNo               string         `db:"order_no"`
	DeviceID              string         `db:"device_id"`
	PortNo                uint8          `db:"port_no"`
	BusinessStatus        string         `db:"business_status"`
	PaymentStatus         string         `db:"payment_status"`
	RefundStatus          string         `db:"refund_status"`
	InsuranceFeeCents     int64          `db:"insurance_fee_cents"`
	InsurancePayoutCents  int64          `db:"insurance_payout_cents"`
	InsuranceRefundStatus string         `db:"insurance_refund_status"`
	StartedAt             sql.NullTime   `db:"started_at"`
	EndedAt               sql.NullTime   `db:"ended_at"`
	OrderID               uint64         `db:"id"`
	ChargedKWh            sql.NullString `db:"charged_kwh"`
	ChargedSeconds        sql.NullInt64  `db:"charged_seconds"`
	DiscountCents         int64          `db:"discount_cents"`
	PaymentOrderID        sql.NullInt64  `db:"payment_order_id"`
}

type userFeeReceipt struct {
	ElectricCents  *int64 `json:"electric_cents"`
	ServiceCents   *int64 `json:"service_cents"`
	TotalCents     *int64 `json:"total_cents"`
	shortfallCents int64
}

type userFeeReceiptRowEntity struct {
	ChargeOrderID  uint64 `db:"charge_order_id"`
	ResultJSON     []byte `db:"result_json"`
	ShortfallCents int64  `db:"shortfall_cents"`
}

type userOrderBaseMetaEntity struct {
	Snapshot      sql.NullString `db:"pricing_snapshot"`
	BillingStatus sql.NullString `db:"billing_status"`
	CutoffAt      sql.NullTime   `db:"cutoff_at"`
	CutoffReason  sql.NullString `db:"reason"`
}

// UserCutoffReply 描述订单详细视图内的计费截止点信息。
type UserCutoffReply struct {
	CutoffAt *time.Time `json:"cutoff_at"`
	Reason   string     `json:"reason"`
}

// UserCardOperationReply 描述用户订单关联在线卡操作明细。
type UserCardOperationReply struct {
	OperationID   string `db:"operation_id" json:"operation_id"`
	DeviceID      string `db:"device_id" json:"device_id"`
	EventID       string `db:"event_id" json:"event_id"`
	ChargeOrderID uint64 `db:"charge_order_id" json:"charge_order_id"`
	CardID        uint64 `db:"card_id" json:"card_id"`
	Kind          string `db:"kind" json:"kind"`
	PriceCents    int64  `db:"price_cents" json:"price_cents"`
	Minutes       uint16 `db:"minutes" json:"minutes"`
	Status        string `db:"status" json:"status"`
}

// UserPaymentReply 描述订单详情关联的支付单摘要。
type UserPaymentReply struct {
	OrderNo       string `db:"order_no" json:"order_no"`
	TotalCents    int64  `db:"total_cents" json:"total_cents"`
	PaidCents     int64  `db:"paid_cents" json:"paid_cents"`
	RefundedCents int64  `db:"refunded_cents" json:"refunded_cents"`
	Status        string `db:"status" json:"status"`
}

// UserRefundReply 描述订单关联的退款记录条目。
type UserRefundReply struct {
	RefundNo          string    `json:"refund_no"`
	RefundCents       int64     `json:"refund_cents"`
	InsuranceFeeCents int64     `json:"insurance_fee_cents"`
	Status            string    `json:"status"`
	Reason            *string   `json:"reason"`
	CreatedAt         time.Time `json:"created_at"`
}

type userOrderRefundRowEntity struct {
	RefundNo          string         `db:"refund_no"`
	RefundCents       int64          `db:"refund_cents"`
	InsuranceFeeCents int64          `db:"insurance_fee_cents"`
	Status            string         `db:"status"`
	Reason            sql.NullString `db:"reason"`
	CreatedAt         time.Time      `db:"created_at"`
}

// UserFeedbackReply 描述订单详情内嵌的当前用户评价及官方回复摘要。
type UserFeedbackReply struct {
	ID           string     `json:"id"`
	Rating       *uint8     `json:"rating"`
	Category     string     `json:"category"`
	Content      *string    `json:"content"`
	Status       string     `json:"status"`
	ReplyContent *string    `json:"reply_content"`
	RepliedAt    *time.Time `json:"replied_at"`
	CreatedAt    time.Time  `json:"created_at"`
}

// UserOrderDetailReply 描述用户充电订单详情及轮询快照基础结构。
type UserOrderDetailReply struct {
	OrderID uint64 `json:"-"`
	UserOrderSummary
	ChargedKWh               any                      `json:"charged_kwh"`
	ChargedSeconds           *uint32                  `json:"charged_seconds"`
	DiscountCents            int64                    `json:"discount_cents"`
	CouponName               *string                  `json:"coupon_name,omitempty"`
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
	FeedbackSubmitted        bool                     `json:"feedback_submitted"`
	Feedback                 *UserFeedbackReply       `json:"feedback,omitempty"`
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
func GetUserOngoing(ctx context.Context, sqlDB *sql.DB, userID uint64) (*UserOrderSummary, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	row, err := userOrderSummaryQuery().
		WhereIn("c.business_status", []string{"pending_start", "charging"}).
		WhereEq("c.user_id", userID).
		OrderByDesc("c.id").
		First[userOrderSummaryEntity](ctx)
	if db.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sum := row.toSummary()
	return &sum, nil
}

// ListUserHistory 分页查询用户充电订单历史并回填计费回执金额。
func ListUserHistory(ctx context.Context, sqlDB *sql.DB, userID uint64, page paging.Page, bizStatus, payStatus string) ([]UserHistoryReply, int64, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, 0, err
	}
	q := userOrderSummaryQuery().WhereEq("c.user_id", userID).
		When(bizStatus != "", func(q *db.Query) *db.Query { return q.WhereEq("c.business_status", bizStatus) }).
		When(payStatus != "", func(q *db.Query) *db.Query { return q.WhereEq("c.payment_status", payStatus) })
	totalInt, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	total := int64(totalInt)

	rows, err := q.Select("c.id", "c.charged_seconds", "c.discount_cents").
		SelectRaw("CAST(c.charged_kwh AS CHAR) AS charged_kwh").
		OrderByDesc("c.id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[userHistoryRowEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]UserHistoryReply, 0, len(rows))
	orderIDs := make([]uint64, 0, len(rows))
	for _, r := range rows {
		item := UserHistoryReply{
			OrderID: r.OrderID,
			UserOrderSummary: (userOrderSummaryEntity{
				OrderNo:               r.OrderNo,
				DeviceID:              r.DeviceID,
				PortNo:                r.PortNo,
				BusinessStatus:        r.BusinessStatus,
				PaymentStatus:         r.PaymentStatus,
				RefundStatus:          r.RefundStatus,
				InsuranceFeeCents:     r.InsuranceFeeCents,
				InsurancePayoutCents:  r.InsurancePayoutCents,
				InsuranceRefundStatus: r.InsuranceRefundStatus,
				StartedAt:             r.StartedAt,
				EndedAt:               r.EndedAt,
			}).toSummary(),
			DiscountCents: r.DiscountCents,
		}
		if r.ChargedKWh.Valid {
			v := r.ChargedKWh.String
			item.ChargedKWh = &v
		}
		if r.ChargedSeconds.Valid {
			v := uint32(r.ChargedSeconds.Int64)
			item.ChargedSeconds = &v
		}
		items = append(items, item)
		orderIDs = append(orderIDs, r.OrderID)
	}
	if len(orderIDs) > 0 {
		fees, err := loadUserFeeReceiptsCtx(ctx, orderIDs)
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

func loadUserFeeReceiptsCtx(ctx context.Context, ids []uint64) (map[uint64]userFeeReceipt, error) {
	rows, err := db.Table("charge_fee_receipt").
		Select("charge_order_id", "result_json", "shortfall_cents").
		WhereIn("charge_order_id", ids).
		Get[userFeeReceiptRowEntity](ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[uint64]userFeeReceipt, len(ids))
	for _, r := range rows {
		var fee userFeeReceipt
		if len(r.ResultJSON) > 0 && string(r.ResultJSON) != "null" {
			if err := json.Unmarshal(r.ResultJSON, &fee); err != nil {
				continue
			}
		}
		fee.shortfallCents = r.ShortfallCents
		out[r.ChargeOrderID] = fee
	}
	return out, nil
}

type ownedUserOrder struct {
	id             uint64
	summary        UserOrderSummary
	chargedKWh     *string
	chargedSeconds *uint32
	discountCents  int64
	paymentID      *uint64
}

func loadOwnedUserOrderCtx(ctx context.Context, userID uint64, rawOrderNo string) (*ownedUserOrder, error) {
	no := strings.TrimSpace(rawOrderNo)
	if len(no) < 1 || len(no) > 64 {
		return nil, ErrUserOrderInvalid
	}
	row, err := userOrderSummaryQuery().
		Select("c.id", "c.charged_seconds", "c.discount_cents", "c.payment_order_id").
		SelectRaw("CAST(c.charged_kwh AS CHAR) AS charged_kwh").
		WhereEq("c.user_id", userID).
		WhereEq("c.order_no", no).
		First[ownedUserOrderRowEntity](ctx)
	if db.IsNotFound(err) {
		return nil, ErrUserOrderNotFound
	}
	if err != nil {
		return nil, err
	}
	o := &ownedUserOrder{
		id: row.OrderID,
		summary: (userOrderSummaryEntity{
			OrderNo:               row.OrderNo,
			DeviceID:              row.DeviceID,
			PortNo:                row.PortNo,
			BusinessStatus:        row.BusinessStatus,
			PaymentStatus:         row.PaymentStatus,
			RefundStatus:          row.RefundStatus,
			InsuranceFeeCents:     row.InsuranceFeeCents,
			InsurancePayoutCents:  row.InsurancePayoutCents,
			InsuranceRefundStatus: row.InsuranceRefundStatus,
			StartedAt:             row.StartedAt,
			EndedAt:               row.EndedAt,
		}).toSummary(),
		discountCents: row.DiscountCents,
	}
	if row.ChargedKWh.Valid {
		v := row.ChargedKWh.String
		o.chargedKWh = &v
	}
	if row.ChargedSeconds.Valid {
		v := uint32(row.ChargedSeconds.Int64)
		o.chargedSeconds = &v
	}
	if row.PaymentOrderID.Valid && row.PaymentOrderID.Int64 > 0 {
		v := uint64(row.PaymentOrderID.Int64)
		o.paymentID = &v
	}
	return o, nil
}

func buildUserBaseViewCtx(ctx context.Context, o *ownedUserOrder) (*UserOrderDetailReply, error) {
	fees, err := loadUserFeeReceiptsCtx(ctx, []uint64{o.id})
	if err != nil {
		return nil, err
	}
	meta, err := db.SelectOne[userOrderBaseMetaEntity](
		ctx,
		`SELECT p.pricing_snapshot, CAST(j.status AS CHAR) AS billing_status, c.cutoff_at, c.reason
		 FROM (SELECT CAST(? AS UNSIGNED) AS id) order_id
		 LEFT JOIN charge_order_pricing p ON p.charge_order_id = order_id.id
		 LEFT JOIN charge_billing_job j ON j.charge_order_id = order_id.id
		 LEFT JOIN charge_billing_cutoff c ON c.charge_order_id = order_id.id`,
		o.id,
	)
	if err != nil {
		return nil, err
	}
	var pres pricing.Presentation
	if meta.Snapshot.Valid {
		pres = pricing.PresentationFromSnapshot(json.RawMessage(meta.Snapshot.String))
	}
	cutoff := UserCutoffReply{}
	if meta.CutoffAt.Valid {
		t := meta.CutoffAt.Time.UTC()
		cutoff.CutoffAt = &t
	}
	if meta.CutoffReason.Valid {
		cutoff.Reason = meta.CutoffReason.String
	}

	ops, err := db.Table("card_operation").
		Select("operation_id", "device_id", "event_id", "charge_order_id", "card_id", "price_cents", "minutes").
		SelectRaw("CAST(kind AS CHAR) AS kind, CAST(status AS CHAR) AS status").
		WhereEq("charge_order_id", o.id).
		OrderBy("created_at").
		Get[UserCardOperationReply](ctx)
	if err != nil {
		return nil, err
	}
	if ops == nil {
		ops = make([]UserCardOperationReply, 0)
	}

	var kwhAny any
	if o.chargedKWh != nil {
		kwhAny = *o.chargedKWh
	}
	view := &UserOrderDetailReply{
		OrderID:                  o.id,
		UserOrderSummary:         o.summary,
		ChargedKWh:               kwhAny,
		ChargedSeconds:           o.chargedSeconds,
		DiscountCents:            o.discountCents,
		Display:                  pres.Display,
		Offer:                    pres.Offer,
		Tariff:                   pres.Tariff,
		TariffLines:              pres.TariffLines,
		RuleDescription:          pres.RuleDescription,
		BillingStatus:            meta.BillingStatus.String,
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
func GetUserOrderDetail(ctx context.Context, sqlDB *sql.DB, userID uint64, orderNo string) (*UserOrderDetailReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	o, err := loadOwnedUserOrderCtx(ctx, userID, orderNo)
	if err != nil {
		return nil, err
	}
	view, err := buildUserBaseViewCtx(ctx, o)
	if err != nil {
		return nil, err
	}
	if o.paymentID != nil {
		p, err := db.Table("payment_order").
			Select("order_no", "total_cents", "paid_cents", "refunded_cents").
			SelectRaw("CAST(status AS CHAR) AS status").
			WhereEq("id", *o.paymentID).
			WhereEq("user_id", userID).
			WhereNull("deleted_at").
			First[UserPaymentReply](ctx)
		if err != nil && !db.IsNotFound(err) {
			return nil, err
		}
		if err == nil {
			view.Payment = &p
		}
		if o.discountCents > 0 {
			couponName, cErr := loadOrderCouponNameCtx(ctx, *o.paymentID)
			if cErr != nil {
				return nil, cErr
			}
			view.CouponName = couponName
		}
	}
	refRows, err := db.Table("refund_record").
		Select("refund_no", "refund_cents", "insurance_fee_cents").
		SelectRaw("CAST(status AS CHAR) AS status").
		Select("reason", "created_at").
		WhereEq("biz_type", "charge").
		WhereEq("biz_id", o.id).
		WhereEq("user_id", userID).
		WhereNull("deleted_at").
		OrderByDesc("id").
		Get[userOrderRefundRowEntity](ctx)
	if err != nil {
		return nil, err
	}
	refunds := make([]UserRefundReply, 0, len(refRows))
	for _, r := range refRows {
		item := UserRefundReply{
			RefundNo:          r.RefundNo,
			RefundCents:       r.RefundCents,
			InsuranceFeeCents: r.InsuranceFeeCents,
			Status:            r.Status,
			CreatedAt:         r.CreatedAt.UTC(),
		}
		if r.Reason.Valid {
			v := r.Reason.String
			item.Reason = &v
		}
		refunds = append(refunds, item)
	}
	view.Refunds = &refunds
	return view, nil
}

// GetUserOrderSnapshot 查询用户订单轮询快照（含实时遥测观测及估费）。
func GetUserOrderSnapshot(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, userID uint64, orderNo string) (*UserOrderSnapshotReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	o, err := loadOwnedUserOrderCtx(ctx, userID, orderNo)
	if err != nil {
		return nil, err
	}
	view, err := buildUserBaseViewCtx(ctx, o)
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
		liveRes := ReadLive(ctx, sqlDB, gw, o.id, o.summary.DeviceID, o.summary.PortNo, start)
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
func GetUserLiveCurve(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, userID uint64, orderNo, window string) (*UserLiveCurveReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	o, err := loadOwnedUserOrderCtx(ctx, userID, orderNo)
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
func GetUserHistoricalCurve(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, userID uint64, orderNo, granularity string) (*UserHistoricalCurveReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	o, err := loadOwnedUserOrderCtx(ctx, userID, orderNo)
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
