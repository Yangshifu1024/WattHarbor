package charging

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// ErrUserBillNotFound 表示账单不存在、不属于该用户，或标记已读时事务未能开启。
var ErrUserBillNotFound = errors.New("用户账单不存在")

func userBillSelect() *db.Query {
	orderNo := db.Table("charge_order as o").Select("o.order_no").
		WhereColumn("o.id", "=", "c.charge_order_id").Limit(1)
	return db.Table("charge_bill as c").
		Select("id", "bill_no", "charge_order_id", "payment_order_id", "user_id", "device_id", "port_no",
			"electric_cents", "service_cents", "insurance_fee_cents", "total_cents", "prepaid_cents", "refund_cents", "shortfall_cents",
			"charged_seconds", "issued_at", "settled_at").
		SelectSub(orderNo, "order_no").
		SelectRaw("COALESCE((SELECT o.discount_cents FROM charge_order o WHERE o.id = c.charge_order_id LIMIT 1), 0) AS discount_cents").
		SelectRaw(userOrderInsuranceRefundStatusSQL).
		SelectRaw("CAST(charged_kwh AS CHAR) AS charged_kwh").
		SelectRaw("CAST(status AS CHAR) AS status")
}

// UserBillReply 是用户端账单视图；金额单位为分，时间为 UTC，Read 由已读标记回填。
type UserBillReply struct {
	ID                string     `json:"id"`
	BillNo            string     `json:"bill_no"`
	OrderNo           string     `json:"order_no"`
	ChargeOrderID     uint64     `json:"charge_order_id"`
	PaymentOrderID    *uint64    `json:"payment_order_id"`
	UserID            string     `json:"user_id"`
	DeviceID          string     `json:"device_id"`
	PortNo            uint8      `json:"port_no"`
	ElectricCents     int64      `json:"electric_cents"`
	ServiceCents      int64      `json:"service_cents"`
	InsuranceFeeCents int64      `json:"insurance_fee_cents"`
	TotalCents        int64      `json:"total_cents"`
	DiscountCents     int64      `json:"discount_cents"`
	PrepaidCents      int64      `json:"prepaid_cents"`
	RefundCents       int64      `json:"refund_cents"`
	ShortfallCents    int64      `json:"shortfall_cents"`
	ChargedKWh        *string    `json:"charged_kwh"`
	ChargedSeconds    *uint32    `json:"charged_seconds"`
	Status            string     `json:"status"`
	IssuedAt          time.Time  `json:"issued_at"`
	SettledAt         *time.Time `json:"settled_at"`
	Read              bool       `json:"read"`

	InsuranceRefundStatus string `json:"insurance_refund_status"` // 由该账单支付单的保费退款实时派生。
}

type userBillRowEntity struct {
	ID                uint64         `db:"id"`
	BillNo            string         `db:"bill_no"`
	OrderNo           sql.NullString `db:"order_no"`
	DiscountCents     int64          `db:"discount_cents"`
	ChargeOrderID     uint64         `db:"charge_order_id"`
	PaymentOrderID    sql.NullInt64  `db:"payment_order_id"`
	UserID            uint64         `db:"user_id"`
	DeviceID          string         `db:"device_id"`
	PortNo            uint8          `db:"port_no"`
	ElectricCents     int64          `db:"electric_cents"`
	ServiceCents      int64          `db:"service_cents"`
	InsuranceFeeCents int64          `db:"insurance_fee_cents"`
	TotalCents        int64          `db:"total_cents"`
	PrepaidCents      int64          `db:"prepaid_cents"`
	RefundCents       int64          `db:"refund_cents"`
	ShortfallCents    int64          `db:"shortfall_cents"`
	ChargedKWh        sql.NullString `db:"charged_kwh"`
	ChargedSeconds    sql.NullInt64  `db:"charged_seconds"`
	Status            string         `db:"status"`
	IssuedAt          time.Time      `db:"issued_at"`
	SettledAt         sql.NullTime   `db:"settled_at"`

	InsuranceRefundStatus string `db:"insurance_refund_status"`
}

func (r userBillRowEntity) toReply() (uint64, UserBillReply) {
	b := UserBillReply{
		ID:                strconv.FormatUint(r.ID, 10),
		BillNo:            r.BillNo,
		OrderNo:           r.OrderNo.String,
		ChargeOrderID:     r.ChargeOrderID,
		UserID:            strconv.FormatUint(r.UserID, 10),
		DeviceID:          r.DeviceID,
		PortNo:            r.PortNo,
		ElectricCents:     r.ElectricCents,
		ServiceCents:      r.ServiceCents,
		InsuranceFeeCents: r.InsuranceFeeCents,
		TotalCents:        r.TotalCents,
		DiscountCents:     r.DiscountCents,
		PrepaidCents:      r.PrepaidCents,
		RefundCents:       r.RefundCents,
		ShortfallCents:    r.ShortfallCents,
		Status:            r.Status,
		IssuedAt:          r.IssuedAt.UTC(),

		InsuranceRefundStatus: r.InsuranceRefundStatus,
	}
	if r.PaymentOrderID.Valid {
		v := uint64(r.PaymentOrderID.Int64)
		b.PaymentOrderID = &v
	}
	if r.ChargedKWh.Valid {
		v := r.ChargedKWh.String
		b.ChargedKWh = &v
	}
	if r.ChargedSeconds.Valid {
		v := uint32(r.ChargedSeconds.Int64)
		b.ChargedSeconds = &v
	}
	if r.SettledAt.Valid {
		t := r.SettledAt.Time.UTC()
		b.SettledAt = &t
	}
	return r.ID, b
}

// UserBillReadSet 返回 ids 中该用户已读的账单编号集合。
// 仅查询失败时返回错误；单行扫描失败的记录视为未读。ids 为空时不查询。
func UserBillReadSet(ctx context.Context, sqlDB *sql.DB, userID uint64, ids []uint64) (map[uint64]struct{}, error) {
	readSet := make(map[uint64]struct{}, len(ids))
	if len(ids) == 0 {
		return readSet, nil
	}
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	bids, err := db.Table("charge_bill_read").
		WhereEq("user_id", userID).
		WhereIn("bill_id", ids).
		Pluck[uint64](ctx, "bill_id")
	if err != nil {
		return nil, err
	}
	for _, bid := range bids {
		readSet[bid] = struct{}{}
	}
	return readSet, nil
}

// CountUserBills 统计用户账单总数。
func CountUserBills(ctx context.Context, sqlDB *sql.DB, userID uint64) (int64, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return 0, err
	}
	cnt, err := db.Table("charge_bill").WhereEq("user_id", userID).Count(ctx)
	return int64(cnt), err
}

// ListUserBills 按出账时间倒序分页读取用户账单，返回账单编号与视图（顺序一致，Read 未回填）。
func ListUserBills(ctx context.Context, sqlDB *sql.DB, userID uint64, page paging.Page) ([]uint64, []UserBillReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, nil, err
	}
	rows, err := userBillSelect().WhereEq("user_id", userID).
		OrderByDesc("issued_at").OrderByDesc("id").
		Limit(int(page.Size)).Offset(int(page.Offset())).
		Get[userBillRowEntity](ctx)
	if err != nil {
		return nil, nil, err
	}

	items := make([]UserBillReply, 0, len(rows))
	ids := make([]uint64, 0, len(rows))
	for _, r := range rows {
		bid, b := r.toReply()
		ids = append(ids, bid)
		items = append(items, b)
	}
	return ids, items, nil
}

// GetUserBill 读取用户名下的单张账单；不存在时返回 sql.ErrNoRows。
func GetUserBill(ctx context.Context, sqlDB *sql.DB, userID, billID uint64) (uint64, UserBillReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return 0, UserBillReply{}, err
	}
	row, err := userBillSelect().WhereEq("id", billID).WhereEq("user_id", userID).First[userBillRowEntity](ctx)
	if err != nil {
		return 0, UserBillReply{}, err
	}
	id, b := row.toReply()
	return id, b, nil
}

// MarkUserBillRead 在 READ COMMITTED 事务内共享锁定账单并幂等写入已读标记。
// 事务开启失败或账单不存在时返回 ErrUserBillNotFound；写入或提交失败返回原始错误。
func MarkUserBillRead(ctx context.Context, sqlDB *sql.DB, userID, billID uint64) error {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return ErrUserBillNotFound
	}
	var writeErr error
	txErr := db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		if _, err := db.Table("charge_bill").
			WhereEq("id", billID).
			WhereEq("user_id", userID).
			SharedLock().
			Value[uint64](ctx, "id"); err != nil {
			return ErrUserBillNotFound
		}
		if _, err := db.Exec(
			ctx,
			"INSERT INTO charge_bill_read (bill_id, user_id) VALUES (?, ?) ON DUPLICATE KEY UPDATE bill_id = bill_id",
			billID, userID,
		); err != nil {
			writeErr = err
			return err
		}
		return nil
	})
	if txErr != nil {
		if writeErr != nil {
			return writeErr
		}
		if errors.Is(txErr, ErrUserBillNotFound) {
			return ErrUserBillNotFound
		}
		return txErr
	}
	return nil
}
