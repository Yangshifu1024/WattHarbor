package refund

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/charging/orderscope"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// AdminQueueReply 描述后台退款审核与执行队列列表条目，字段精确对齐历史 JSON 契约。
type AdminQueueReply struct {
	ID                uint64     `json:"id"`
	RefundNo          string     `json:"refund_no"`
	PaymentOrderID    uint64     `json:"payment_order_id"`
	UserID            string     `json:"user_id"` // 十进制用户 ID，浏览器可无损读取。
	BizType           string     `json:"biz_type"`
	BizID             uint64     `json:"biz_id"`
	RefundCents       int64      `json:"refund_cents"`
	InsuranceFeeCents int64      `json:"insurance_fee_cents"`
	Reason            *string    `json:"reason"`
	Status            string     `json:"status"`
	RetryCount        uint32     `json:"retry_count"`
	WechatRefundID    *string    `json:"wechat_refund_id"`
	ClaimedBy         *uint64    `json:"claimed_by"`
	ClaimedAt         *time.Time `json:"claimed_at"`
	CompletedAt       *time.Time `json:"completed_at"`
	FailureReason     *string    `json:"failure_reason"`
	CreatedAt         *time.Time `json:"created_at"`
	UpdatedAt         *time.Time `json:"updated_at"`
	DeletedAt         *time.Time `json:"deleted_at"`
	DeletedBy         *uint64    `json:"deleted_by"`
	ExecutionPolicy   string     `json:"execution_policy"`
	NextAttemptAt     *time.Time `json:"next_attempt_at"`
	RefundRecordID    *uint64    `json:"refund_record_id"`
	SnapshotJSON      *string    `json:"snapshot_json"`
	FirstSigner       *uint64    `json:"first_signer"`
	FirstComment      *string    `json:"first_comment"`
	SecondSigner      *uint64    `json:"second_signer"`
	SecondComment     *string    `json:"second_comment"`
	ApprovedAt        *time.Time `json:"approved_at"`
	CanReview         bool       `json:"-"`
}

// OrderRefundReply 描述订单维度下的只读退款明细条目。
type OrderRefundReply struct {
	RefundNo          string     `json:"refund_no"`
	RefundCents       int64      `json:"refund_cents"`
	InsuranceFeeCents int64      `json:"insurance_fee_cents"`
	Status            string     `json:"status"`
	Reason            *string    `json:"reason"`
	CreatedAt         *time.Time `json:"created_at"`
}

type adminQueueRowEntity struct {
	ID                uint64         `db:"id"`
	RefundNo          string         `db:"refund_no"`
	PaymentOrderID    uint64         `db:"payment_order_id"`
	UserID            uint64         `db:"user_id"`
	BizType           string         `db:"biz_type"`
	BizID             uint64         `db:"biz_id"`
	RefundCents       int64          `db:"refund_cents"`
	InsuranceFeeCents int64          `db:"insurance_fee_cents"`
	Reason            sql.NullString `db:"reason"`
	Status            string         `db:"status"`
	RetryCount        uint32         `db:"retry_count"`
	WechatRefundID    sql.NullString `db:"wechat_refund_id"`
	ClaimedBy         sql.NullInt64  `db:"claimed_by"`
	ClaimedAt         sql.NullTime   `db:"claimed_at"`
	CompletedAt       sql.NullTime   `db:"completed_at"`
	FailureReason     sql.NullString `db:"failure_reason"`
	UpdatedAt         sql.NullTime   `db:"updated_at"`
	DeletedAt         sql.NullTime   `db:"deleted_at"`
	DeletedBy         sql.NullInt64  `db:"deleted_by"`
	ExecutionPolicy   string         `db:"execution_policy"`
	NextAttemptAt     sql.NullTime   `db:"next_attempt_at"`
	RefundRecordID    sql.NullInt64  `db:"refund_record_id"`
	SnapshotJSON      sql.NullString `db:"snapshot_json"`
	FirstSigner       sql.NullInt64  `db:"first_signer"`
	FirstComment      sql.NullString `db:"first_comment"`
	SecondSigner      sql.NullInt64  `db:"second_signer"`
	SecondComment     sql.NullString `db:"second_comment"`
	CreatedAt         sql.NullTime   `db:"created_at"`
	ApprovedAt        sql.NullTime   `db:"approved_at"`
}

type orderRefundRowEntity struct {
	RefundNo          string         `db:"refund_no"`
	RefundCents       int64          `db:"refund_cents"`
	InsuranceFeeCents int64          `db:"insurance_fee_cents"`
	Status            string         `db:"status"`
	Reason            sql.NullString `db:"reason"`
	CreatedAt         sql.NullTime   `db:"created_at"`
}

const refundOrderScopeJoin = "r.biz_type='charge' AND scope_order.id=r.biz_id AND scope_order.payment_order_id=r.payment_order_id AND scope_order.user_id=r.user_id"

// ListAdmin 分页查询后台退款队列及人工审核记录，兼容历史签署字段。
func ListAdmin(ctx context.Context, sqlDB *sql.DB, page paging.Page, status, number, keyword string, reviewerID uint64, ds scope.DataScope) ([]AdminQueueReply, int64, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, 0, err
	}
	q := db.Table("refund_record as r").
		LeftJoin("refund_review as v", "v.refund_record_id", "=", "r.id").
		Select("r.id", "r.refund_no", "r.payment_order_id", "r.user_id", "r.biz_id", "r.refund_cents", "r.insurance_fee_cents", "r.reason",
			"r.retry_count", "r.wechat_refund_id", "r.claimed_by", "r.claimed_at", "r.completed_at", "r.failure_reason",
			"r.updated_at", "r.deleted_at", "r.deleted_by", "r.next_attempt_at", "v.refund_record_id", "v.first_signer",
			"v.first_comment", "v.second_signer", "v.second_comment", "r.created_at", "v.approved_at").
		SelectRaw("CAST(r.biz_type AS CHAR) AS biz_type").
		SelectRaw("CAST(r.status AS CHAR) AS status").
		SelectRaw("CAST(r.execution_policy AS CHAR) AS execution_policy").
		SelectRaw("CAST(v.snapshot_json AS CHAR) AS snapshot_json").
		WhereNull("r.deleted_at")
	q = orderscope.ApplyRelated(q, ds, refundOrderScopeJoin)
	if status != "" {
		q = q.WhereEq("r.status", status)
	}
	if keyword != "" {
		match := paging.LikePattern(keyword)
		q = q.WhereRaw("(r.refund_no LIKE ? ESCAPE '!' OR CAST(r.user_id AS CHAR) LIKE ? ESCAPE '!')", match, match)
	}
	if number != "" {
		q = q.WhereEq("r.refund_no", number)
	}
	totalInt, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	total := int64(totalInt)

	rows, err := q.OrderByDesc("r.id").Limit(int(page.Size)).Offset(int(page.Offset())).Get[adminQueueRowEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	var eligible []string
	if reviewerID != 0 {
		for _, row := range rows {
			if row.Status == "pending" && row.ExecutionPolicy == "manual_review" && !row.ApprovedAt.Valid && !row.SecondSigner.Valid {
				eligible = append(eligible, row.RefundNo)
			}
		}
	}
	creators, err := manualRefundCreatorsCtx(ctx, eligible)
	if err != nil {
		return nil, 0, err
	}
	items := make([]AdminQueueReply, 0, len(rows))
	for _, r := range rows {
		creator := creators[r.RefundNo]
		it := AdminQueueReply{
			ID:                r.ID,
			RefundNo:          r.RefundNo,
			PaymentOrderID:    r.PaymentOrderID,
			UserID:            strconv.FormatUint(r.UserID, 10),
			BizType:           r.BizType,
			BizID:             r.BizID,
			RefundCents:       r.RefundCents,
			InsuranceFeeCents: r.InsuranceFeeCents,
			Reason:            nullStrPtr(r.Reason),
			Status:            r.Status,
			RetryCount:        r.RetryCount,
			WechatRefundID:    nullStrPtr(r.WechatRefundID),
			ClaimedBy:         nullUintPtr(r.ClaimedBy),
			ClaimedAt:         nullTimePtr(r.ClaimedAt),
			CompletedAt:       nullTimePtr(r.CompletedAt),
			FailureReason:     nullStrPtr(r.FailureReason),
			CreatedAt:         nullTimePtr(r.CreatedAt),
			UpdatedAt:         nullTimePtr(r.UpdatedAt),
			DeletedAt:         nullTimePtr(r.DeletedAt),
			DeletedBy:         nullUintPtr(r.DeletedBy),
			ExecutionPolicy:   r.ExecutionPolicy,
			NextAttemptAt:     nullTimePtr(r.NextAttemptAt),
			RefundRecordID:    nullUintPtr(r.RefundRecordID),
			SnapshotJSON:      nullStrPtr(r.SnapshotJSON),
			FirstSigner:       nullUintPtr(r.FirstSigner),
			FirstComment:      nullStrPtr(r.FirstComment),
			SecondSigner:      nullUintPtr(r.SecondSigner),
			SecondComment:     nullStrPtr(r.SecondComment),
			ApprovedAt:        nullTimePtr(r.ApprovedAt),
			CanReview:         creator != 0 && creator != reviewerID,
		}
		items = append(items, it)
	}
	return items, total, nil
}

// manualRefundCreatorsCtx 一次读取当前页可审核申请的发起人。缺失、无效或重复的申请均不开放审核。
func manualRefundCreatorsCtx(ctx context.Context, refundNos []string) (map[string]uint64, error) {
	if len(refundNos) == 0 {
		return nil, nil
	}
	type creatorPayloadEntity struct {
		RefundNo    string `db:"refund_no"`
		PayloadJSON string `db:"payload_json"`
	}
	rows, err := db.Table("manual_refund_request").
		Select("refund_no", "payload_json").
		WhereIn("refund_no", refundNos).
		Get[creatorPayloadEntity](ctx)
	if err != nil {
		return nil, err
	}
	creators := make(map[string]uint64, len(refundNos))
	for _, row := range rows {
		if _, duplicate := creators[row.RefundNo]; duplicate {
			creators[row.RefundNo] = 0
			continue
		}
		creators[row.RefundNo] = manualRefundPayloadCreator(row.PayloadJSON)
	}
	return creators, nil
}

// ListForOrder 查询指定充电订单下的全部关联退款单明细。
func ListForOrder(ctx context.Context, sqlDB *sql.DB, orderID uint64, ds scope.DataScope) ([]OrderRefundReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	if err := orderscope.RequireCtx(ctx, orderID, ds); err != nil {
		return nil, err
	}
	rows, err := db.Table("refund_record").
		Select("refund_no", "refund_cents", "insurance_fee_cents").
		SelectRaw("CAST(status AS CHAR) AS status").
		Select("reason", "created_at").
		WhereEq("biz_type", "charge").
		WhereEq("biz_id", orderID).
		WhereNull("deleted_at").
		OrderByDesc("id").
		Get[orderRefundRowEntity](ctx)
	if err != nil {
		return nil, err
	}

	items := make([]OrderRefundReply, 0, len(rows))
	for _, r := range rows {
		items = append(items, OrderRefundReply{
			RefundNo:          r.RefundNo,
			RefundCents:       r.RefundCents,
			InsuranceFeeCents: r.InsuranceFeeCents,
			Status:            r.Status,
			Reason:            nullStrPtr(r.Reason),
			CreatedAt:         nullTimePtr(r.CreatedAt),
		})
	}
	return items, nil
}

func nullStrPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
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
