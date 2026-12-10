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
	"go.laravel.com/db"

	"wattharbor/internal/domain/charging/orderscope"
	"wattharbor/internal/domain/identity/scope"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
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
	ChargeOrderID uint64 `db:"charge_order_id" json:"charge_order_id"`
	RequestID     string `db:"request_id" json:"request_id"`
	ActorID       uint64 `db:"actor_id" json:"actor_id"`
	ElectricCents int64  `db:"electric_cents" json:"electric_cents"`
	ServiceCents  int64  `db:"service_cents" json:"service_cents"`
	Reason        string `db:"reason" json:"reason"`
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

type manualFeeReviewEntity struct {
	ChargeOrderID uint64         `db:"charge_order_id"`
	OrderNo       string         `db:"order_no"`
	Reason        string         `db:"reason"`
	Status        string         `db:"status"`
	SourceJSON    sql.NullString `db:"source_json"`
	CreatedAt     time.Time      `db:"created_at"`
}

type reviewRowEntity struct {
	ID               uint64         `db:"id"`
	RequestID        string         `db:"request_id"`
	ChargeOrderID    uint64         `db:"charge_order_id"`
	OriginalJSON     []byte         `db:"original_json"`
	CorrectedJSON    []byte         `db:"corrected_json"`
	Reason           string         `db:"reason"`
	Status           string         `db:"status"`
	FirstReviewerID  uint64         `db:"first_reviewer_id"`
	SecondReviewerID sql.NullInt64  `db:"second_reviewer_id"`
	RejectReason     sql.NullString `db:"reject_reason"`
	CreatedAt        time.Time      `db:"created_at"`
	ReviewedAt       sql.NullTime   `db:"reviewed_at"`
}

func (row reviewRowEntity) toReview() Review {
	r := Review{
		ID:              row.ID,
		RequestID:       row.RequestID,
		ChargeOrderID:   row.ChargeOrderID,
		Original:        json.RawMessage(row.OriginalJSON),
		Corrected:       json.RawMessage(row.CorrectedJSON),
		Reason:          row.Reason,
		Status:          row.Status,
		FirstReviewerID: row.FirstReviewerID,
		CreatedAt:       row.CreatedAt.UTC(),
	}
	if row.SecondReviewerID.Valid {
		v := uint64(row.SecondReviewerID.Int64)
		r.SecondReviewerID = &v
	}
	if row.RejectReason.Valid {
		v := row.RejectReason.String
		r.RejectReason = &v
	}
	if row.ReviewedAt.Valid {
		t := row.ReviewedAt.Time.UTC()
		r.ReviewedAt = &t
	}
	return r
}

const selectReviewCols = `SELECT id, request_id, charge_order_id, original_json, corrected_json, reason,
	CAST(status AS CHAR) AS status, first_reviewer_id, second_reviewer_id, reject_reason, created_at, reviewed_at
	FROM charge_meter_review`

// ListMeterReviews 分页查询人工计量核实任务清单及各自审核历史。
func ListMeterReviews(ctx context.Context, sqlDB *sql.DB, page paging.Page, status, keyword string, ds scope.DataScope) ([]MeterReviewJob, int64, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, 0, err
	}
	q := orderscope.ApplyRelated(db.Table("manual_fee_review"), ds,
		"scope_order.id=manual_fee_review.charge_order_id AND scope_order.order_no=manual_fee_review.order_no")
	if status != "" {
		q = q.WhereEq("status", status)
	}
	if keyword != "" {
		q = q.WhereRaw("order_no LIKE ? ESCAPE '!'", paging.LikePattern(keyword))
	}

	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	rows, err := q.
		Select("charge_order_id", "order_no", "reason").
		SelectRaw("CAST(status AS CHAR) AS status").
		Select("source_json", "created_at").
		OrderByDesc("id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[manualFeeReviewEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]MeterReviewJob, 0, len(rows))
	orderIDs := make([]uint64, 0, len(rows))
	for _, r := range rows {
		j := MeterReviewJob{
			ChargeOrderID: r.ChargeOrderID,
			OrderNo:       r.OrderNo,
			Reason:        r.Reason,
			Status:        r.Status,
			CreatedAt:     r.CreatedAt.UTC(),
			Reviews:       make([]Review, 0),
		}
		if r.SourceJSON.Valid {
			j.Source = normalizeSourceUserID([]byte(r.SourceJSON.String))
		} else {
			j.Source = json.RawMessage("null")
		}
		items = append(items, j)
		orderIDs = append(orderIDs, j.ChargeOrderID)
	}
	if len(orderIDs) == 0 {
		return items, int64(total), nil
	}

	rRows, err := db.Select[reviewRowEntity](
		ctx,
		fmt.Sprintf("%s WHERE charge_order_id IN (?) ORDER BY id DESC", selectReviewCols),
		db.In(orderIDs),
	)
	if err != nil {
		return nil, 0, err
	}

	byOrder := make(map[uint64][]Review)
	for _, rr := range rRows {
		rv := rr.toReview()
		byOrder[rv.ChargeOrderID] = append(byOrder[rv.ChargeOrderID], rv)
	}
	for i := range items {
		if revs, ok := byOrder[items[i].ChargeOrderID]; ok {
			items[i].Reviews = revs
		}
	}
	return items, int64(total), nil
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

func lockBillingJobStatusCtx(ctx context.Context, orderID uint64) (string, error) {
	return db.Table("charge_billing_job").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("charge_order_id", orderID).
		LockForUpdate().
		Value[string](ctx, "status")
}

func matchExistingProposal(prev Review, orderID, actorID uint64, input Proposal) error {
	var corr struct {
		Meter pricing.Meter `json:"meter"`
	}
	if json.Unmarshal(prev.Corrected, &corr) != nil {
		return ErrConflict
	}
	inSegRaw, _ := json.Marshal(input.ProposedSegments)
	prevSegRaw, _ := json.Marshal(corr.Meter.Segments)
	if prev.ChargeOrderID != orderID || prev.FirstReviewerID != actorID || prev.Reason != input.Reason || !equalJSONValues(inSegRaw, prevSegRaw) {
		return ErrConflict
	}
	return nil
}

func encodeProposalSources(src *Source, segments []pricing.MeterSegment) (string, string, error) {
	origRaw, err := json.Marshal(src)
	if err != nil {
		return "", "", err
	}
	src.Meter.Segments = segments
	if err := src.ValidateReview(); err != nil {
		return "", "", err
	}
	corrRaw, err := json.Marshal(src)
	if err != nil {
		return "", "", err
	}
	return string(origRaw), string(corrRaw), nil
}

// ProposeMeterReviewCtx 在 ctx 事务中创建人工计量修正提案；同一 request_id 与输入幂等返回 created=false。
func ProposeMeterReviewCtx(ctx context.Context, orderID, actorID uint64, input Proposal) (Review, bool, error) {
	jobStatus, err := lockBillingJobStatusCtx(ctx, orderID)
	if err != nil {
		return Review{}, false, err
	}
	prevRow, prevErr := db.SelectOne[reviewRowEntity](
		ctx,
		selectReviewCols+" WHERE request_id = ? LIMIT 1 FOR UPDATE",
		input.RequestID,
	)
	if prevErr != nil && !db.IsNotFound(prevErr) {
		return Review{}, false, prevErr
	}
	if prevErr == nil {
		prev := prevRow.toReview()
		if err := matchExistingProposal(prev, orderID, actorID, input); err != nil {
			return Review{}, false, err
		}
		return prev, false, nil
	}
	if jobStatus != "manual_review" {
		return Review{}, false, ErrConflict
	}

	_, actErr := db.Table("charge_meter_review").
		WhereEq("charge_order_id", orderID).
		WhereIn("status", []string{"awaiting_second", "approved"}).
		LockForUpdate().
		Value[uint64](ctx, "id")
	if actErr != nil && !db.IsNotFound(actErr) {
		return Review{}, false, actErr
	}
	if actErr == nil {
		return Review{}, false, ErrConflict
	}

	src, err := ReadOriginalSourceCtx(ctx, orderID)
	if err != nil {
		return Review{}, false, err
	}
	origStr, corrStr, err := encodeProposalSources(src, input.ProposedSegments)
	if err != nil {
		return Review{}, false, err
	}
	newID, err := db.Table("charge_meter_review").InsertGetID(ctx, db.Values{
		"request_id":        input.RequestID,
		"charge_order_id":   orderID,
		"original_json":     origStr,
		"corrected_json":    corrStr,
		"reason":            input.Reason,
		"status":            "awaiting_second",
		"first_reviewer_id": actorID,
	})
	if err != nil {
		return Review{}, false, err
	}
	rvRow, err := db.SelectOne[reviewRowEntity](
		ctx,
		selectReviewCols+" WHERE id = ? AND charge_order_id = ? LIMIT 1 FOR UPDATE",
		uint64(newID), orderID,
	)
	if err != nil {
		return Review{}, false, err
	}
	return rvRow.toReview(), true, nil
}

func verifyApprovedReviewSource(cur *Source, rv Review) error {
	curOrigRaw, err := json.Marshal(cur)
	if err != nil {
		return err
	}
	if !equalJSONValues(curOrigRaw, rv.Original) {
		return ErrConflict
	}
	var corr struct {
		Meter pricing.Meter `json:"meter"`
	}
	if json.Unmarshal(rv.Corrected, &corr) != nil {
		return ErrConflict
	}
	cur.Meter.Segments = corr.Meter.Segments
	curCorrRaw, err := json.Marshal(cur)
	if err != nil {
		return err
	}
	if !equalJSONValues(curCorrRaw, rv.Corrected) {
		return ErrConflict
	}
	return cur.ValidateReview()
}

// DecideMeterReviewCtx 在 ctx 事务中完成双人计量核实终审，批准时将计费任务重新入队。
func DecideMeterReviewCtx(ctx context.Context, orderID, actorID uint64, input Decision) (*Review, error) {
	if input.Approve == nil {
		return nil, ErrConflict
	}
	approve := *input.Approve
	jobStatus, err := lockBillingJobStatusCtx(ctx, orderID)
	if err != nil {
		return nil, err
	}
	rvRow, err := db.SelectOne[reviewRowEntity](
		ctx,
		selectReviewCols+" WHERE id = ? AND charge_order_id = ? LIMIT 1 FOR UPDATE",
		input.ReviewID, orderID,
	)
	if err != nil {
		return nil, err
	}
	rv := rvRow.toReview()
	if approve {
		ok, pErr := identity.HasFinancePermissionCtx(ctx, rv.FirstReviewerID, rbac.PermBillingMeterReview)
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
		cur, err := ReadOriginalSourceCtx(ctx, orderID)
		if err != nil {
			return nil, err
		}
		if err := verifyApprovedReviewSource(cur, rv); err != nil {
			return nil, err
		}
	}

	var rejArg any
	if !approve {
		rejArg = input.Reason
	}
	if _, err := db.Table("charge_meter_review").WhereEq("id", rv.ID).Update(ctx, db.Values{
		"status":             target,
		"second_reviewer_id": actorID,
		"reviewed_at":        db.Raw("UTC_TIMESTAMP(3)"),
		"reject_reason":      rejArg,
	}); err != nil {
		return nil, err
	}
	if approve {
		if _, err := db.Table("charge_billing_job").WhereEq("charge_order_id", orderID).Update(ctx, db.Values{
			"status":          "pending",
			"generation":      db.Raw("generation + 1"),
			"next_attempt_at": db.Raw("UTC_TIMESTAMP(3)"),
			"last_error":      nil,
		}); err != nil {
			return nil, err
		}
	}
	return &rv, nil
}

// ResolveManualAmountCtx 在 ctx 事务中由财务人工指定最终结算电费/服务费并重新触发计费投递。
func ResolveManualAmountCtx(ctx context.Context, input ManualAmount) (bool, error) {
	if !input.Valid() {
		return false, ErrConflict
	}
	id := input.ChargeOrderID
	jobStatus, err := lockBillingJobStatusCtx(ctx, id)
	if err != nil {
		return false, err
	}
	priors, err := db.Table("charge_manual_settlement").
		Select("charge_order_id", "request_id", "actor_id", "electric_cents", "service_cents", "reason").
		WhereGroup(func(g *db.Query) *db.Query {
			return g.WhereEq("charge_order_id", id).OrWhere("request_id", "=", input.RequestID)
		}).
		LockForUpdate().
		Get[ManualAmount](ctx)
	if err != nil {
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
	orig, err := ReadOriginalSourceCtx(ctx, id)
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
	if err := db.Table("charge_manual_settlement").Insert(ctx, db.Values{
		"charge_order_id": id,
		"request_id":      input.RequestID,
		"actor_id":        input.ActorID,
		"electric_cents":  input.ElectricCents,
		"service_cents":   input.ServiceCents,
		"reason":          input.Reason,
	}); err != nil {
		return false, err
	}
	if err := db.Table("charge_event_log").Insert(ctx, db.Values{
		"charge_order_id": id,
		"event_id":        input.RequestID,
		"event":           "manual_settlement",
		"actor":           "admin",
		"detail":          input.Reason,
		"occurred_at":     db.Raw("UTC_TIMESTAMP(3)"),
	}); err != nil {
		return false, err
	}
	if _, err := db.Table("charge_billing_job").WhereEq("charge_order_id", id).Update(ctx, db.Values{
		"status":          "pending",
		"generation":      db.Raw("generation + 1"),
		"next_attempt_at": db.Raw("UTC_TIMESTAMP(3)"),
		"last_error":      nil,
	}); err != nil {
		return false, err
	}
	return true, nil
}
