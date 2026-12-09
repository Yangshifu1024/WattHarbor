package userapi

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/web"

	"wattharbor/internal/domain/customer"
	"wattharbor/internal/domain/invoice"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

func respondWithCodeAndData(r *web.Request, status, code int, message string, data any) *web.Response {
	return httpx.WebRespond(requestID(r), status, uint16(code), message, data)
}

// ==================== 用户账单 ====================

const userBillFields = `SELECT id, bill_no,
 (SELECT c.order_no FROM charge_order c WHERE c.id = charge_bill.charge_order_id LIMIT 1) AS order_no,
 charge_order_id, payment_order_id, user_id, device_id, port_no, electric_cents, service_cents,
 total_cents, prepaid_cents, refund_cents, shortfall_cents, CAST(charged_kwh AS CHAR) AS charged_kwh,
 charged_seconds, CAST(status AS CHAR) AS status, issued_at, settled_at FROM charge_bill`

type userBillItem struct {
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
}) (uint64, userBillItem, error) {
	var (
		id, uid     uint64
		b           userBillItem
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
		return 0, userBillItem{}, err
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

func (s *Service) attachBillReadMarks(r *web.Request, userID uint64, ids []uint64, bills []userBillItem) {
	if len(ids) == 0 {
		return
	}
	ph := make([]string, len(ids))
	args := make([]any, 0, len(ids)+1)
	args = append(args, userID)
	for i, id := range ids {
		ph[i] = "?"
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(
		r.Context(),
		"SELECT bill_id FROM charge_bill_read WHERE user_id = ? AND bill_id IN ("+strings.Join(ph, ", ")+")",
		args...,
	)
	if err != nil {
		slog.Warn("用户账单已读标记暂不可读", "error", err)
		return
	}
	defer func() { _ = rows.Close() }()
	readSet := make(map[uint64]struct{}, len(ids))
	for rows.Next() {
		var bid uint64
		if rows.Scan(&bid) == nil {
			readSet[bid] = struct{}{}
		}
	}
	for i, bid := range ids {
		if _, ok := readSet[bid]; ok {
			bills[i].Read = true
		}
	}
}

func (s *Service) handleBillsList(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	page, err := paging.Read(r.Request.URL.RawQuery, 20)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	var total int64
	if err := s.db.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM charge_bill WHERE user_id = ?", userID).Scan(&total); err != nil {
		slog.Warn("用户账单暂不可读", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "账单暂时无法读取")
	}
	rows, err := s.db.QueryContext(
		r.Context(),
		userBillFields+" WHERE user_id = ? ORDER BY issued_at DESC, id DESC LIMIT ? OFFSET ?",
		userID, page.Size, page.Offset(),
	)
	if err != nil {
		slog.Warn("用户账单暂不可读", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "账单暂时无法读取")
	}
	defer func() { _ = rows.Close() }()

	items := make([]userBillItem, 0)
	var ids []uint64
	for rows.Next() {
		bid, b, err := scanUserBill(rows)
		if err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "账单暂时无法读取")
		}
		ids = append(ids, bid)
		items = append(items, b)
	}
	if err := rows.Err(); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "账单暂时无法读取")
	}
	s.attachBillReadMarks(r, userID, ids, items)
	return respondOK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleBillDetail(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	billID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "账单编号无效")
	}
	bid, item, err := scanUserBill(s.db.QueryRowContext(r.Context(), userBillFields+" WHERE id = ? AND user_id = ? LIMIT 1", billID, userID))
	if err != nil {
		return respondWithCode(r, http.StatusNotFound, 1004, "账单不存在")
	}
	items := []userBillItem{item}
	s.attachBillReadMarks(r, userID, []uint64{bid}, items)
	return respondOK(r, items[0])
}

func (s *Service) handleBillMarkRead(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	billID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "账单编号无效")
	}
	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondWithCode(r, http.StatusNotFound, 1004, "账单不存在")
	}
	defer func() { _ = tx.Rollback() }()

	var createdMonth time.Time
	if err := tx.QueryRowContext(
		r.Context(),
		"SELECT created_month FROM charge_bill WHERE id = ? AND user_id = ? LIMIT 1 FOR SHARE",
		billID, userID,
	).Scan(&createdMonth); err != nil {
		return respondWithCode(r, http.StatusNotFound, 1004, "账单不存在")
	}
	if _, err := tx.ExecContext(
		r.Context(),
		"INSERT INTO charge_bill_read (bill_id, created_month, user_id) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE bill_id = bill_id",
		billID, createdMonth.UTC().Format("2006-01-02"), userID,
	); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "账单状态暂时无法保存")
	}
	if err := tx.Commit(); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "账单状态暂时无法保存")
	}
	return respondOK(r, map[string]any{
		"id":   strconv.FormatUint(billID, 10),
		"read": true,
	})
}

// ==================== 用户发票 ====================

func (s *Service) handleInvoicesList(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	page, err := paging.Read(r.Request.URL.RawQuery, 20)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	items, total, err := invoice.ListUser(r.Context(), s.db, userID, page)
	if err != nil {
		slog.Warn("用户发票列表查询失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "发票记录暂时无法读取")
	}
	return respondOK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleInvoiceApply(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	in, ok := decodeJSON[invoice.Application](r, 16<<10)
	if !ok {
		return respondBadRequest(r, "发票申请无效")
	}
	if badMsg := in.Validate(); badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	if in.InvoiceType == "" {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	res, err := invoice.ApplyUser(r.Context(), s.db, userID, in)
	if err != nil {
		switch {
		case errors.Is(err, invoice.ErrOrderMissing):
			return respondWithCode(r, http.StatusNotFound, 1004, err.Error())
		case errors.Is(err, invoice.ErrOrderUnfinished),
			errors.Is(err, invoice.ErrOrderUnbilled),
			errors.Is(err, invoice.ErrOrderZero),
			errors.Is(err, invoice.ErrDuplicate):
			return respondWithCode(r, http.StatusConflict, 2009, err.Error())
		default:
			slog.Warn("用户发票申请未保存", "error", err)
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
		}
	}
	return respondOK(r, res)
}
