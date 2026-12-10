package payment

import (
	"context"
	"database/sql"
	"slices"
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

const paymentLinkedOrderExpr = ` FROM charge_order c
 WHERE p.biz_type = 'charge' AND c.payment_order_id = p.id AND c.user_id = p.user_id AND c.deleted_at IS NULL
 ORDER BY c.created_at DESC, c.id DESC LIMIT 1)`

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
	where := " FROM payment_order p WHERE p.deleted_at IS NULL"
	scopeSQL, args := orderscope.RelatedPredicate(f.DataScope,
		"p.biz_type='charge' AND scope_order.payment_order_id=p.id AND scope_order.user_id=p.user_id")
	where += scopeSQL
	if f.OwnerID != nil {
		where += " AND p.user_id = ?"
		args = append(args, *f.OwnerID)
	}
	if f.Keyword != "" {
		where += " AND (p.order_no LIKE ? ESCAPE '!' OR CAST(p.user_id AS CHAR) LIKE ? ESCAPE '!')"
		match := paging.LikePattern(f.Keyword)
		args = append(args, match, match)
	}
	if f.OrderNo != "" {
		where += " AND p.order_no = ?"
		args = append(args, f.OrderNo)
	}
	if f.BizType != "" {
		where += " AND p.biz_type = ?"
		args = append(args, f.BizType)
	}
	if f.PayMethod != "" {
		where += " AND p.pay_method = ?"
		args = append(args, f.PayMethod)
	}
	if f.PaymentStatus != "" {
		where += " AND (" + paymentStatusExpr + ") = ?"
		args = append(args, f.PaymentStatus)
	}
	if f.From != nil {
		where += " AND p.created_at >= ?"
		args = append(args, dbtime.FormatMySQLParam(*f.From))
	}
	if f.To != nil {
		where += " AND p.created_at <= ?"
		args = append(args, dbtime.FormatMySQLParam(*f.To))
	}

	total, err := db.SelectOne[int64](ctx, "SELECT COUNT(*)"+where, args...)
	if err != nil {
		return nil, 0, err
	}

	query := `SELECT p.id, p.order_no, p.user_id, CAST(p.biz_type AS CHAR) AS biz_type,
		 CAST(p.pay_method AS CHAR) AS pay_method, CAST(p.status AS CHAR) AS status, ` +
		paymentStatusExpr + ` AS payment_status, p.total_cents, p.paid_cents, p.refunded_cents,
		 p.paid_at, p.created_at,
		 (SELECT c.id` + paymentLinkedOrderExpr + ` AS charge_order_id,
		 (SELECT c.order_no` + paymentLinkedOrderExpr + ` AS charge_order_no` +
		where + ` ORDER BY p.created_at DESC, p.id DESC LIMIT ? OFFSET ?`
	rows, err := db.Select[viewOrderEntity](ctx, query, append(slices.Clone(args), page.Size, page.Offset())...)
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
