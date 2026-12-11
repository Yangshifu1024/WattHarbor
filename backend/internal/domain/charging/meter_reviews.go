package charging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	zeroAmount       bool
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
	ZeroAmount       bool            `json:"zero_amount,omitempty"`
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
	LegacySuspect bool           `db:"legacy_suspect"`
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
	var correction struct {
		ZeroAmount bool `json:"zero_amount"`
	}
	_ = json.Unmarshal(row.CorrectedJSON, &correction)
	r := Review{
		ID:              row.ID,
		RequestID:       row.RequestID,
		ChargeOrderID:   row.ChargeOrderID,
		Original:        json.RawMessage(row.OriginalJSON),
		Corrected:       json.RawMessage(row.CorrectedJSON),
		Reason:          row.Reason,
		Status:          row.Status,
		FirstReviewerID: row.FirstReviewerID,
		ZeroAmount:      correction.ZeroAmount,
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

// meterReviewSelect 读取复核行。状态按字符投影，避免 MySQL ENUM 扫描成数字。
func meterReviewSelect() *db.Query {
	return db.Table("charge_meter_review").
		Select("id", "request_id", "charge_order_id", "original_json", "corrected_json", "reason",
			"first_reviewer_id", "second_reviewer_id", "reject_reason", "created_at", "reviewed_at").
		SelectRaw("CAST(status AS CHAR) AS status")
}

// ListMeterReviews 分页查询人工计量核实任务清单及各自审核历史。
func ListMeterReviews(ctx context.Context, sqlDB *sql.DB, page paging.Page, status, keyword string, ds scope.DataScope) ([]MeterReviewJob, int64, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, 0, err
	}
	q := orderscope.ApplyRelated(db.Table("manual_fee_review as m"), ds,
		"scope_order.id=m.charge_order_id AND scope_order.order_no=m.order_no")
	if status != "" {
		q = q.WhereEq("m.status", status)
	}
	if keyword != "" {
		q = q.WhereRaw("m.order_no LIKE ? ESCAPE '!'", paging.LikePattern(keyword))
	}

	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	rows, err := q.
		LeftJoin("charge_end_receipt as e", "e.charge_order_id", "=", "m.charge_order_id").
		Select("m.charge_order_id", "m.order_no", "m.reason", "m.source_json", "m.created_at").
		SelectRaw("CAST(m.status AS CHAR) AS status").
		SelectRaw(`COALESCE(m.status='pending' AND m.source_json->'$.suspect_end_energy_wh' IS NULL
			AND (e.meter_json->'$.charged_wh'=65535 OR e.meter_json->'$.energy_suspect'=CAST('true' AS JSON)), 0)
			AS legacy_suspect`).
		OrderByDesc("m.id").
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
		if r.LegacySuspect {
			// 升级前已经待审的订单仍按原始结束回执展示可核实的计量区间。
			src, err := ReadOriginalSourceCtx(ctx, r.ChargeOrderID)
			if err != nil {
				return nil, 0, err
			}
			raw, err := json.Marshal(src)
			if err != nil {
				return nil, 0, err
			}
			j.Reason = endEnergyReviewReason
			j.Source = normalizeSourceUserID(raw)
		} else if r.SourceJSON.Valid {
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

	rRows, err := meterReviewSelect().WhereIn("charge_order_id", orderIDs).OrderByDesc("id").Get[reviewRowEntity](ctx)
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
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return json.RawMessage(raw)
	}
	var id uint64
	if userID, ok := m["user_id"]; ok && json.Unmarshal(userID, &id) == nil && string(userID) != "null" {
		m["user_id"] = json.RawMessage(strconv.Quote(strconv.FormatUint(id, 10)))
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
	if prev.ChargeOrderID != orderID || prev.FirstReviewerID != actorID || prev.Reason != input.Reason || prev.ZeroAmount != input.zeroAmount ||
		(!input.zeroAmount && !equalJSONValues(inSegRaw, prevSegRaw)) {
		return ErrConflict
	}
	return nil
}

type zeroAmountCorrection struct {
	*Source
	ZeroAmount bool `json:"zero_amount"`
}

func encodeProposalSources(src *Source, input Proposal) (string, string, error) {
	origRaw, err := json.Marshal(src)
	if err != nil {
		return "", "", err
	}
	if input.zeroAmount {
		if src.SuspectEndEnergyWh != nil {
			return "", "", ErrConflict
		}
		corrected, err := json.Marshal(zeroAmountCorrection{Source: src, ZeroAmount: true})
		return string(origRaw), string(corrected), err
	}
	correctedEndEnergy := src.SuspectEndEnergyWh != nil
	if err := applyMeterReviewSegments(src, input.ProposedSegments); err != nil {
		return "", "", err
	}
	if err := src.ValidateReview(correctedEndEnergy); err != nil {
		return "", "", err
	}
	corrRaw, err := json.Marshal(src)
	if err != nil {
		return "", "", err
	}
	return string(origRaw), string(corrRaw), nil
}

// applyMeterReviewSegments 以连续完整的实测分段纠正异常结束电量，保持原有的分段复核语义。
func applyMeterReviewSegments(src *Source, segments []pricing.MeterSegment) error {
	if src.SuspectEndEnergyWh != nil {
		at := src.Meter.StartedAt
		var wh uint64
		for _, seg := range segments {
			if !seg.StartedAt.Equal(at) || !seg.EndedAt.After(at) {
				return pricing.ErrMeter
			}
			at = seg.EndedAt
			wh += uint64(seg.EnergyWh)
		}
		if len(segments) == 0 || !at.Equal(src.Meter.EndedAt) || wh > uint64(^uint32(0)) {
			return pricing.ErrMeter
		}
		src.Meter.ChargedWh = uint32(wh)
		src.SuspectEndEnergyWh = nil
		src.CorrectedEndEnergy = true
	}
	src.Meter.Segments = segments
	return nil
}

// ProposeMeterReviewCtx 在 ctx 事务中创建人工计量修正提案；同一 request_id 与输入幂等返回 created=false。
func ProposeMeterReviewCtx(ctx context.Context, orderID, actorID uint64, input Proposal) (Review, bool, error) {
	jobStatus, err := lockBillingJobStatusCtx(ctx, orderID)
	if err != nil {
		return Review{}, false, err
	}
	prevRow, prevErr := meterReviewSelect().WhereEq("request_id", input.RequestID).LockForUpdate().First[reviewRowEntity](ctx)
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

	src, err := ReadOriginalSourceCtx(ctx, orderID)
	if err != nil {
		return Review{}, false, err
	}
	active := db.Table("charge_meter_review").WhereEq("charge_order_id", orderID)
	if src.SuspectEndEnergyWh != nil {
		// 升级前已批准的分段针对的是未经标注的旧计量，留作历史审计。
		active = active.WhereRaw("(status='awaiting_second' OR (status='approved' AND original_json->'$.suspect_end_energy_wh' IS NOT NULL))")
	} else {
		active = active.WhereIn("status", []string{"awaiting_second", "approved"})
	}
	_, actErr := active.
		LockForUpdate().
		Value[uint64](ctx, "id")
	if actErr != nil && !db.IsNotFound(actErr) {
		return Review{}, false, actErr
	}
	if actErr == nil {
		return Review{}, false, ErrConflict
	}

	origStr, corrStr, err := encodeProposalSources(src, input)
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
	rvRow, err := meterReviewSelect().WhereEq("id", uint64(newID)).WhereEq("charge_order_id", orderID).LockForUpdate().First[reviewRowEntity](ctx)
	if err != nil {
		return Review{}, false, err
	}
	return rvRow.toReview(), true, nil
}

func verifyApprovedReviewSource(cur *Source, rv Review) error {
	if rv.ZeroAmount {
		original, err := json.Marshal(cur)
		if err != nil || !equalJSONValues(original, rv.Original) {
			return ErrConflict
		}
		corrected, err := json.Marshal(zeroAmountCorrection{Source: cur, ZeroAmount: true})
		if err != nil || !equalJSONValues(corrected, rv.Corrected) {
			return ErrConflict
		}
		return nil
	}
	correctedEndEnergy := cur.SuspectEndEnergyWh != nil
	if err := mergeApprovedReviewIntoSource(cur, sourceReviewEntity{OriginalJSON: rv.Original, CorrectedJSON: rv.Corrected}); err != nil {
		return err
	}
	return cur.ValidateReview(correctedEndEnergy)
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
	rvRow, err := meterReviewSelect().WhereEq("id", input.ReviewID).WhereEq("charge_order_id", orderID).LockForUpdate().First[reviewRowEntity](ctx)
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
		// 仅二审通过后的免单进入正式人工结算。提案及审批身份留在复核记录。
		if rv.ZeroAmount {
			if err := insertManualAmountCtx(ctx, ManualAmount{ChargeOrderID: orderID,
				RequestID: rv.RequestID, ActorID: rv.FirstReviewerID, Reason: rv.Reason}); err != nil {
				return nil, err
			}
		}
		if err := resumeBillingReviewCtx(ctx, orderID); err != nil {
			return nil, err
		}
	}
	return &rv, nil
}

// ManualAmountReply 区分已进入计费队列与等待另一名财务审核的免单。
type ManualAmountReply struct {
	Queued         bool `json:"queued"`
	AwaitingReview bool `json:"awaiting_review"`
}

// ResolveManualAmountCtx 按核定金额恢复计费，免单先提交双人复核，changed 表示本次实际写入。
func ResolveManualAmountCtx(ctx context.Context, input ManualAmount) (reply ManualAmountReply, changed bool, err error) {
	if !input.Valid() {
		return reply, false, ErrConflict
	}
	id := input.ChargeOrderID
	jobStatus, err := lockBillingJobStatusCtx(ctx, id)
	if err != nil {
		return reply, false, err
	}
	priors, err := db.Table("charge_manual_settlement").
		Select("charge_order_id", "request_id", "actor_id", "electric_cents", "service_cents", "reason").
		WhereGroup(func(g *db.Query) *db.Query {
			return g.WhereEq("charge_order_id", id).OrWhere("request_id", "=", input.RequestID)
		}).
		LockForUpdate().
		Get[ManualAmount](ctx)
	if err != nil {
		return reply, false, err
	}

	if len(priors) > 1 {
		return reply, false, ErrConflict
	}
	if len(priors) == 1 {
		if priors[0] != input {
			return reply, false, ErrConflict
		}
		return ManualAmountReply{Queued: true}, false, nil
	}
	if input.ElectricCents+input.ServiceCents == 0 {
		if !validReviewText(input.Reason, 500) {
			return reply, false, ErrConflict
		}
		proposal := Proposal{RequestID: input.RequestID, Reason: input.Reason, zeroAmount: true}
		review, created, err := ProposeMeterReviewCtx(ctx, id, input.ActorID, proposal)
		if err != nil {
			return reply, false, err
		}
		if review.Status != "awaiting_second" {
			return reply, false, ErrConflict
		}
		return ManualAmountReply{AwaitingReview: true}, created, nil
	}
	if jobStatus != "manual_review" {
		return reply, false, ErrConflict
	}
	if _, err := db.Table("charge_meter_review").WhereEq("request_id", input.RequestID).LockForUpdate().Value[uint64](ctx, "id"); !db.IsNotFound(err) {
		if err != nil {
			return reply, false, err
		}
		return reply, false, ErrConflict
	}
	orig, err := ReadOriginalSourceCtx(ctx, id)
	if err != nil {
		return reply, false, err
	}
	if orig.SuspectEndEnergyWh != nil {
		return reply, false, ErrConflict
	}
	limit, err := orig.OfferLimit()
	if err != nil {
		return reply, false, err
	}
	if input.ElectricCents+input.ServiceCents > limit {
		return reply, false, ErrConflict
	}
	if err := insertManualAmountCtx(ctx, input); err != nil {
		return reply, false, err
	}
	if _, err := db.Table("charge_meter_review").WhereEq("charge_order_id", id).WhereEq("status", "awaiting_second").
		Update(ctx, db.Values{
			"status": "rejected", "reject_reason": "已核定最终金额，计量提案结束", "reviewed_at": db.Raw("UTC_TIMESTAMP(3)"),
		}); err != nil {
		return reply, false, err
	}
	if err := resumeBillingReviewCtx(ctx, id); err != nil {
		return reply, false, err
	}
	return ManualAmountReply{Queued: true}, true, nil
}

func insertManualAmountCtx(ctx context.Context, input ManualAmount) error {
	if err := db.Table("charge_manual_settlement").Insert(ctx, db.Values{
		"charge_order_id": input.ChargeOrderID,
		"request_id":      input.RequestID,
		"actor_id":        input.ActorID,
		"electric_cents":  input.ElectricCents,
		"service_cents":   input.ServiceCents,
		"reason":          input.Reason,
	}); err != nil {
		return err
	}
	detail := []rune(input.Reason)
	return db.Table("charge_event_log").Insert(ctx, db.Values{
		"charge_order_id": input.ChargeOrderID,
		"event_id":        input.RequestID,
		"event":           "manual_settlement",
		"actor":           "admin",
		"detail":          string(detail[:min(len(detail), 512)]),
		"occurred_at":     db.Raw("UTC_TIMESTAMP(3)"),
	})
}

func resumeBillingReviewCtx(ctx context.Context, orderID uint64) error {
	_, err := db.Table("charge_billing_job").WhereEq("charge_order_id", orderID).Update(ctx, db.Values{
		"status":          "pending",
		"generation":      db.Raw("generation + 1"),
		"next_attempt_at": db.Raw("UTC_TIMESTAMP(3)"),
		"last_error":      nil,
	})
	return err
}
