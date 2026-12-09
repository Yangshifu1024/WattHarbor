package refund

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"wattharbor/internal/kit/paging"
)

// AdminQueueReply 描述后台退款审核与执行队列列表条目，字段精确对齐历史 JSON 契约。
type AdminQueueReply struct {
	ID              uint64     `json:"id"`
	RefundNo        string     `json:"refund_no"`
	PaymentOrderID  uint64     `json:"payment_order_id"`
	UserID          uint64     `json:"user_id"`
	BizType         string     `json:"biz_type"`
	BizID           uint64     `json:"biz_id"`
	RefundCents     int64      `json:"refund_cents"`
	Reason          *string    `json:"reason"`
	Status          string     `json:"status"`
	RetryCount      uint32     `json:"retry_count"`
	WechatRefundID  *string    `json:"wechat_refund_id"`
	ClaimedBy       *uint64    `json:"claimed_by"`
	ClaimedAt       *time.Time `json:"claimed_at"`
	CompletedAt     *time.Time `json:"completed_at"`
	FailureReason   *string    `json:"failure_reason"`
	CreatedMonth    time.Time  `json:"created_month"`
	CreatedAt       *time.Time `json:"created_at"`
	UpdatedAt       *time.Time `json:"updated_at"`
	DeletedAt       *time.Time `json:"deleted_at"`
	DeletedBy       *uint64    `json:"deleted_by"`
	ExecutionPolicy string     `json:"execution_policy"`
	NextAttemptAt   *time.Time `json:"next_attempt_at"`
	RefundRecordID  *uint64    `json:"refund_record_id"`
	SnapshotJSON    *string    `json:"snapshot_json"`
	FirstSigner     *uint64    `json:"first_signer"`
	FirstComment    *string    `json:"first_comment"`
	SecondSigner    *uint64    `json:"second_signer"`
	SecondComment   *string    `json:"second_comment"`
	ApprovedAt      *time.Time `json:"approved_at"`
}

// OrderRefundReply 描述订单维度下的只读退款明细条目。
type OrderRefundReply struct {
	RefundNo    string     `json:"refund_no"`
	RefundCents int64      `json:"refund_cents"`
	Status      string     `json:"status"`
	Reason      *string    `json:"reason"`
	CreatedAt   *time.Time `json:"created_at"`
}

// ListAdmin 分页查询后台退款队列及双签审核附表状态。
func ListAdmin(ctx context.Context, db *sql.DB, page paging.Page, status, number string) ([]AdminQueueReply, int64, error) {
	where := " FROM refund_record r LEFT JOIN refund_review v ON v.refund_record_id = r.id WHERE r.deleted_at IS NULL"
	var args []any
	if status != "" {
		where += " AND r.status = ?"
		args = append(args, status)
	}
	if number != "" {
		where += " AND r.refund_no = ?"
		args = append(args, number)
	}
	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := db.QueryContext(
		ctx,
		`SELECT r.id, r.refund_no, r.payment_order_id, r.user_id, CAST(r.biz_type AS CHAR) AS biz_type,
		 r.biz_id, r.refund_cents, r.reason, CAST(r.status AS CHAR) AS status, r.retry_count, r.wechat_refund_id,
		 r.claimed_by, r.claimed_at, r.completed_at, r.failure_reason, r.created_month, r.updated_at, r.deleted_at,
		 r.deleted_by, CAST(r.execution_policy AS CHAR) AS execution_policy, r.next_attempt_at,
		 v.refund_record_id, CAST(v.snapshot_json AS CHAR) AS snapshot_json, v.first_signer, v.first_comment,
		 v.second_signer, v.second_comment, v.created_at, v.approved_at`+
			where+` ORDER BY r.id DESC LIMIT ? OFFSET ?`,
		append(slices.Clone(args), page.Size, page.Offset())...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]AdminQueueReply, 0)
	for rows.Next() {
		var it AdminQueueReply
		var reason, wxRef, failReason, snapJSON, c1, c2 sql.NullString
		var claimedBy, delBy, revRecID, s1, s2 sql.NullInt64
		var claimedAt, compAt, createdAt, updAt, delAt, nextAt, appAt sql.NullTime
		var createdMonth time.Time
		if err := rows.Scan(
			&it.ID, &it.RefundNo, &it.PaymentOrderID, &it.UserID, &it.BizType,
			&it.BizID, &it.RefundCents, &reason, &it.Status, &it.RetryCount, &wxRef,
			&claimedBy, &claimedAt, &compAt, &failReason, &createdMonth, &updAt, &delAt,
			&delBy, &it.ExecutionPolicy, &nextAt,
			&revRecID, &snapJSON, &s1, &c1, &s2, &c2, &createdAt, &appAt,
		); err != nil {
			return nil, 0, err
		}
		it.CreatedMonth = createdMonth.UTC()
		if reason.Valid {
			v := reason.String
			it.Reason = &v
		}
		if wxRef.Valid {
			v := wxRef.String
			it.WechatRefundID = &v
		}
		if failReason.Valid {
			v := failReason.String
			it.FailureReason = &v
		}
		if snapJSON.Valid {
			v := snapJSON.String
			it.SnapshotJSON = &v
		}
		if c1.Valid {
			v := c1.String
			it.FirstComment = &v
		}
		if c2.Valid {
			v := c2.String
			it.SecondComment = &v
		}
		it.ClaimedBy = nullUintPtr(claimedBy)
		it.DeletedBy = nullUintPtr(delBy)
		it.RefundRecordID = nullUintPtr(revRecID)
		it.FirstSigner = nullUintPtr(s1)
		it.SecondSigner = nullUintPtr(s2)
		it.ClaimedAt = nullTimePtr(claimedAt)
		it.CompletedAt = nullTimePtr(compAt)
		it.CreatedAt = nullTimePtr(createdAt)
		it.UpdatedAt = nullTimePtr(updAt)
		it.DeletedAt = nullTimePtr(delAt)
		it.NextAttemptAt = nullTimePtr(nextAt)
		it.ApprovedAt = nullTimePtr(appAt)
		items = append(items, it)
	}
	return items, total, rows.Err()
}

// ListForOrder 查询指定充电订单下的全部关联退款单明细。
func ListForOrder(ctx context.Context, db *sql.DB, orderID uint64) ([]OrderRefundReply, error) {
	var hit uint64
	if err := db.QueryRowContext(ctx, "SELECT id FROM charge_order WHERE id = ? AND deleted_at IS NULL LIMIT 1", orderID).Scan(&hit); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(
		ctx,
		"SELECT refund_no, refund_cents, CAST(status AS CHAR) AS status, reason, created_at FROM refund_record WHERE biz_type = 'charge' AND biz_id = ? AND deleted_at IS NULL ORDER BY id DESC",
		orderID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]OrderRefundReply, 0)
	for rows.Next() {
		var it OrderRefundReply
		var reason sql.NullString
		var createdAt sql.NullTime
		if err := rows.Scan(&it.RefundNo, &it.RefundCents, &it.Status, &reason, &createdAt); err != nil {
			return nil, err
		}
		if reason.Valid {
			v := reason.String
			it.Reason = &v
		}
		it.CreatedAt = nullTimePtr(createdAt)
		items = append(items, it)
	}
	return items, rows.Err()
}

func nullUintPtr(v sql.NullInt64) *uint64 {
	if !v.Valid {
		return nil
	}
	u := uint64(v.Int64)
	return &u
}

func nullTimePtr(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	t := v.Time.UTC()
	return &t
}
