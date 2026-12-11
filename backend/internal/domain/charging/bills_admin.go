package charging

import (
	"context"
	"database/sql"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/charging/orderscope"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// AdminBillRequest 描述签发时间、站点及单号筛选。签发时间以 UTC 绑定。
type AdminBillRequest struct {
	Page      paging.Page
	StationID *uint64
	Number    string
	From      *time.Time
	To        *time.Time
	DataScope scope.DataScope
}

// AdminBillReply 描述后台账单列表条目。金额均为整数分。
type AdminBillReply struct {
	BillNo            string    `db:"bill_no" json:"bill_no"`
	OrderNo           *string   `db:"order_no" json:"order_no"`
	StationID         *uint64   `db:"station_id" json:"station_id"`
	ElectricCents     int64     `db:"electric_cents" json:"electric_cents"`
	ServiceCents      int64     `db:"service_cents" json:"service_cents"`
	InsuranceFeeCents int64     `db:"insurance_fee_cents" json:"insurance_fee_cents"`
	DiscountCents     int64     `db:"discount_cents" json:"discount_cents"`
	TotalCents        int64     `db:"total_cents" json:"total_cents"`
	PrepaidCents      int64     `db:"prepaid_cents" json:"prepaid_cents"`
	RefundCents       int64     `db:"refund_cents" json:"refund_cents"`
	ShortfallCents    int64     `db:"shortfall_cents" json:"shortfall_cents"`
	IssuedAt          time.Time `db:"issued_at" json:"issued_at"`
}

// ListAdminBills 使用与订单相同的站点及厂商归属，返回可见账单与总数。
func ListAdminBills(ctx context.Context, sqlDB *sql.DB, req AdminBillRequest) ([]AdminBillReply, int64, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, 0, err
	}
	q := db.Table("charge_bill as b").
		LeftJoinOn("charge_order as c", func(j *db.Query) *db.Query {
			return j.WhereColumn("c.id", "=", "b.charge_order_id").WhereColumn("c.user_id", "=", "b.user_id")
		}).
		LeftJoinOn("charge_payment_intent as i", func(j *db.Query) *db.Query {
			return j.WhereColumn("i.charge_order_id", "=", "c.id").WhereColumn("i.user_id", "=", "c.user_id").
				WhereColumn("i.device_id", "=", "c.device_id")
		})
	q = q.LeftJoinOn("payment_order as p", func(j *db.Query) *db.Query {
		return j.WhereColumn("p.id", "=", "b.payment_order_id").WhereColumn("p.user_id", "=", "b.user_id").
			WhereColumn("p.biz_id", "=", "b.charge_order_id").Where("p.biz_type", "=", "charge").WhereNull("p.deleted_at")
	})

	if !req.DataScope.Unrestricted {
		q = orderscope.Apply(q.WhereNotNull("c.id").WhereNull("c.deleted_at"), req.DataScope, "c")
	}
	if req.StationID != nil {
		q = q.WhereEq("i.station_id", *req.StationID)
	}
	if req.Number != "" {
		q = q.WhereRaw("(b.bill_no=? OR c.order_no=?)", req.Number, req.Number)
	}
	if req.From != nil {
		q = q.WhereGe("b.issued_at", dbtime.FormatMySQLParam(*req.From))
	}
	if req.To != nil {
		q = q.WhereLt("b.issued_at", dbtime.FormatMySQLParam(*req.To))
	}
	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	items, err := q.Select("b.bill_no", "c.order_no", "i.station_id", "b.electric_cents", "b.service_cents", "b.insurance_fee_cents",
		"b.total_cents", "b.prepaid_cents", "b.shortfall_cents", "b.issued_at").
		SelectRaw("COALESCE(c.discount_cents, 0) AS discount_cents, COALESCE(p.refunded_cents, b.refund_cents) AS refund_cents").
		OrderByDesc("b.issued_at").OrderByDesc("b.id").
		Limit(int(req.Page.Size)).Offset(int(req.Page.Offset())).Get[AdminBillReply](ctx)
	if items == nil {
		items = []AdminBillReply{}
	}
	return items, int64(total), err
}
