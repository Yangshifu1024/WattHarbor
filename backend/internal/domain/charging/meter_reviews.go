package charging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/paging"
)

// ErrFirstReviewerInvalid 表示首次提交计量提案的人员或权限已失效，须拒绝重提。
var ErrFirstReviewerInvalid = errors.New("首次核实人的账号或权限已失效")

// Proposal 描述财务发起首次计量分段核实提案的请求体。
type Proposal struct {
	RequestID        string                 `json:"request_id"`
	Reason           string                 `json:"reason"`
	ProposedSegments []pricing.MeterSegment `json:"segments"`
}

// Valid 校验提案 UUID、原因及 1..=10080 条分段范围。
func (p Proposal) Valid() bool {
	if _, err := uuid.Parse(p.RequestID); err != nil {
		return false
	}
	return validReviewText(p.Reason, 500) && len(p.ProposedSegments) >= 1 && len(p.ProposedSegments) <= 10_080
}

// Decision 描述第二位财务人员审核计量提案的决定载荷。
type Decision struct {
	ReviewID uint64 `json:"review_id"`
	Approve  *bool  `json:"approve"`
	Reason   string `json:"reason"`
}

// Valid 校验审核目标 ID 及拒绝时必填的原因。
func (d Decision) Valid() bool {
	if d.ReviewID == 0 || d.Approve == nil {
		return false
	}
	return *d.Approve || validReviewText(d.Reason, 500)
}

// ManualAmount 描述人工直定最终结算电费/服务费的请求体。
type ManualAmount struct {
	ChargeOrderID uint64 `json:"charge_order_id"`
	RequestID     string `json:"request_id"`
	ActorID       uint64 `json:"actor_id"`
	ElectricCents int64  `json:"electric_cents"`
	ServiceCents  int64  `json:"service_cents"`
	Reason        string `json:"reason"`
}

// Valid 校验人工直定金额的非负上下限、UUID 及依据原因。
func (a ManualAmount) Valid() bool {
	if _, err := uuid.Parse(a.RequestID); err != nil {
		return false
	}
	return validReviewText(a.Reason, 1000) &&
		a.ElectricCents >= 0 && a.ElectricCents <= 1_000_000 &&
		a.ServiceCents >= 0 && a.ServiceCents <= 1_000_000
}

func validReviewText(text string, maxRunes int) bool {
	t := strings.TrimSpace(text)
	return t != "" && utf8.RuneCountInString(t) <= maxRunes
}

// Review 描述计量复核工单详情。
type Review struct {
	ID               uint64          `json:"id"`
	RequestID        string          `json:"request_id"`
	ChargeOrderID    uint64          `json:"charge_order_id"`
	Original         json.RawMessage `json:"original"`
	Corrected        json.RawMessage `json:"corrected"`
	Reason           string          `json:"reason"`
	Status           string          `json:"status"`
	FirstReviewerID  uint64          `json:"first_reviewer_id"`
	SecondReviewerID *uint64         `json:"second_reviewer_id"`
	RejectReason     *string         `json:"reject_reason"`
	CreatedAt        time.Time       `json:"created_at"`
	ReviewedAt       *time.Time      `json:"reviewed_at"`
}

// MeterReviewJob 描述需人工核实计量的任务主记录及关联审核历史。
type MeterReviewJob struct {
	ChargeOrderID uint64          `json:"charge_order_id"`
	OrderNo       string          `json:"order_no"`
	Reason        string          `json:"reason"`
	Status        string          `json:"status"`
	Source        json.RawMessage `json:"source"`
	CreatedAt     time.Time       `json:"created_at"`
	Reviews       []Review        `json:"reviews"`
}

const selectReviewCols = `SELECT id, request_id, charge_order_id, original_json, corrected_json, reason,
	CAST(status AS CHAR) AS status, first_reviewer_id, second_reviewer_id, reject_reason, created_at, reviewed_at
	FROM charge_meter_review`

func scanReview(scanner interface{ Scan(...any) error }) (Review, error) {
	var r Review
	var origRaw, corrRaw []byte
	var sec sql.NullInt64
	var rej sql.NullString
	var revAt sql.NullTime
	if err := scanner.Scan(
		&r.ID, &r.RequestID, &r.ChargeOrderID, &origRaw, &corrRaw, &r.Reason,
		&r.Status, &r.FirstReviewerID, &sec, &rej, &r.CreatedAt, &revAt,
	); err != nil {
		return Review{}, err
	}
	r.Original = json.RawMessage(origRaw)
	r.Corrected = json.RawMessage(corrRaw)
	r.CreatedAt = r.CreatedAt.UTC()
	if sec.Valid {
		v := uint64(sec.Int64)
		r.SecondReviewerID = &v
	}
	if rej.Valid {
		v := rej.String
		r.RejectReason = &v
	}
	if revAt.Valid {
		t := revAt.Time.UTC()
		r.ReviewedAt = &t
	}
	return r, nil
}

// ListMeterReviews 分页查询人工计量核实任务清单及各自审核历史。
func ListMeterReviews(ctx context.Context, db *sql.DB, page paging.Page, status, keyword string) ([]MeterReviewJob, int64, error) {
	where := " WHERE 1=1"
	var args []any
	if status != "" {
		where += " AND status = ?"
		args = append(args, status)
	}
	if keyword != "" {
		where += " AND order_no LIKE ? ESCAPE '!'"
		args = append(args, paging.LikePattern(keyword))
	}

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM manual_fee_review"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	queryArgs := append(append([]any{}, args...), page.Size, page.Offset())
	rows, err := db.QueryContext(
		ctx,
		`SELECT charge_order_id, order_no, reason, CAST(status AS CHAR) AS status, source_json, created_at
		 FROM manual_fee_review`+where+` ORDER BY id DESC LIMIT ? OFFSET ?`,
		queryArgs...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]MeterReviewJob, 0)
	orderIDs := make([]uint64, 0)
	for rows.Next() {
		var j MeterReviewJob
		var srcRaw sql.NullString
		if err := rows.Scan(&j.ChargeOrderID, &j.OrderNo, &j.Reason, &j.Status, &srcRaw, &j.CreatedAt); err != nil {
			return nil, 0, err
		}
		j.CreatedAt = j.CreatedAt.UTC()
		j.Reviews = make([]Review, 0)
		if srcRaw.Valid {
			j.Source = normalizeSourceUserID([]byte(srcRaw.String))
		} else {
			j.Source = json.RawMessage("null")
		}
		items = append(items, j)
		orderIDs = append(orderIDs, j.ChargeOrderID)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(orderIDs) == 0 {
		return items, total, nil
	}

	placeholders := strings.Repeat("?,", len(orderIDs))
	placeholders = placeholders[:len(placeholders)-1]
	rArgs := make([]any, len(orderIDs))
	for i, id := range orderIDs {
		rArgs[i] = id
	}
	rRows, err := db.QueryContext(
		ctx,
		fmt.Sprintf("%s WHERE charge_order_id IN (%s) ORDER BY id DESC", selectReviewCols, placeholders),
		rArgs...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rRows.Close() }()

	byOrder := make(map[uint64][]Review)
	for rRows.Next() {
		rv, err := scanReview(rRows)
		if err != nil {
			return nil, 0, err
		}
		byOrder[rv.ChargeOrderID] = append(byOrder[rv.ChargeOrderID], rv)
	}
	if err := rRows.Err(); err != nil {
		return nil, 0, err
	}
	for i := range items {
		if revs, ok := byOrder[items[i].ChargeOrderID]; ok {
			items[i].Reviews = revs
		}
	}
	return items, total, nil
}

func normalizeSourceUserID(raw []byte) json.RawMessage {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return json.RawMessage(raw)
	}
	if idFloat, ok := m["user_id"].(float64); ok && idFloat >= 0 {
		m["user_id"] = strconv.FormatUint(uint64(idFloat), 10)
		if b, err := json.Marshal(m); err == nil {
			return json.RawMessage(b)
		}
	}
	return json.RawMessage(raw)
}

func lockBillingJobStatus(ctx context.Context, tx *sql.Tx, orderID uint64) (string, error) {
	var status string
	err := tx.QueryRowContext(
		ctx,
		"SELECT CAST(status AS CHAR) FROM charge_billing_job WHERE charge_order_id = ? FOR UPDATE",
		orderID,
	).Scan(&status)
	return status, err
}

// ProposeMeterReview 创建人工计量修正提案；同一 request_id 与输入幂等返回 created=false。
func ProposeMeterReview(ctx context.Context, tx *sql.Tx, orderID, actorID uint64, input Proposal) (Review, bool, error) {
	jobStatus, err := lockBillingJobStatus(ctx, tx, orderID)
	if err != nil {
		return Review{}, false, err
	}
	var prev Review
	var prevErr error
	prev, prevErr = scanReview(tx.QueryRowContext(ctx, selectReviewCols+" WHERE request_id = ? FOR UPDATE", input.RequestID))
	if prevErr != nil && !errors.Is(prevErr, sql.ErrNoRows) {
		return Review{}, false, prevErr
	}
	if prevErr == nil {
		var corr struct {
			Meter pricing.Meter `json:"meter"`
		}
		if json.Unmarshal(prev.Corrected, &corr) != nil {
			return Review{}, false, ErrConflict
		}
		inSegRaw, _ := json.Marshal(input.ProposedSegments)
		prevSegRaw, _ := json.Marshal(corr.Meter.Segments)
		if prev.ChargeOrderID != orderID || prev.FirstReviewerID != actorID || prev.Reason != input.Reason || !equalJSONValues(inSegRaw, prevSegRaw) {
			return Review{}, false, ErrConflict
		}
		return prev, false, nil
	}
	if jobStatus != "manual_review" {
		return Review{}, false, ErrConflict
	}

	var activeID uint64
	actErr := tx.QueryRowContext(
		ctx,
		`SELECT id FROM charge_meter_review WHERE charge_order_id = ?
		 AND status IN ('awaiting_second', 'approved') LIMIT 1 FOR UPDATE`,
		orderID,
	).Scan(&activeID)
	if actErr != nil && !errors.Is(actErr, sql.ErrNoRows) {
		return Review{}, false, actErr
	}
	if actErr == nil {
		return Review{}, false, ErrConflict
	}

	src, err := ReadOriginalSource(ctx, tx, orderID)
	if err != nil {
		return Review{}, false, err
	}
	origRaw, err := json.Marshal(src)
	if err != nil {
		return Review{}, false, err
	}
	src.Meter.Segments = input.ProposedSegments
	if err := src.ValidateReview(); err != nil {
		return Review{}, false, err
	}
	corrRaw, err := json.Marshal(src)
	if err != nil {
		return Review{}, false, err
	}
	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_meter_review (request_id, charge_order_id, original_json, corrected_json, reason, status, first_reviewer_id)
		 VALUES (?, ?, ?, ?, ?, 'awaiting_second', ?)`,
		input.RequestID, orderID, string(origRaw), string(corrRaw), input.Reason, actorID,
	)
	if err != nil {
		return Review{}, false, err
	}
	newID, err := res.LastInsertId()
	if err != nil {
		return Review{}, false, err
	}
	rv, err := scanReview(tx.QueryRowContext(ctx, selectReviewCols+" WHERE id = ? AND charge_order_id = ? FOR UPDATE", uint64(newID), orderID))
	return rv, true, err
}

// DecideMeterReview 完成双人计量核实终审，批准时将计费任务重新入队。
func DecideMeterReview(ctx context.Context, tx *sql.Tx, orderID, actorID uint64, input Decision) (*Review, error) {
	if input.Approve == nil {
		return nil, ErrConflict
	}
	approve := *input.Approve
	jobStatus, err := lockBillingJobStatus(ctx, tx, orderID)
	if err != nil {
		return nil, err
	}
	rv, err := scanReview(tx.QueryRowContext(ctx, selectReviewCols+" WHERE id = ? AND charge_order_id = ? FOR UPDATE", input.ReviewID, orderID))
	if err != nil {
		return nil, err
	}
	if approve {
		ok, pErr := identity.HasFinancePermission(ctx, tx, rv.FirstReviewerID, rbac.PermBillingMeterReview)
		if pErr != nil {
			return nil, pErr
		}
		if !ok {
			return nil, ErrFirstReviewerInvalid
		}
	}
	target := "rejected"
	if approve {
		target = "approved"
	}
	if rv.Status == target && rv.SecondReviewerID != nil && *rv.SecondReviewerID == actorID {
		if !approve && (rv.RejectReason == nil || *rv.RejectReason != input.Reason) {
			return nil, ErrConflict
		}
		return nil, nil
	}
	if jobStatus != "manual_review" || rv.Status != "awaiting_second" || rv.FirstReviewerID == actorID {
		return nil, ErrConflict
	}
	if approve {
		cur, err := ReadOriginalSource(ctx, tx, orderID)
		if err != nil {
			return nil, err
		}
		curOrigRaw, err := json.Marshal(cur)
		if err != nil {
			return nil, err
		}
		if !equalJSONValues(curOrigRaw, rv.Original) {
			return nil, ErrConflict
		}
		var corr struct {
			Meter pricing.Meter `json:"meter"`
		}
		if json.Unmarshal(rv.Corrected, &corr) != nil {
			return nil, ErrConflict
		}
		cur.Meter.Segments = corr.Meter.Segments
		curCorrRaw, err := json.Marshal(cur)
		if err != nil {
			return nil, err
		}
		if !equalJSONValues(curCorrRaw, rv.Corrected) {
			return nil, ErrConflict
		}
		if err := cur.ValidateReview(); err != nil {
			return nil, err
		}
	}

	var rejArg any
	if !approve {
		rejArg = input.Reason
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE charge_meter_review SET status = ?, second_reviewer_id = ?, reviewed_at = UTC_TIMESTAMP(3), reject_reason = ?
		 WHERE id = ?`,
		target, actorID, rejArg, rv.ID,
	); err != nil {
		return nil, err
	}
	if approve {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE charge_billing_job SET status = 'pending', generation = generation + 1,
			 next_attempt_at = UTC_TIMESTAMP(3), last_error = NULL WHERE charge_order_id = ?`,
			orderID,
		); err != nil {
			return nil, err
		}
	}
	return &rv, nil
}

// ResolveManualAmount 由财务人工指定最终结算电费/服务费并重新触发计费投递。
func ResolveManualAmount(ctx context.Context, tx *sql.Tx, input ManualAmount) (bool, error) {
	if !input.Valid() {
		return false, ErrConflict
	}
	id := input.ChargeOrderID
	jobStatus, err := lockBillingJobStatus(ctx, tx, id)
	if err != nil {
		return false, err
	}
	var priors []ManualAmount
	if err := func() error {
		rows, err := tx.QueryContext(
			ctx,
			`SELECT charge_order_id, request_id, actor_id, electric_cents, service_cents, reason
			 FROM charge_manual_settlement WHERE charge_order_id = ? OR request_id = ? FOR UPDATE`,
			id, input.RequestID,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var p ManualAmount
			if scanErr := rows.Scan(&p.ChargeOrderID, &p.RequestID, &p.ActorID, &p.ElectricCents, &p.ServiceCents, &p.Reason); scanErr != nil {
				return scanErr
			}
			priors = append(priors, p)
		}
		return rows.Err()
	}(); err != nil {
		return false, err
	}

	if len(priors) > 1 {
		return false, ErrConflict
	}
	if len(priors) == 1 {
		if priors[0] != input {
			return false, ErrConflict
		}
		return false, nil
	}
	if jobStatus != "manual_review" {
		return false, ErrConflict
	}
	orig, err := ReadOriginalSource(ctx, tx, id)
	if err != nil {
		return false, err
	}
	limit, err := orig.OfferLimit()
	if err != nil {
		return false, err
	}
	if input.ElectricCents+input.ServiceCents > limit {
		return false, ErrConflict
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_manual_settlement (charge_order_id, request_id, actor_id, electric_cents, service_cents, reason)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		id, input.RequestID, input.ActorID, input.ElectricCents, input.ServiceCents, input.Reason,
	); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_event_log (charge_order_id, event_id, event, actor, detail, occurred_at)
		 VALUES (?, ?, 'manual_settlement', 'admin', ?, UTC_TIMESTAMP(3))`,
		id, input.RequestID, input.Reason,
	); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE charge_billing_job SET status = 'pending', generation = generation + 1,
		 next_attempt_at = UTC_TIMESTAMP(3), last_error = NULL WHERE charge_order_id = ?`,
		id,
	); err != nil {
		return false, err
	}
	return true, nil
}
