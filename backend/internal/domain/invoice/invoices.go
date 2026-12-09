// Package invoice 实现用户开票申请（含已完成与实付核对及唯一键幂等）和后台财务双审流程。
package invoice

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

var (
	// ErrOrderMissing 表示待开票订单不存在。
	ErrOrderMissing = errors.New("订单不存在")
	// ErrOrderUnfinished 表示订单尚未完成。
	ErrOrderUnfinished = errors.New("订单尚未完成，暂不能申请发票")
	// ErrOrderUnbilled 表示订单尚未计费完成。
	ErrOrderUnbilled = errors.New("订单尚未计费，暂不能申请发票")
	// ErrOrderZero 表示订单计费总额为零。
	ErrOrderZero = errors.New("订单金额为零，暂不能申请发票")
	// ErrDuplicate 表示同一请求参数冲突或该订单已有在途/已开发票（uk_invoice_active）。
	ErrDuplicate = errors.New("该订单已申请过发票")
	// ErrLookup 表示订单查询阶段存储不可用。
	ErrLookup = errors.New("订单暂时无法读取")
)

// Application 描述用户提交的开票申请载荷。
type Application struct {
	RequestID   string  `json:"request_id"`
	OrderNo     string  `json:"order_no"`
	InvoiceType string  `json:"invoice_type"`
	Title       string  `json:"title"`
	TaxNo       *string `json:"tax_no"`
	Email       *string `json:"email"`
}

// Validate 校验 UUID 请求号、发票类型、抬头、税号和邮箱基本格式。
func (a Application) Validate() string {
	if _, err := uuid.Parse(a.RequestID); err != nil || strings.TrimSpace(a.OrderNo) == "" {
		return "请提供 UUID 请求号与订单号"
	}
	if a.InvoiceType != "" && a.InvoiceType != "normal" && a.InvoiceType != "vat_special" {
		return "发票类型无效"
	}
	title := strings.TrimSpace(a.Title)
	if title == "" || utf8.RuneCountInString(title) > 128 {
		return "发票抬头无效"
	}
	if a.TaxNo != nil && utf8.RuneCountInString(*a.TaxNo) > 32 {
		return "税号过长"
	}
	if a.Email != nil && (len(*a.Email) > 128 || (*a.Email != "" && !strings.ContainsRune(*a.Email, '@'))) {
		return "邮箱格式无效"
	}
	return ""
}

// Applied 描述用户开票申请成功或幂等重放回执。
type Applied struct {
	InvoiceNo    string `json:"invoice_no"`
	ID           uint64 `json:"id"`
	ReviewStatus string `json:"review_status"`
	TotalCents   int64  `json:"total_cents"`
}

// UserReply 描述用户端我的发票列表条目。
type UserReply struct {
	ID           uint64    `json:"id"`
	InvoiceNo    string    `json:"invoice_no"`
	BizType      string    `json:"biz_type"`
	BizID        uint64    `json:"biz_id"`
	TotalCents   int64     `json:"total_cents"`
	InvoiceType  string    `json:"invoice_type"`
	Title        string    `json:"title"`
	TaxNo        *string   `json:"tax_no"`
	Email        *string   `json:"email"`
	ReviewStatus string    `json:"review_status"`
	RejectReason *string   `json:"reject_reason"`
	InvoiceURL   *string   `json:"invoice_url"`
	CreatedAt    time.Time `json:"created_at"`
}

// ListUser 分页查询用户本人尚未删除的发票申请列表。
func ListUser(ctx context.Context, db *sql.DB, userID uint64, page paging.Page) ([]UserReply, int64, error) {
	var total int64
	if err := db.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM invoice_request WHERE user_id = ? AND deleted_at IS NULL",
		userID,
	).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.QueryContext(
		ctx,
		`SELECT id, invoice_no, CAST(biz_type AS CHAR) AS biz_type, biz_id, total_cents,
		 CAST(invoice_type AS CHAR) AS invoice_type, title, tax_no, email, CAST(review_status AS CHAR) AS review_status,
		 reject_reason, invoice_url, created_at FROM invoice_request
		 WHERE user_id = ? AND deleted_at IS NULL ORDER BY id DESC LIMIT ? OFFSET ?`,
		userID, page.Size, page.Offset(),
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]UserReply, 0)
	for rows.Next() {
		var it UserReply
		var tax, email, rej, url sql.NullString
		var createdAt time.Time
		if err := rows.Scan(
			&it.ID, &it.InvoiceNo, &it.BizType, &it.BizID, &it.TotalCents,
			&it.InvoiceType, &it.Title, &tax, &email, &it.ReviewStatus,
			&rej, &url, &createdAt,
		); err != nil {
			return nil, 0, err
		}
		it.CreatedAt = createdAt.UTC()
		if tax.Valid {
			v := tax.String
			it.TaxNo = &v
		}
		if email.Valid {
			v := email.String
			it.Email = &v
		}
		if rej.Valid {
			v := rej.String
			it.RejectReason = &v
		}
		if url.Valid {
			v := url.String
			it.InvoiceURL = &v
		}
		items = append(items, it)
	}
	return items, total, rows.Err()
}

// ApplyUser 在事务中加锁已完成订单并校验费用回执后创建或幂等重放发票申请。
func ApplyUser(ctx context.Context, db *sql.DB, userID uint64, in Application) (Applied, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return Applied{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var orderID uint64
	var bizStatus string
	err = tx.QueryRowContext(
		ctx,
		"SELECT id, CAST(business_status AS CHAR) FROM charge_order WHERE order_no = ? AND user_id = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
		in.OrderNo, userID,
	).Scan(&orderID, &bizStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return Applied{}, ErrOrderMissing
	}
	if err != nil {
		return Applied{}, ErrLookup
	}
	if bizStatus != "completed" {
		return Applied{}, ErrOrderUnfinished
	}

	var resultRaw string
	err = tx.QueryRowContext(ctx, "SELECT result_json FROM charge_fee_receipt WHERE charge_order_id = ?", orderID).Scan(&resultRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return Applied{}, ErrOrderUnbilled
	}
	if err != nil {
		return Applied{}, err
	}
	var receipt struct {
		TotalCents *int64 `json:"total_cents"`
	}
	if err := json.Unmarshal([]byte(resultRaw), &receipt); err != nil || receipt.TotalCents == nil || *receipt.TotalCents <= 0 {
		return Applied{}, ErrOrderZero
	}
	totalCents := *receipt.TotalCents

	invoiceNo := "INV" + strings.ToUpper(strings.ReplaceAll(in.RequestID, "-", ""))
	title := strings.TrimSpace(in.Title)
	taxNo := ""
	if in.TaxNo != nil {
		taxNo = strings.TrimSpace(*in.TaxNo)
	}
	email := ""
	if in.Email != nil {
		email = strings.TrimSpace(*in.Email)
	}

	var prevID, prevUser, prevBizID uint64
	var prevBizType, prevType, prevTitle string
	var prevCents int64
	var prevTax, prevEmail sql.NullString
	err = tx.QueryRowContext(
		ctx,
		"SELECT id, user_id, CAST(biz_type AS CHAR), biz_id, total_cents, CAST(invoice_type AS CHAR), title, tax_no, email FROM invoice_request WHERE invoice_no = ? LIMIT 1",
		invoiceNo,
	).Scan(&prevID, &prevUser, &prevBizType, &prevBizID, &prevCents, &prevType, &prevTitle, &prevTax, &prevEmail)

	var invoiceID uint64
	if err == nil {
		if prevUser != userID || prevBizType != "charge" || prevBizID != orderID ||
			prevCents != totalCents || prevType != in.InvoiceType || prevTitle != title ||
			prevTax.String != taxNo || prevEmail.String != email {
			return Applied{}, ErrDuplicate
		}
		invoiceID = prevID
	} else if errors.Is(err, sql.ErrNoRows) {
		res, err := tx.ExecContext(
			ctx,
			"INSERT INTO invoice_request (invoice_no, user_id, biz_type, biz_id, total_cents, invoice_type, title, tax_no, email, review_status) VALUES (?, ?, 'charge', ?, ?, ?, ?, ?, ?, 'pending')",
			invoiceNo, userID, orderID, totalCents, in.InvoiceType, title, taxNo, email,
		)
		if err != nil {
			if mysql.IsUniqueViolation(err) {
				return Applied{}, ErrDuplicate
			}
			return Applied{}, err
		}
		id64, err := res.LastInsertId()
		if err != nil {
			return Applied{}, err
		}
		invoiceID = uint64(id64)
	} else {
		return Applied{}, err
	}

	if err := tx.Commit(); err != nil {
		return Applied{}, err
	}
	return Applied{
		InvoiceNo:    invoiceNo,
		ID:           invoiceID,
		ReviewStatus: "pending",
		TotalCents:   totalCents,
	}, nil
}
