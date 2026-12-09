package invoice

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"time"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// AdminListRequest 描述后台发票管理队列分页与筛选入参。
type AdminListRequest struct {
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

// ListAdmin 按审核状态与关键词分页查询未删除的发票及财务双审排队状态。
func ListAdmin(ctx context.Context, db *sql.DB, req AdminListRequest) ([]AdminReply, int64, error) {
	fromWhere := " FROM invoice_request i LEFT JOIN invoice_admin_review r ON r.invoice_request_id = i.id WHERE i.deleted_at IS NULL"
	var args []any
	if req.ReviewStatus != "" {
		fromWhere += " AND COALESCE(CAST(r.review_status AS CHAR), CAST(i.review_status AS CHAR)) = ?"
		args = append(args, req.ReviewStatus)
	}
	if req.Keyword != "" {
		pat := paging.LikePattern(req.Keyword)
		fromWhere += " AND (i.invoice_no LIKE ? ESCAPE '!' OR i.title LIKE ? ESCAPE '!')"
		args = append(args, pat, pat)
	}

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+fromWhere, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := db.QueryContext(
		ctx,
		`SELECT i.id AS invoice_request_id, i.invoice_no, i.user_id, CAST(i.biz_type AS CHAR) AS biz_type,
		 i.biz_id, i.total_cents, CAST(i.invoice_type AS CHAR) AS invoice_type, i.title, i.tax_no, i.email,
		 CAST(i.review_status AS CHAR) AS review_status,
		 COALESCE(CAST(r.review_status AS CHAR), CAST(i.review_status AS CHAR)) AS queue_review_status,
		 r.reject_reason AS queue_reject_reason, r.first_reviewer_id, r.second_reviewer_id,
		 i.reject_reason, COALESCE(r.invoice_url, i.invoice_url) AS invoice_url, i.created_at`+
			fromWhere+` ORDER BY i.id DESC LIMIT ? OFFSET ?`,
		append(slices.Clone(args), req.Page.Size, req.Page.Offset())...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]AdminReply, 0)
	for rows.Next() {
		var it AdminReply
		var uid uint64
		var tax, email, qRej, rej, url sql.NullString
		var r1, r2 sql.NullInt64
		var createdAt time.Time
		if err := rows.Scan(
			&it.InvoiceRequestID, &it.InvoiceNo, &uid, &it.BizType, &it.BizID,
			&it.TotalCents, &it.InvoiceType, &it.Title, &tax, &email,
			&it.ReviewStatus, &it.QueueReviewStatus, &qRej, &r1, &r2, &rej, &url, &createdAt,
		); err != nil {
			return nil, 0, err
		}
		it.UserID = strconv.FormatUint(uid, 10)
		it.CreatedAt = createdAt.UTC()
		if tax.Valid {
			v := tax.String
			it.TaxNo = &v
		}
		if email.Valid {
			v := email.String
			it.Email = &v
		}
		if qRej.Valid {
			v := qRej.String
			it.QueueRejectReason = &v
		}
		if rej.Valid {
			v := rej.String
			it.RejectReason = &v
		}
		if url.Valid {
			v := url.String
			it.InvoiceURL = &v
		}
		if r1.Valid {
			v := strconv.FormatInt(r1.Int64, 10)
			it.FirstReviewerID = &v
		}
		if r2.Valid {
			v := strconv.FormatInt(r2.Int64, 10)
			it.SecondReviewerID = &v
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// DecideAdmin 在事务中执行发票一审/二审批准或驳回并写入审计记录。
func DecideAdmin(ctx context.Context, db *sql.DB, actor audit.Actor, invoiceID uint64, reqID string, d Decision) (string, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	var status string
	var prevURL sql.NullString
	if err := tx.QueryRowContext(
		ctx,
		"SELECT CAST(review_status AS CHAR), invoice_url FROM invoice_request WHERE id = ? AND deleted_at IS NULL FOR UPDATE",
		invoiceID,
	).Scan(&status, &prevURL); err != nil {
		return "", err
	}
	if status != "pending" {
		return "", ErrConflict
	}

	var queueStatus string
	var firstReviewer sql.NullInt64
	var queueURL sql.NullString
	hasQueue := false
	err = tx.QueryRowContext(
		ctx,
		"SELECT CAST(review_status AS CHAR), first_reviewer_id, invoice_url FROM invoice_admin_review WHERE invoice_request_id = ?",
		invoiceID,
	).Scan(&queueStatus, &firstReviewer, &queueURL)
	if err == nil {
		hasQueue = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	var nextStatus string
	if d.Approve {
		if !hasQueue || !firstReviewer.Valid {
			if _, err := tx.ExecContext(
				ctx,
				"INSERT INTO invoice_admin_review (invoice_request_id, review_status, first_reviewer_id, invoice_url) VALUES (?, 'awaiting_second', ?, ?)",
				invoiceID, actor.ID, d.URL,
			); err != nil {
				return "", err
			}
			nextStatus = "awaiting_second"
		} else {
			firstID := uint64(firstReviewer.Int64)
			if firstID == actor.ID || queueStatus != "awaiting_second" || !queueURL.Valid || queueURL.String != d.URL {
				return "", ErrConflict
			}
			okPerm, err := identity.HasFinancePermission(ctx, tx, firstID, rbac.PermInvoiceReview)
			if err != nil {
				return "", err
			}
			if !okPerm {
				return "", ErrConflict
			}
			if _, err := tx.ExecContext(
				ctx,
				"UPDATE invoice_admin_review SET review_status = 'approved', second_reviewer_id = ? WHERE invoice_request_id = ?",
				actor.ID, invoiceID,
			); err != nil {
				return "", err
			}
			if _, err := tx.ExecContext(
				ctx,
				"UPDATE invoice_request SET review_status = 'issued', invoice_url = ?, reviewed_by = ?, reviewed_at = UTC_TIMESTAMP(3) WHERE id = ?",
				d.URL, actor.ID, invoiceID,
			); err != nil {
				return "", err
			}
			nextStatus = "approved"
		}
	} else {
		if hasQueue && queueStatus != "awaiting_second" {
			return "", ErrConflict
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO invoice_admin_review (invoice_request_id, review_status, reject_reason)
			 VALUES (?, 'rejected', ?) AS incoming
			 ON DUPLICATE KEY UPDATE review_status = 'rejected', reject_reason = incoming.reject_reason, invoice_url = NULL`,
			invoiceID, d.Reason,
		); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE invoice_request SET review_status = 'rejected', reviewed_by = ?, reviewed_at = UTC_TIMESTAMP(3), reject_reason = ? WHERE id = ?",
			actor.ID, d.Reason, invoiceID,
		); err != nil {
			return "", err
		}
		nextStatus = "rejected"
	}

	var prevURLVal any
	if prevURL.Valid {
		prevURLVal = prevURL.String
	}
	if err := audit.Append(ctx, tx, actor, audit.Change{
		Module:    "invoice",
		Action:    nextStatus,
		TargetID:  invoiceID,
		RequestID: reqID,
		Before:    map[string]any{"review_status": status, "invoice_url": prevURLVal},
		After:     map[string]any{"invoice_url": d.URL, "reason": d.Reason},
	}); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return nextStatus, nil
}
