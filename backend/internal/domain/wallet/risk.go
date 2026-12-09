package wallet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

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

// ListRisk 分页读取已触发风控冻结的钱包退款申请。
func ListRisk(ctx context.Context, db *sql.DB, page paging.Page, reviewed bool, access RiskAccess) ([]RiskReply, int64, error) {
	var total int64
	if err := db.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM wallet_refund_request r
		 JOIN wallet_risk_freeze_link l ON l.request_id = r.request_id
		 LEFT JOIN wallet_risk_review v ON v.request_id = r.request_id
		 WHERE (v.request_id IS NOT NULL) = ?`,
		reviewed,
	).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := db.QueryContext(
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
		 WHERE (v.request_id IS NOT NULL) = ?
		 ORDER BY r.created_at DESC, r.request_id LIMIT ? OFFSET ?`,
		reviewed, page.Size, page.Offset(),
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]RiskReply, 0)
	for rows.Next() {
		var it RiskReply
		var uid uint64
		var reason, revJSON, relJSON, fStatus, trig sql.NullString
		var revAt, relAt sql.NullTime
		var createdAt time.Time
		if err := rows.Scan(
			&it.RequestID, &uid, &it.AmountCents, &reason, &createdAt,
			&revJSON, &revAt, &relJSON, &relAt, &fStatus, &trig,
		); err != nil {
			return nil, 0, err
		}
		it.UserID = strconv.FormatUint(uid, 10)
		it.CreatedAt = createdAt.UTC()
		it.FreezeLinked = true
		if reason.Valid {
			v := reason.String
			it.Reason = &v
		}
		if revAt.Valid {
			t := revAt.Time.UTC()
			it.ReviewCreatedAt = &t
		}
		if relAt.Valid {
			t := relAt.Time.UTC()
			it.ReleaseCreatedAt = &t
		}
		if fStatus.Valid {
			v := fStatus.String
			it.FreezeStatus = &v
		}
		if revJSON.Valid && revJSON.String != "" {
			it.Review = json.RawMessage(revJSON.String)
		} else {
			it.Review = json.RawMessage("null")
		}
		if relJSON.Valid && relJSON.String != "" {
			it.Release = json.RawMessage(relJSON.String)
		} else {
			it.Release = json.RawMessage("null")
		}
		it.CanReview = access.Review
		it.CanRelease = access.Release &&
			revJSON.Valid && revJSON.String != "" && revJSON.String != "null" &&
			(!relJSON.Valid || relJSON.String == "" || relJSON.String == "null") &&
			fStatus.Valid && fStatus.String == "frozen" &&
			trig.Valid && trig.String == walletFreqRule
		items = append(items, it)
	}
	return items, total, rows.Err()
}

// ReviewRisk 审批或驳回钱包频次风控申请；批准时按序持锁并预占原充值退款额度。
func ReviewRisk(ctx context.Context, db *sql.DB, actor audit.Actor, reqID string, approved bool, comment string) (json.RawMessage, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	userID, cents, err := lockRiskApplication(ctx, tx, reqID)
	if err != nil {
		return nil, err
	}
	var prevActor uint64
	var prevApproved bool
	var prevComment, prevResp string
	err = tx.QueryRowContext(
		ctx,
		"SELECT actor_id, approved, comment, response_json FROM wallet_risk_review WHERE request_id = ?",
		reqID,
	).Scan(&prevActor, &prevApproved, &prevComment, &prevResp)
	if err == nil {
		if prevActor != actor.ID || prevApproved != approved || prevComment != comment {
			return nil, ErrRefundConflict
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return json.RawMessage(prevResp), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	var linked bool
	if err := tx.QueryRowContext(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM wallet_risk_freeze_link l
		 JOIN risk_freeze_log f ON f.id = l.freeze_id
		 WHERE l.request_id = ? AND f.user_id = ? AND f.trigger_rule = ?)`,
		reqID, userID, walletFreqRule,
	).Scan(&linked); err != nil {
		return nil, err
	}
	if !linked {
		return nil, ErrRefundConflict
	}
	if approved {
		w, err := Lock(ctx, tx, userID)
		if err != nil {
			return nil, err
		}
		if err := ReserveRefundSources(ctx, tx, w, reqID, cents, "wallet risk approved"); err != nil {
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
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO wallet_risk_review (request_id, actor_id, approved, comment, response_json) VALUES (?, ?, ?, ?, ?)",
		reqID, actor.ID, approved, comment, string(replyBytes),
	); err != nil {
		return nil, err
	}
	if err := audit.Append(ctx, tx, actor, audit.Change{
		Module:    "wallet_risk",
		Action:    "review",
		TargetID:  userID,
		RequestID: reqID,
		Before:    nil,
		After:     map[string]any{"request_id": reqID, "review": replyObj},
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return json.RawMessage(replyBytes), nil
}

// ReleaseRisk 解除本申请关联的频次风控冻结，仅在无其他在途冻结且用户启用时恢复钱包为 active。
func ReleaseRisk(ctx context.Context, db *sql.DB, actor audit.Actor, reqID, comment string) (json.RawMessage, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	userID, _, err := lockRiskApplication(ctx, tx, reqID)
	if err != nil {
		return nil, err
	}
	var prevActor uint64
	var prevComment, prevResp string
	err = tx.QueryRowContext(
		ctx,
		"SELECT actor_id, comment, response_json FROM wallet_risk_release WHERE request_id = ?",
		reqID,
	).Scan(&prevActor, &prevComment, &prevResp)
	if err == nil {
		if prevActor != actor.ID || prevComment != comment {
			return nil, ErrRefundConflict
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return json.RawMessage(prevResp), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	var reviewed bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM wallet_risk_review WHERE request_id = ?)", reqID).Scan(&reviewed); err != nil {
		return nil, err
	}
	if !reviewed {
		return nil, ErrRefundConflict
	}
	w, err := Lock(ctx, tx, userID)
	if err != nil {
		return nil, err
	}
	var freezeID, owner uint64
	var status, trigger string
	if err := tx.QueryRowContext(
		ctx,
		`SELECT f.id, f.user_id, CAST(f.status AS CHAR), f.trigger_rule
		 FROM risk_freeze_log f JOIN wallet_risk_freeze_link l ON l.freeze_id = f.id
		 WHERE l.request_id = ? FOR UPDATE OF f`,
		reqID,
	).Scan(&freezeID, &owner, &status, &trigger); err != nil {
		return nil, err
	}
	if owner != userID || status != "frozen" || trigger != walletFreqRule {
		return nil, ErrRefundConflict
	}
	if _, err := tx.ExecContext(ctx, "UPDATE risk_freeze_log SET status = 'unfrozen', unfreeze_at = UTC_TIMESTAMP(3) WHERE id = ?", freezeID); err != nil {
		return nil, err
	}
	var remID uint64
	hasOtherFrozen := !errors.Is(tx.QueryRowContext(
		ctx,
		"SELECT id FROM risk_freeze_log WHERE user_id = ? AND status = 'frozen' LIMIT 1 FOR UPDATE",
		userID,
	).Scan(&remID), sql.ErrNoRows)

	var userStatus string
	if err := tx.QueryRowContext(ctx, "SELECT CAST(status AS CHAR) FROM `user` WHERE id = ? AND deleted_at IS NULL", userID).Scan(&userStatus); err != nil {
		return nil, err
	}
	active := !hasOtherFrozen && userStatus == "active"
	if active {
		if _, err := tx.ExecContext(ctx, "UPDATE wallet_account SET status = 'active', version = version + 1 WHERE id = ?", w.ID); err != nil {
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
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO wallet_risk_release (request_id, actor_id, comment, response_json) VALUES (?, ?, ?, ?)",
		reqID, actor.ID, comment, string(replyBytes),
	); err != nil {
		return nil, err
	}
	if err := audit.Append(ctx, tx, actor, audit.Change{
		Module:    "wallet_risk",
		Action:    "release",
		TargetID:  userID,
		RequestID: reqID,
		Before:    nil,
		After:     map[string]any{"request_id": reqID, "release": replyObj},
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return json.RawMessage(replyBytes), nil
}

func lockRiskApplication(ctx context.Context, tx *sql.Tx, reqID string) (uint64, int64, error) {
	var userID uint64
	var cents int64
	err := tx.QueryRowContext(
		ctx,
		"SELECT user_id, amount_cents FROM wallet_refund_request WHERE request_id = ? FOR UPDATE",
		reqID,
	).Scan(&userID, &cents)
	return userID, cents, err
}
