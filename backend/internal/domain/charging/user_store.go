package charging

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// ErrUserBillNotFound 表示账单不存在、不属于该用户，或标记已读时事务未能开启。
var ErrUserBillNotFound = errors.New("用户账单不存在")

const userBillFields = `SELECT id, bill_no,
 (SELECT c.order_no FROM charge_order c WHERE c.id = charge_bill.charge_order_id LIMIT 1) AS order_no,
 charge_order_id, payment_order_id, user_id, device_id, port_no, electric_cents, service_cents,
 total_cents, prepaid_cents, refund_cents, shortfall_cents, CAST(charged_kwh AS CHAR) AS charged_kwh,
 charged_seconds, CAST(status AS CHAR) AS status, issued_at, settled_at FROM charge_bill`

// UserBillReply 是用户端账单视图；金额单位为分，时间为 UTC，Read 由已读标记回填。
type UserBillReply struct {
	ID             string     `json:"id"`
	BillNo         string     `json:"bill_no"`
	OrderNo        string     `json:"order_no"`
	ChargeOrderID  uint64     `json:"charge_order_id"`
	PaymentOrderID *uint64    `json:"payment_order_id"`
	UserID         string     `json:"user_id"`
	DeviceID       string     `json:"device_id"`
	PortNo         uint8      `json:"port_no"`
	ElectricCents  int64      `json:"electric_cents"`
	ServiceCents   int64      `json:"service_cents"`
	TotalCents     int64      `json:"total_cents"`
	PrepaidCents   int64      `json:"prepaid_cents"`
	RefundCents    int64      `json:"refund_cents"`
	ShortfallCents int64      `json:"shortfall_cents"`
	ChargedKWh     *string    `json:"charged_kwh"`
	ChargedSeconds *uint32    `json:"charged_seconds"`
	Status         string     `json:"status"`
	IssuedAt       time.Time  `json:"issued_at"`
	SettledAt      *time.Time `json:"settled_at"`
	Read           bool       `json:"read"`
}

func scanUserBill(scanner interface {
	Scan(dest ...any) error
}) (uint64, UserBillReply, error) {
	var (
		id, uid     uint64
		b           UserBillReply
		ordNo, kwh  sql.NullString
		payID, secs sql.NullInt64
		issuedAt    time.Time
		settledAt   sql.NullTime
	)
	if err := scanner.Scan(
		&id, &b.BillNo, &ordNo, &b.ChargeOrderID, &payID, &uid,
		&b.DeviceID, &b.PortNo, &b.ElectricCents, &b.ServiceCents,
		&b.TotalCents, &b.PrepaidCents, &b.RefundCents, &b.ShortfallCents,
		&kwh, &secs, &b.Status, &issuedAt, &settledAt,
	); err != nil {
		return 0, UserBillReply{}, err
	}
	b.ID = strconv.FormatUint(id, 10)
	b.OrderNo = ordNo.String
	b.UserID = strconv.FormatUint(uid, 10)
	if payID.Valid {
		v := uint64(payID.Int64)
		b.PaymentOrderID = &v
	}
	if kwh.Valid {
		v := kwh.String
		b.ChargedKWh = &v
	}
	if secs.Valid {
		v := uint32(secs.Int64)
		b.ChargedSeconds = &v
	}
	b.IssuedAt = issuedAt.UTC()
	if settledAt.Valid {
		t := settledAt.Time.UTC()
		b.SettledAt = &t
	}
	return id, b, nil
}

// UserBillReadSet 返回 ids 中该用户已读的账单编号集合。
// 仅查询失败时返回错误；单行扫描失败的记录视为未读。ids 为空时不查询。
func UserBillReadSet(ctx context.Context, db *sql.DB, userID uint64, ids []uint64) (map[uint64]struct{}, error) {
	readSet := make(map[uint64]struct{}, len(ids))
	if len(ids) == 0 {
		return readSet, nil
	}
	ph := make([]string, len(ids))
	args := make([]any, 0, len(ids)+1)
	args = append(args, userID)
	for i, id := range ids {
		ph[i] = "?"
		args = append(args, id)
	}
	rows, err := db.QueryContext(
		ctx,
		"SELECT bill_id FROM charge_bill_read WHERE user_id = ? AND bill_id IN ("+strings.Join(ph, ", ")+")",
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var bid uint64
		if rows.Scan(&bid) == nil {
			readSet[bid] = struct{}{}
		}
	}
	return readSet, nil
}

// CountUserBills 统计用户账单总数。
func CountUserBills(ctx context.Context, db *sql.DB, userID uint64) (int64, error) {
	var total int64
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM charge_bill WHERE user_id = ?", userID).Scan(&total)
	return total, err
}

// ListUserBills 按出账时间倒序分页读取用户账单，返回账单编号与视图（顺序一致，Read 未回填）。
func ListUserBills(ctx context.Context, db *sql.DB, userID uint64, page paging.Page) ([]uint64, []UserBillReply, error) {
	rows, err := db.QueryContext(
		ctx,
		userBillFields+" WHERE user_id = ? ORDER BY issued_at DESC, id DESC LIMIT ? OFFSET ?",
		userID, page.Size, page.Offset(),
	)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]UserBillReply, 0)
	var ids []uint64
	for rows.Next() {
		bid, b, err := scanUserBill(rows)
		if err != nil {
			return nil, nil, err
		}
		ids = append(ids, bid)
		items = append(items, b)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return ids, items, nil
}

// GetUserBill 读取用户名下的单张账单；不存在时返回 sql.ErrNoRows。
func GetUserBill(ctx context.Context, db *sql.DB, userID, billID uint64) (uint64, UserBillReply, error) {
	return scanUserBill(db.QueryRowContext(ctx, userBillFields+" WHERE id = ? AND user_id = ? LIMIT 1", billID, userID))
}

// MarkUserBillRead 在 READ COMMITTED 事务内共享锁定账单并幂等写入已读标记。
// 事务开启失败或账单不存在时返回 ErrUserBillNotFound；写入或提交失败返回原始错误。
func MarkUserBillRead(ctx context.Context, db *sql.DB, userID, billID uint64) error {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return ErrUserBillNotFound
	}
	defer func() { _ = tx.Rollback() }()

	var createdMonth time.Time
	if err := tx.QueryRowContext(
		ctx,
		"SELECT created_month FROM charge_bill WHERE id = ? AND user_id = ? LIMIT 1 FOR SHARE",
		billID, userID,
	).Scan(&createdMonth); err != nil {
		return ErrUserBillNotFound
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO charge_bill_read (bill_id, created_month, user_id) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE bill_id = bill_id",
		billID, createdMonth.UTC().Format("2006-01-02"), userID,
	); err != nil {
		return err
	}
	return tx.Commit()
}
