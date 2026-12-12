package invoice

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/charging/orderscope"
	"wattharbor/internal/domain/identity/scope"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// AdminListRequest 描述后台发票管理队列分页与筛选入参。
type AdminListRequest struct {
	DataScope    scope.DataScope
	Page         paging.Page
	ReviewStatus string
	Keyword      string
}

// ErrConflict 表示发票当前状态不满足审核条件或双签人员/链接冲突。
var ErrConflict = errors.New("发票状态或审核签名冲突")

// AdminReply 描述后台发票管理队列条目。
type AdminReply struct {
	InvoiceRequestID  uint64    `json:"invoice_request_id"`
	InvoiceNo         string    `json:"invoice_no"`
	UserID            string    `json:"user_id"`
	BizType           string    `json:"biz_type"`
	BizID             uint64    `json:"biz_id"`
	TotalCents        int64     `json:"total_cents"`
	InvoiceType       string    `json:"invoice_type"`
	Title             string    `json:"title"`
	TaxNo             *string   `json:"tax_no"`
	Email             *string   `json:"email"`
	ReviewStatus      string    `json:"review_status"`
	QueueReviewStatus string    `json:"queue_review_status"`
	QueueRejectReason *string   `json:"queue_reject_reason"`
	FirstReviewerID   *string   `json:"first_reviewer_id"`
	SecondReviewerID  *string   `json:"second_reviewer_id"`
	RejectReason      *string   `json:"reject_reason"`
	InvoiceURL        *string   `json:"invoice_url"`
	CreatedAt         time.Time `json:"created_at"`
}

// Decision 描述后台发票审批决策。
type Decision struct {
	Approve bool
	URL     string
	Reason  string
}

type adminInvoiceRowEntity struct {
	InvoiceRequestID  uint64    `db:"invoice_request_id"`
	InvoiceNo         string    `db:"invoice_no"`
	UserID            uint64    `db:"user_id"`
	BizType           string    `db:"biz_type"`
	BizID             uint64    `db:"biz_id"`
	TotalCents        int64     `db:"total_cents"`
	InvoiceType       string    `db:"invoice_type"`
	Title             string    `db:"title"`
	TaxNo             *string   `db:"tax_no"`
	Email             *string   `db:"email"`
	ReviewStatus      string    `db:"review_status"`
	QueueReviewStatus string    `db:"queue_review_status"`
	QueueRejectReason *string   `db:"queue_reject_reason"`
	FirstReviewerID   *int64    `db:"first_reviewer_id"`
	SecondReviewerID  *int64    `db:"second_reviewer_id"`
	RejectReason      *string   `db:"reject_reason"`
	InvoiceURL        *string   `db:"invoice_url"`
	CreatedAt         time.Time `db:"created_at"`
}

// TableName 指定 adminInvoiceRowEntity 对应的数据库表名。
func (adminInvoiceRowEntity) TableName() string { return "invoice_request" }

type invoiceLockedEntity struct {
	BizType      string  `db:"biz_type"`
	BizID        uint64  `db:"biz_id"`
	UserID       uint64  `db:"user_id"`
	TotalCents   int64   `db:"total_cents"`
	ReviewStatus string  `db:"review_status"`
	InvoiceURL   *string `db:"invoice_url"`
}

// TableName 指定 invoiceLockedEntity 对应的数据库表名。
func (invoiceLockedEntity) TableName() string { return "invoice_request" }

// ErrInvoiceFundingChanged 表示退款后申请原金额已超过当前可开票额度。
var ErrInvoiceFundingChanged = errors.New("当前可开票金额低于原申请，请驳回后由用户重新申请")

type invoiceQueueEntity struct {
	ReviewStatus    string  `db:"review_status"`
	FirstReviewerID *int64  `db:"first_reviewer_id"`
	InvoiceURL      *string `db:"invoice_url"`
}

// TableName 指定 invoiceQueueEntity 对应的数据库表名。
func (invoiceQueueEntity) TableName() string { return "invoice_admin_review" }

const invoiceOrderScopeJoin = "i.biz_type='charge' AND scope_order.id=i.biz_id AND scope_order.user_id=i.user_id"

// ListAdmin 按审核状态与关键词分页查询未删除的发票及财务双审排队状态。
func ListAdmin(ctx context.Context, sqlDB *sql.DB, req AdminListRequest) ([]AdminReply, int64, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	base := db.Table("invoice_request as i").
		LeftJoin("invoice_admin_review as r", "r.invoice_request_id", "=", "i.id").
		WhereNull("i.deleted_at").
		When(req.ReviewStatus != "", func(q *db.Query) *db.Query {
			return q.WhereRaw("COALESCE(CAST(r.review_status AS CHAR), CAST(i.review_status AS CHAR)) = ?", req.ReviewStatus)
		}).
		When(req.Keyword != "", func(q *db.Query) *db.Query {
			pat := paging.LikePattern(req.Keyword)
			return q.WhereRaw("(i.invoice_no LIKE ? ESCAPE '!' OR i.title LIKE ? ESCAPE '!')", pat, pat)
		})

	base = orderscope.ApplyRelated(base, req.DataScope, invoiceOrderScopeJoin)
	totalInt, err := base.Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	rows, err := base.
		SelectRaw(`i.id AS invoice_request_id, i.invoice_no, i.user_id, CAST(i.biz_type AS CHAR) AS biz_type,
		 i.biz_id, i.total_cents, CAST(i.invoice_type AS CHAR) AS invoice_type, i.title, i.tax_no, i.email,
		 CAST(i.review_status AS CHAR) AS review_status,
		 COALESCE(CAST(r.review_status AS CHAR), CAST(i.review_status AS CHAR)) AS queue_review_status,
		 r.reject_reason AS queue_reject_reason, r.first_reviewer_id, r.second_reviewer_id,
		 i.reject_reason, COALESCE(r.invoice_url, i.invoice_url) AS invoice_url, i.created_at`).
		OrderByDesc("i.id").
		Limit(int(req.Page.Size)).
		Offset(int(req.Page.Offset())).
		Get[adminInvoiceRowEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]AdminReply, 0, len(rows))
	for _, r := range rows {
		it := AdminReply{
			InvoiceRequestID:  r.InvoiceRequestID,
			InvoiceNo:         r.InvoiceNo,
			UserID:            strconv.FormatUint(r.UserID, 10),
			BizType:           r.BizType,
			BizID:             r.BizID,
			TotalCents:        r.TotalCents,
			InvoiceType:       r.InvoiceType,
			Title:             r.Title,
			TaxNo:             r.TaxNo,
			Email:             r.Email,
			ReviewStatus:      r.ReviewStatus,
			QueueReviewStatus: r.QueueReviewStatus,
			QueueRejectReason: r.QueueRejectReason,
			RejectReason:      r.RejectReason,
			InvoiceURL:        r.InvoiceURL,
			CreatedAt:         r.CreatedAt.UTC(),
		}
		if r.FirstReviewerID != nil {
			v := strconv.FormatInt(*r.FirstReviewerID, 10)
			it.FirstReviewerID = &v
		}
		if r.SecondReviewerID != nil {
			v := strconv.FormatInt(*r.SecondReviewerID, 10)
			it.SecondReviewerID = &v
		}
		items = append(items, it)
	}
	return items, int64(totalInt), nil
}

// DecideAdmin 在事务中执行发票一审/二审批准或驳回并写入审计记录。
func DecideAdmin(ctx context.Context, sqlDB *sql.DB, actor audit.Actor, invoiceID uint64, reqID string, d Decision, ds scope.DataScope) (string, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return "", err
		}
	}
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(txCtx context.Context) (string, error) {
		query := orderscope.ApplyRelated(db.Table("invoice_request as i"), ds, invoiceOrderScopeJoin).
			SelectRaw("biz_id, user_id, total_cents, CAST(biz_type AS CHAR) AS biz_type, CAST(review_status AS CHAR) AS review_status, invoice_url").
			WhereEq("id", invoiceID).
			WhereNull("deleted_at")
		var locator invoiceLockedEntity
		var available int64
		if d.Approve {
			var err error
			locator, err = query.First[invoiceLockedEntity](txCtx)
			if err != nil {
				return "", err
			}
			if locator.ReviewStatus != "pending" {
				return "", ErrConflict
			}
			if locator.BizType == "charge" {
				available, err = chargeInvoiceReviewCents(txCtx, locator)
				if err != nil {
					return "", err
				}
			}
		}
		locked, err := query.LockForUpdate().First[invoiceLockedEntity](txCtx)
		if err != nil {
			return "", err
		}
		if locked.ReviewStatus != "pending" {
			return "", ErrConflict
		}
		if d.Approve {
			if locked.BizType != locator.BizType || locked.BizID != locator.BizID || locked.UserID != locator.UserID {
				return "", ErrConflict
			}
			if locked.BizType == "charge" && (locked.TotalCents <= 0 || available < locked.TotalCents) {
				return "", ErrInvoiceFundingChanged
			}
		}

		queue, err := db.Table("invoice_admin_review").
			SelectRaw("CAST(review_status AS CHAR) AS review_status, first_reviewer_id, invoice_url").
			WhereEq("invoice_request_id", invoiceID).
			First[invoiceQueueEntity](txCtx)
		hasQueue := err == nil
		if err != nil && !db.IsNotFound(err) {
			return "", err
		}

		nowParam := dbtime.FormatMySQLParam(dbtime.UTCMillis(time.Now()))
		var nextStatus string
		if d.Approve {
			if !hasQueue || queue.FirstReviewerID == nil {
				if err := db.Table("invoice_admin_review").Insert(txCtx, db.Values{
					"invoice_request_id": invoiceID,
					"review_status":      "awaiting_second",
					"first_reviewer_id":  actor.ID,
					"invoice_url":        d.URL,
				}); err != nil {
					return "", err
				}
				nextStatus = "awaiting_second"
			} else {
				firstID := uint64(*queue.FirstReviewerID)
				if firstID == actor.ID || queue.ReviewStatus != "awaiting_second" || queue.InvoiceURL == nil || *queue.InvoiceURL != d.URL {
					return "", ErrConflict
				}
				okPerm, err := identity.HasFinancePermissionCtx(txCtx, firstID, rbac.PermInvoiceReview)
				if err != nil {
					return "", err
				}
				if !okPerm {
					return "", ErrConflict
				}
				if _, err := db.Table("invoice_admin_review").
					WhereEq("invoice_request_id", invoiceID).
					Update(txCtx, db.Values{
						"review_status":      "approved",
						"second_reviewer_id": actor.ID,
					}); err != nil {
					return "", err
				}
				if _, err := db.Table("invoice_request").
					WhereEq("id", invoiceID).
					Update(txCtx, db.Values{
						"review_status": "issued",
						"invoice_url":   d.URL,
						"reviewed_by":   actor.ID,
						"reviewed_at":   nowParam,
					}); err != nil {
					return "", err
				}
				nextStatus = "approved"
			}
		} else {
			if hasQueue && queue.ReviewStatus != "awaiting_second" {
				return "", ErrConflict
			}
			if _, err := db.Table("invoice_admin_review").UpsertSet(
				txCtx,
				[]db.Values{{
					"invoice_request_id": invoiceID,
					"review_status":      "rejected",
					"reject_reason":      d.Reason,
				}},
				[]string{"invoice_request_id"},
				db.Values{
					"review_status": "rejected",
					"reject_reason": db.Excluded("reject_reason"),
					"invoice_url":   nil,
				},
			); err != nil {
				return "", err
			}
			if _, err := db.Table("invoice_request").
				WhereEq("id", invoiceID).
				Update(txCtx, db.Values{
					"review_status": "rejected",
					"reviewed_by":   actor.ID,
					"reviewed_at":   nowParam,
					"reject_reason": d.Reason,
				}); err != nil {
				return "", err
			}
			nextStatus = "rejected"
		}

		var prevURLVal any
		if locked.InvoiceURL != nil {
			prevURLVal = *locked.InvoiceURL
		}
		if err := audit.AppendCtx(txCtx, actor, audit.Change{
			Module:    "invoice",
			Action:    nextStatus,
			TargetID:  invoiceID,
			RequestID: reqID,
			Before:    map[string]any{"review_status": locked.ReviewStatus, "invoice_url": prevURLVal},
			After:     map[string]any{"invoice_url": d.URL, "reason": d.Reason},
		}); err != nil {
			return "", err
		}
		return nextStatus, nil
	})
}

func chargeInvoiceReviewCents(ctx context.Context, request invoiceLockedEntity) (int64, error) {
	// 与申请使用同一资金锁，再锁发票行，保证退款与开具在资金变更前后有确定顺序。
	query := db.Table("charge_order").WhereEq("id", request.BizID).
		WhereEq("user_id", request.UserID).WhereNull("deleted_at")
	order, funding, err := lockChargeInvoiceOrder(ctx, query)
	if err == nil {
		var amount int64
		amount, err = invoiceableChargeCents(ctx, order, funding)
		if err == nil {
			return amount, nil
		}
	}
	if db.IsNotFound(err) || errors.Is(err, ErrOrderUnfinished) ||
		errors.Is(err, ErrOrderUnbilled) || errors.Is(err, ErrOrderZero) ||
		errors.Is(err, ErrInsuranceRefundPending) {
		return 0, ErrInvoiceFundingChanged
	}
	return 0, err
}
