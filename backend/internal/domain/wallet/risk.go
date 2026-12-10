package wallet

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

const walletFreqRule = "wallet_refund_frequency"

// RiskAccess 控制风控列表条目中的审核与解冻按钮可见权限。
type RiskAccess struct {
	Review  bool
	Release bool
}

// RiskReply 描述后台钱包退款频次风控队列条目。
type RiskReply struct {
	RequestID        string          `json:"request_id"`
	UserID           string          `json:"user_id"`
	AmountCents      int64           `json:"amount_cents"`
	Reason           *string         `json:"reason"`
	CreatedAt        time.Time       `json:"created_at"`
	ReviewCreatedAt  *time.Time      `json:"review_created_at"`
	ReleaseCreatedAt *time.Time      `json:"release_created_at"`
	FreezeStatus     *string         `json:"freeze_status"`
	FreezeLinked     bool            `json:"freeze_linked"`
	Review           json.RawMessage `json:"review"`
	Release          json.RawMessage `json:"release"`
	CanReview        bool            `json:"can_review"`
	CanRelease       bool            `json:"can_release"`
}

type riskListEntity struct {
	RequestID        string         `db:"request_id"`
	UserID           uint64         `db:"user_id"`
	AmountCents      int64          `db:"amount_cents"`
	Reason           sql.NullString `db:"reason"`
	CreatedAt        time.Time      `db:"created_at"`
	ReviewJSON       sql.NullString `db:"review_json"`
	ReviewCreatedAt  sql.NullTime   `db:"review_created_at"`
	ReleaseJSON      sql.NullString `db:"release_json"`
	ReleaseCreatedAt sql.NullTime   `db:"release_created_at"`
	FreezeStatus     sql.NullString `db:"freeze_status"`
	TriggerRule      sql.NullString `db:"trigger_rule"`
}

type riskAppEntity struct {
	UserID      uint64 `db:"user_id"`
	AmountCents int64  `db:"amount_cents"`
}

type riskReviewEntity struct {
	ActorID      uint64 `db:"actor_id"`
	Approved     bool   `db:"approved"`
	Comment      string `db:"comment"`
	ResponseJSON string `db:"response_json"`
}

type riskReleaseEntity struct {
	ActorID      uint64 `db:"actor_id"`
	Comment      string `db:"comment"`
	ResponseJSON string `db:"response_json"`
}

type riskFreezeEntity struct {
	ID          uint64 `db:"id"`
	UserID      uint64 `db:"user_id"`
	Status      string `db:"status"`
	TriggerRule string `db:"trigger_rule"`
}

// ListRisk 分页读取已触发风控冻结的钱包退款申请。
func ListRisk(ctx context.Context, sqlDB *sql.DB, page paging.Page, reviewed bool, access RiskAccess, keyword string) ([]RiskReply, int64, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, 0, err
	}
	where := " WHERE (v.request_id IS NOT NULL) = ?"
	args := []any{reviewed}
	if keyword != "" {
		where += " AND (r.request_id LIKE ? ESCAPE '!' OR CAST(r.user_id AS CHAR) LIKE ? ESCAPE '!')"
		match := paging.LikePattern(keyword)
		args = append(args, match, match)
	}
	total, err := db.SelectOne[int64](ctx, `SELECT COUNT(*) FROM wallet_refund_request r
		JOIN wallet_risk_freeze_link l ON l.request_id = r.request_id
		LEFT JOIN wallet_risk_review v ON v.request_id = r.request_id`+where, args...)
	if err != nil {
		return nil, 0, err
	}

	rows, err := db.Select[riskListEntity](
		ctx,
		`SELECT r.request_id, r.user_id, r.amount_cents, r.reason, r.created_at,
		 v.response_json AS review_json, v.created_at AS review_created_at,
		 x.response_json AS release_json, x.created_at AS release_created_at,
		 CAST(f.status AS CHAR) AS freeze_status, f.trigger_rule
		 FROM wallet_refund_request r
		 JOIN wallet_risk_freeze_link l ON l.request_id = r.request_id
		 LEFT JOIN wallet_risk_review v ON v.request_id = r.request_id
		 LEFT JOIN wallet_risk_release x ON x.request_id = r.request_id
		 LEFT JOIN risk_freeze_log f ON f.id = l.freeze_id
		 `+where+` ORDER BY r.created_at DESC, r.request_id LIMIT ? OFFSET ?`,
		append(args, page.Size, page.Offset())...,
	)
	if err != nil {
		return nil, 0, err
	}

	items := make([]RiskReply, 0, len(rows))
	for _, r := range rows {
		it := RiskReply{
			RequestID:    r.RequestID,
			UserID:       strconv.FormatUint(r.UserID, 10),
			AmountCents:  r.AmountCents,
			CreatedAt:    r.CreatedAt.UTC(),
			FreezeLinked: true,
			Review:       json.RawMessage("null"),
			Release:      json.RawMessage("null"),
			CanReview:    access.Review && !r.ReviewJSON.Valid,
		}
		if r.Reason.Valid {
			v := r.Reason.String
			it.Reason = &v
		}
		if r.ReviewCreatedAt.Valid {
			t := r.ReviewCreatedAt.Time.UTC()
			it.ReviewCreatedAt = &t
		}
		if r.ReleaseCreatedAt.Valid {
			t := r.ReleaseCreatedAt.Time.UTC()
			it.ReleaseCreatedAt = &t
		}
		if r.FreezeStatus.Valid {
			v := r.FreezeStatus.String
			it.FreezeStatus = &v
		}
		if r.ReviewJSON.Valid && r.ReviewJSON.String != "" {
			it.Review = json.RawMessage(r.ReviewJSON.String)
		}
		if r.ReleaseJSON.Valid && r.ReleaseJSON.String != "" {
			it.Release = json.RawMessage(r.ReleaseJSON.String)
		}
		it.CanRelease = access.Release &&
			r.ReviewJSON.Valid && r.ReviewJSON.String != "" && r.ReviewJSON.String != "null" &&
			(!r.ReleaseJSON.Valid || r.ReleaseJSON.String == "" || r.ReleaseJSON.String == "null") &&
			r.FreezeStatus.Valid && r.FreezeStatus.String == "frozen" &&
			r.TriggerRule.Valid && r.TriggerRule.String == walletFreqRule
		items = append(items, it)
	}
	return items, total, nil
}

// ReviewRisk 审批或驳回钱包频次风控申请；批准时按序持锁并预占原充值退款额度。
func ReviewRisk(ctx context.Context, sqlDB *sql.DB, actor audit.Actor, reqID string, approved bool, comment string) (json.RawMessage, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (json.RawMessage, error) {
		app, w, err := lockRiskApplicationCtx(ctx, reqID, approved)
		if err != nil {
			return nil, err
		}
		prev, err := db.Table("wallet_risk_review").
			Select("actor_id", "approved", "comment", "response_json").
			WhereEq("request_id", reqID).
			First[riskReviewEntity](ctx)
		if err == nil {
			if prev.ActorID != actor.ID || prev.Approved != approved || prev.Comment != comment {
				return nil, ErrRefundConflict
			}
			return json.RawMessage(prev.ResponseJSON), nil
		}
		if !db.IsNotFound(err) {
			return nil, err
		}

		linked, err := db.SelectOne[bool](
			ctx,
			`SELECT EXISTS (SELECT 1 FROM wallet_risk_freeze_link l
			 JOIN risk_freeze_log f ON f.id = l.freeze_id
			 WHERE l.request_id = ? AND f.user_id = ? AND f.trigger_rule = ?)`,
			reqID, app.UserID, walletFreqRule,
		)
		if err != nil {
			return nil, err
		}
		if !linked {
			return nil, ErrRefundConflict
		}
		if approved {
			if err := ReserveRefundSourcesCtx(ctx, w, reqID, app.AmountCents, "wallet risk approved"); err != nil {
				return nil, err
			}
		}

		replyObj := map[string]any{
			"actor_id": strconv.FormatUint(actor.ID, 10),
			"approved": approved,
			"comment":  comment,
		}
		replyBytes, err := json.Marshal(replyObj)
		if err != nil {
			return nil, err
		}
		if err := db.Table("wallet_risk_review").Insert(ctx, db.Values{
			"request_id":    reqID,
			"actor_id":      actor.ID,
			"approved":      approved,
			"comment":       comment,
			"response_json": string(replyBytes),
		}); err != nil {
			return nil, err
		}
		if err := audit.AppendCtx(ctx, actor, audit.Change{
			Module:    "wallet_risk",
			Action:    "review",
			TargetID:  app.UserID,
			RequestID: reqID,
			Before:    nil,
			After:     map[string]any{"request_id": reqID, "review": replyObj},
		}); err != nil {
			return nil, err
		}
		return json.RawMessage(replyBytes), nil
	})
}

// ReleaseRisk 解除本申请关联的频次风控冻结，仅在无其他在途冻结且用户启用时恢复钱包为 active。
func ReleaseRisk(ctx context.Context, sqlDB *sql.DB, actor audit.Actor, reqID, comment string) (json.RawMessage, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (json.RawMessage, error) {
		app, w, err := lockRiskApplicationCtx(ctx, reqID, true)
		if err != nil {
			return nil, err
		}
		prev, err := db.Table("wallet_risk_release").
			Select("actor_id", "comment", "response_json").
			WhereEq("request_id", reqID).
			First[riskReleaseEntity](ctx)
		if err == nil {
			if prev.ActorID != actor.ID || prev.Comment != comment {
				return nil, ErrRefundConflict
			}
			return json.RawMessage(prev.ResponseJSON), nil
		}
		if !db.IsNotFound(err) {
			return nil, err
		}

		reviewed, err := db.Table("wallet_risk_review").WhereEq("request_id", reqID).Exists(ctx)
		if err != nil {
			return nil, err
		}
		if !reviewed {
			return nil, ErrRefundConflict
		}
		// 先按关联表定位 freeze_id 再单独 FOR UPDATE 锁定 risk_freeze_log，保持与原 FOR UPDATE OF f 一致的锁范围。
		freezeID, err := db.Table("wallet_risk_freeze_link").
			WhereEq("request_id", reqID).
			Value[uint64](ctx, "freeze_id")
		if err != nil {
			return nil, err
		}
		fz, err := db.Table("risk_freeze_log").
			Select("id", "user_id", "trigger_rule").
			SelectRaw("CAST(status AS CHAR) AS status").
			WhereEq("id", freezeID).
			LockForUpdate().
			First[riskFreezeEntity](ctx)
		if err != nil {
			return nil, err
		}
		if fz.UserID != app.UserID || fz.Status != "frozen" || fz.TriggerRule != walletFreqRule {
			return nil, ErrRefundConflict
		}
		if _, err := db.Table("risk_freeze_log").WhereEq("id", fz.ID).Update(ctx, db.Values{
			"status":      "unfrozen",
			"unfreeze_at": db.Raw("UTC_TIMESTAMP(3)"),
		}); err != nil {
			return nil, err
		}

		_, otherErr := db.Table("risk_freeze_log").
			Select("id").
			WhereEq("user_id", app.UserID).
			WhereEq("status", "frozen").
			LockForUpdate().
			First[uint64](ctx)
		if otherErr != nil && !db.IsNotFound(otherErr) {
			return nil, otherErr
		}
		hasOtherFrozen := otherErr == nil

		userStatus, err := db.Table("user").
			SelectRaw("CAST(status AS CHAR) AS status").
			WhereEq("id", app.UserID).
			WhereNull("deleted_at").
			Value[string](ctx, "status")
		if err != nil {
			return nil, err
		}
		active := !hasOtherFrozen && userStatus == "active"
		if active {
			if _, err := db.Table("wallet_account").WhereEq("id", w.ID).Update(ctx, db.Values{
				"status":  "active",
				"version": db.Raw("version + 1"),
			}); err != nil {
				return nil, err
			}
		}

		replyObj := map[string]any{
			"actor_id":      strconv.FormatUint(actor.ID, 10),
			"comment":       comment,
			"wallet_active": active,
		}
		replyBytes, err := json.Marshal(replyObj)
		if err != nil {
			return nil, err
		}
		if err := db.Table("wallet_risk_release").Insert(ctx, db.Values{
			"request_id":    reqID,
			"actor_id":      actor.ID,
			"comment":       comment,
			"response_json": string(replyBytes),
		}); err != nil {
			return nil, err
		}
		if err := audit.AppendCtx(ctx, actor, audit.Change{
			Module:    "wallet_risk",
			Action:    "release",
			TargetID:  app.UserID,
			RequestID: reqID,
			Before:    nil,
			After:     map[string]any{"request_id": reqID, "release": replyObj},
		}); err != nil {
			return nil, err
		}
		return json.RawMessage(replyBytes), nil
	})
}

func lockRiskApplicationCtx(ctx context.Context, reqID string, lockWallet bool) (riskAppEntity, *LockedWallet, error) {
	q := db.Table("wallet_refund_request").WhereEq("request_id", reqID)
	var w *LockedWallet
	if lockWallet {
		// 和退款申请一样先锁钱包，随后校验锁定申请仍归属该钱包。
		userID, err := q.Value[uint64](ctx, "user_id")
		if err != nil {
			return riskAppEntity{}, nil, err
		}
		w, err = LockCtx(ctx, userID)
		if err != nil {
			return riskAppEntity{}, nil, err
		}
	}
	app, err := q.Select("user_id", "amount_cents").LockForUpdate().First[riskAppEntity](ctx)
	if err == nil && w != nil && app.UserID != w.UserID {
		return riskAppEntity{}, nil, ErrRefundConflict
	}
	return app, w, err
}
