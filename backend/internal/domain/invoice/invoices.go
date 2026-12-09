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
	"go.laravel.com/db"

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
	ID           uint64    `json:"id" db:"id"`
	InvoiceNo    string    `json:"invoice_no" db:"invoice_no"`
	BizType      string    `json:"biz_type" db:"biz_type"`
	BizID        uint64    `json:"biz_id" db:"biz_id"`
	TotalCents   int64     `json:"total_cents" db:"total_cents"`
	InvoiceType  string    `json:"invoice_type" db:"invoice_type"`
	Title        string    `json:"title" db:"title"`
	TaxNo        *string   `json:"tax_no" db:"tax_no"`
	Email        *string   `json:"email" db:"email"`
	ReviewStatus string    `json:"review_status" db:"review_status"`
	RejectReason *string   `json:"reject_reason" db:"reject_reason"`
	InvoiceURL   *string   `json:"invoice_url" db:"invoice_url"`
	CreatedAt    time.Time `json:"created_at" db:"created_at"`
}

type chargeOrderStatusEntity struct {
	ID             uint64 `db:"id"`
	BusinessStatus string `db:"business_status"`
}

// TableName 指定 chargeOrderStatusEntity 对应的数据库表名。
func (chargeOrderStatusEntity) TableName() string { return "charge_order" }

type invoiceReplayEntity struct {
	ID          uint64  `db:"id"`
	UserID      uint64  `db:"user_id"`
	BizType     string  `db:"biz_type"`
	BizID       uint64  `db:"biz_id"`
	TotalCents  int64   `db:"total_cents"`
	InvoiceType string  `db:"invoice_type"`
	Title       string  `db:"title"`
	TaxNo       *string `db:"tax_no"`
	Email       *string `db:"email"`
}

// TableName 指定 invoiceReplayEntity 对应的数据库表名。
func (invoiceReplayEntity) TableName() string { return "invoice_request" }

// ListUser 分页查询用户本人尚未删除的发票申请列表。
func ListUser(ctx context.Context, sqlDB *sql.DB, userID uint64, page paging.Page) ([]UserReply, int64, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	base := db.Table("invoice_request").
		WhereEq("user_id", userID).
		WhereNull("deleted_at")

	totalInt, err := base.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	items, err := base.
		SelectRaw(`id, invoice_no, CAST(biz_type AS CHAR) AS biz_type, biz_id, total_cents,
		 CAST(invoice_type AS CHAR) AS invoice_type, title, tax_no, email, CAST(review_status AS CHAR) AS review_status,
		 reject_reason, invoice_url, created_at`).
		OrderByDesc("id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[UserReply](ctx)
	if err != nil {
		return nil, 0, err
	}
	if items == nil {
		items = make([]UserReply, 0)
	}
	for i := range items {
		items[i].CreatedAt = items[i].CreatedAt.UTC()
	}
	return items, int64(totalInt), nil
}

// ApplyUser 在事务中加锁已完成订单并校验费用回执后创建或幂等重放发票申请。
func ApplyUser(ctx context.Context, sqlDB *sql.DB, userID uint64, in Application) (Applied, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return Applied{}, err
		}
	}
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(txCtx context.Context) (Applied, error) {
		order, err := db.Table("charge_order").
			SelectRaw("id, CAST(business_status AS CHAR) AS business_status").
			WhereEq("order_no", in.OrderNo).
			WhereEq("user_id", userID).
			WhereNull("deleted_at").
			LockForUpdate().
			First[chargeOrderStatusEntity](txCtx)
		if db.IsNotFound(err) {
			return Applied{}, ErrOrderMissing
		}
		if err != nil {
			return Applied{}, ErrLookup
		}
		if order.BusinessStatus != "completed" {
			return Applied{}, ErrOrderUnfinished
		}

		resultRaw, err := db.Table("charge_fee_receipt").
			WhereEq("charge_order_id", order.ID).
			Value[string](txCtx, "result_json")
		if db.IsNotFound(err) {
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

		prev, err := db.Table("invoice_request").
			SelectRaw("id, user_id, CAST(biz_type AS CHAR) AS biz_type, biz_id, total_cents, CAST(invoice_type AS CHAR) AS invoice_type, title, tax_no, email").
			WhereEq("invoice_no", invoiceNo).
			First[invoiceReplayEntity](txCtx)

		var invoiceID uint64
		if err == nil {
			prevTax := ""
			if prev.TaxNo != nil {
				prevTax = *prev.TaxNo
			}
			prevEmail := ""
			if prev.Email != nil {
				prevEmail = *prev.Email
			}
			if prev.UserID != userID || prev.BizType != "charge" || prev.BizID != order.ID ||
				prev.TotalCents != totalCents || prev.InvoiceType != in.InvoiceType || prev.Title != title ||
				prevTax != taxNo || prevEmail != email {
				return Applied{}, ErrDuplicate
			}
			invoiceID = prev.ID
		} else if db.IsNotFound(err) {
			id64, err := db.Table("invoice_request").InsertGetID(txCtx, db.Values{
				"invoice_no":    invoiceNo,
				"user_id":       userID,
				"biz_type":      "charge",
				"biz_id":        order.ID,
				"total_cents":   totalCents,
				"invoice_type":  in.InvoiceType,
				"title":         title,
				"tax_no":        taxNo,
				"email":         email,
				"review_status": "pending",
			})
			if err != nil {
				if mysql.IsUniqueViolation(err) {
					return Applied{}, ErrDuplicate
				}
				return Applied{}, err
			}
			invoiceID = uint64(id64)
		} else {
			return Applied{}, err
		}

		return Applied{
			InvoiceNo:    invoiceNo,
			ID:           invoiceID,
			ReviewStatus: "pending",
			TotalCents:   totalCents,
		}, nil
	})
}
