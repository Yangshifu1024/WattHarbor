package payment

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/charging/orderscope"
	"wattharbor/internal/domain/identity/scope"

	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

const paymentStatusExpr = `CASE WHEN p.paid_cents > 0 AND p.refunded_cents >= p.paid_cents THEN 'refunded'
 WHEN p.refunded_cents > 0 THEN 'partial_refunded'
 WHEN p.paid_cents > 0 OR p.status IN ('paid', 'partial_refunded', 'refunded') THEN 'paid'
 ELSE 'pending' END`

func paymentLinkedOrder(column string) *db.Query {
	return db.Table("charge_order as c").
		Select(column).
		WhereRaw("p.biz_type = 'charge'").
		WhereColumn("c.payment_order_id", "=", "p.id").
		WhereColumn("c.user_id", "=", "p.user_id").
		WhereNull("c.deleted_at").
		OrderByDesc("c.created_at").
		OrderByDesc("c.id").
		Limit(1)
}

func paymentViewQuery(f ViewFilter) *db.Query {
	q := db.Table("payment_order as p").
		Select("p.id", "p.order_no", "p.user_id", "p.total_cents", "p.paid_cents", "p.refunded_cents", "p.paid_at", "p.created_at").
		SelectRaw("CAST(p.biz_type AS CHAR) AS biz_type").
		SelectRaw("CAST(p.pay_method AS CHAR) AS pay_method").
		SelectRaw("CAST(p.status AS CHAR) AS status").
		SelectRaw(paymentStatusExpr+" AS payment_status").
		SelectSub(paymentLinkedOrder("c.id"), "charge_order_id").
		SelectSub(paymentLinkedOrder("c.order_no"), "charge_order_no").
		WhereNull("p.deleted_at")
	q = orderscope.ApplyRelated(q, f.DataScope, "p.biz_type='charge' AND scope_order.payment_order_id=p.id AND scope_order.user_id=p.user_id")
	if f.OwnerID != nil {
		q = q.WhereEq("p.user_id", *f.OwnerID)
	}
	if f.Keyword != "" {
		match := paging.LikePattern(f.Keyword)
		q = q.WhereRaw("(p.order_no LIKE ? ESCAPE '!' OR CAST(p.user_id AS CHAR) LIKE ? ESCAPE '!')", match, match)
	}
	if f.OrderNo != "" {
		q = q.WhereEq("p.order_no", f.OrderNo)
	}
	if f.BizType != "" {
		q = q.WhereEq("p.biz_type", f.BizType)
	}
	if f.PayMethod != "" {
		q = q.WhereEq("p.pay_method", f.PayMethod)
	}
	if f.PaymentStatus != "" {
		q = q.WhereRaw("("+paymentStatusExpr+") = ?", f.PaymentStatus)
	}
	if f.From != nil {
		q = q.WhereGe("p.created_at", dbtime.FormatMySQLParam(*f.From))
	}
	if f.To != nil {
		q = q.WhereLe("p.created_at", dbtime.FormatMySQLParam(*f.To))
	}
	return q
}

// ViewFilter 描述后台支付单分页查询条件。
type ViewFilter struct {
	Keyword       string
	DataScope     scope.DataScope
	OwnerID       *uint64
	OrderNo       string
	BizType       string
	PayMethod     string
	PaymentStatus string
	From          *time.Time
	To            *time.Time
}

// ViewOrder 描述后台支付单及关联充电单汇总条目。
type ViewOrder struct {
	PaymentOrderID uint64     `json:"payment_order_id"`
	OrderNo        string     `json:"order_no"`
	UserID         string     `json:"user_id"`
	BizType        string     `json:"biz_type"`
	PayMethod      string     `json:"pay_method"`
	Status         string     `json:"status"`
	PaymentStatus  string     `json:"payment_status"`
	TotalCents     int64      `json:"total_cents"`
	PaidCents      int64      `json:"paid_cents"`
	RefundedCents  int64      `json:"refunded_cents"`
	PaidAt         *time.Time `json:"paid_at"`
	CreatedAt      time.Time  `json:"created_at"`
	ChargeOrderID  *uint64    `json:"charge_order_id"`
	ChargeOrderNo  *string    `json:"charge_order_no"`
}

type viewOrderEntity struct {
	PaymentOrderID uint64         `db:"id"`
	OrderNo        string         `db:"order_no"`
	UserID         uint64         `db:"user_id"`
	BizType        string         `db:"biz_type"`
	PayMethod      string         `db:"pay_method"`
	Status         string         `db:"status"`
	PaymentStatus  string         `db:"payment_status"`
	TotalCents     int64          `db:"total_cents"`
	PaidCents      int64          `db:"paid_cents"`
	RefundedCents  int64          `db:"refunded_cents"`
	PaidAt         sql.NullTime   `db:"paid_at"`
	CreatedAt      time.Time      `db:"created_at"`
	ChargeOrderID  sql.NullInt64  `db:"charge_order_id"`
	ChargeOrderNo  sql.NullString `db:"charge_order_no"`
}

// ViewList 分页读取后台支付单列表及衍生支付展示状态。
func ViewList(ctx context.Context, sqlDB *sql.DB, page paging.Page, f ViewFilter) ([]ViewOrder, int64, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, 0, err
	}
	q := paymentViewQuery(f)
	totalInt, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	total := int64(totalInt)

	rows, err := q.OrderByDesc("p.created_at").OrderByDesc("p.id").
		Limit(int(page.Size)).Offset(int(page.Offset())).
		Get[viewOrderEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]ViewOrder, 0, len(rows))
	for _, r := range rows {
		it := ViewOrder{
			PaymentOrderID: r.PaymentOrderID,
			OrderNo:        r.OrderNo,
			UserID:         strconv.FormatUint(r.UserID, 10),
			BizType:        r.BizType,
			PayMethod:      r.PayMethod,
			Status:         r.Status,
			PaymentStatus:  r.PaymentStatus,
			TotalCents:     r.TotalCents,
			PaidCents:      r.PaidCents,
			RefundedCents:  r.RefundedCents,
			CreatedAt:      r.CreatedAt.UTC(),
		}
		if r.PaidAt.Valid {
			t := r.PaidAt.Time.UTC()
			it.PaidAt = &t
		}
		if r.ChargeOrderID.Valid {
			v := uint64(r.ChargeOrderID.Int64)
			it.ChargeOrderID = &v
		}
		if r.ChargeOrderNo.Valid {
			v := r.ChargeOrderNo.String
			it.ChargeOrderNo = &v
		}
		items = append(items, it)
	}
	return items, total, nil
}
