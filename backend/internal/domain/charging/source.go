package charging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/pricing"
)

// ErrPendingCard 表示关联在线卡仍有确认中的扣款操作，需延后结算。
var ErrPendingCard = errors.New("在线卡操作仍在确认")

// Source 描述冻结至 `fee_receipt.source_json` 的完整计价输入及复核结果。
type Source struct {
	FinalFee      *pricing.Fee    `json:"final_fee,omitempty"`
	ReviewID      string          `json:"review_id,omitempty"`
	ChargeOrderID uint64          `json:"charge_order_id"`
	OrderNo       string          `json:"order_no"`
	UserID        uint64          `json:"user_id"`
	Rule          json.RawMessage `json:"rule"`
	Offer         json.RawMessage `json:"offer"`
	Meter         pricing.Meter   `json:"meter"`
}

type sourceOrderEntity struct {
	OrderNo        string       `db:"order_no"`
	UserID         uint64       `db:"user_id"`
	BusinessStatus string       `db:"business_status"`
	StartedAt      sql.NullTime `db:"started_at"`
	EndedAt        time.Time    `db:"ended_at"`
}

type sourceCardEntity struct {
	PaidCents        int64  `db:"paid_cents"`
	PurchasedMinutes uint16 `db:"purchased_minutes"`
	MaxMinutes       uint16 `db:"max_minutes"`
}

type sourceCutoffEntity struct {
	CutoffAt      time.Time     `db:"cutoff_at"`
	Reason        string        `db:"reason"`
	ElectricCents sql.NullInt64 `db:"electric_cents"`
	ServiceCents  sql.NullInt64 `db:"service_cents"`
}

type sourceManualEntity struct {
	RequestID     string `db:"request_id"`
	ElectricCents int64  `db:"electric_cents"`
	ServiceCents  int64  `db:"service_cents"`
}

type sourceReviewEntity struct {
	OriginalJSON  []byte `db:"original_json"`
	CorrectedJSON []byte `db:"corrected_json"`
}

// ParseRule 反序列化计费来源中保留的冻结规则元数据。
func (s *Source) ParseRule() (pricing.Rule, error) {
	var r pricing.Rule
	if err := json.Unmarshal(s.Rule, &r); err != nil {
		return pricing.Rule{}, err
	}
	return r, nil
}

// ParseOffer 反序列化计费来源中的购买套餐上下文。
func (s *Source) ParseOffer() (pricing.Offer, error) {
	var o pricing.Offer
	if err := json.Unmarshal(s.Offer, &o); err != nil {
		return pricing.Offer{}, err
	}
	return o, nil
}

// Display 从规则快照解析结账展示控制开关。
func (s *Source) Display() (pricing.Display, error) {
	var r struct {
		Spec struct {
			Display *pricing.Display `json:"display"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(s.Rule, &r); err != nil {
		return pricing.Display{}, err
	}
	if r.Spec.Display == nil {
		return pricing.Display{}, nil
	}
	return *r.Spec.Display, nil
}

// OfferLimit 返回订单预付封顶金额（分）。
func (s *Source) OfferLimit() (int64, error) {
	o, err := s.ParseOffer()
	if err != nil {
		return 0, err
	}
	return o.PriceCents, nil
}

// ValidateReview 校验人工修改后的实测分段是否符合服务端计费模式和规则校验。
func (s *Source) ValidateReview() error {
	rule, err := s.ParseRule()
	if err != nil {
		return err
	}
	if s.Meter.ReviewRequired {
		return pricing.ErrMeter
	}
	if rule.RuleID == 0 || rule.Version == 0 ||
		(rule.Spec.Mode != pricing.ModeServerRealtimePower &&
			rule.Spec.Mode != pricing.ModeServerMaxPower &&
			rule.Spec.Mode != pricing.ModeServerEnergy) {
		return pricing.ErrInvalid
	}
	offer, err := s.ParseOffer()
	if err != nil {
		return err
	}
	if rule.Spec.Scheme == nil {
		return pricing.ErrInvalid
	}
	_, err = pricing.PriceScheme(*rule.Spec.Scheme, offer, s.Meter)
	return err
}

// CalculateFee 计算最终费用；若存在人工核实或预算封顶金额则直接复核封顶并返回。
func (s *Source) CalculateFee() (pricing.Fee, error) {
	offer, err := s.ParseOffer()
	if err != nil {
		return pricing.Fee{}, err
	}
	if s.FinalFee != nil {
		if s.ReviewID == "" || s.FinalFee.TotalCents > offer.PriceCents {
			return pricing.Fee{}, ErrConflict
		}
		return *s.FinalFee, nil
	}
	rule, err := s.ParseRule()
	if err != nil {
		return pricing.Fee{}, err
	}
	if rule.Spec.Scheme == nil {
		return pricing.Fee{}, ErrConflict
	}
	return pricing.PriceScheme(*rule.Spec.Scheme, offer, s.Meter)
}

// ReadSourceCtx 在 ctx 计费任务锁中读取最终计价来源（包含人工已批准计量复核）。
func ReadSourceCtx(ctx context.Context, orderID uint64) (*Source, error) {
	src, err := ReadOriginalSourceCtx(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if src.FinalFee == nil {
		if err := applyApprovedMeterReviewCtx(ctx, src); err != nil {
			return nil, err
		}
	}
	return src, nil
}

func buildBaseSource(orderID uint64, ord sourceOrderEntity, snapRaw, meterRaw []byte) (*Source, pricing.Rule, map[string]any, pricing.Offer, error) {
	if ord.BusinessStatus != "completed" || !ord.StartedAt.Valid {
		return nil, pricing.Rule{}, nil, pricing.Offer{}, ErrConflict
	}
	startUTC := ord.StartedAt.Time.UTC()
	endUTC := ord.EndedAt.UTC()

	var snap struct {
		Rule  json.RawMessage `json:"rule"`
		Offer json.RawMessage `json:"offer"`
	}
	if err := json.Unmarshal(snapRaw, &snap); err != nil {
		return nil, pricing.Rule{}, nil, pricing.Offer{}, err
	}
	var rule pricing.Rule
	if err := json.Unmarshal(snap.Rule, &rule); err != nil {
		return nil, pricing.Rule{}, nil, pricing.Offer{}, err
	}
	var offerMap map[string]any
	if err := json.Unmarshal(snap.Offer, &offerMap); err != nil || rule.Spec.Scheme == nil || offerMap == nil {
		return nil, pricing.Rule{}, nil, pricing.Offer{}, ErrConflict
	}
	var endMeter EndMeter
	if err := json.Unmarshal(meterRaw, &endMeter); err != nil {
		return nil, pricing.Rule{}, nil, pricing.Offer{}, err
	}
	if !endMeter.EndedAt.UTC().Equal(endUTC) {
		return nil, pricing.Rule{}, nil, pricing.Offer{}, ErrConflict
	}

	src := &Source{
		ChargeOrderID: orderID,
		OrderNo:       ord.OrderNo,
		UserID:        ord.UserID,
		Rule:          snap.Rule,
		Offer:         snap.Offer,
		Meter: pricing.Meter{
			ReviewRequired: false,
			StartedAt:      startUTC,
			EndedAt:        endUTC,
			ChargedWh:      endMeter.ChargedWh,
			ChargedSeconds: endMeter.ChargedSeconds,
			Segments:       endMeter.Segments,
		},
	}
	offer, err := src.ParseOffer()
	if err != nil {
		return nil, pricing.Rule{}, nil, pricing.Offer{}, err
	}
	return src, rule, offerMap, offer, nil
}

func applyCardOfferToSource(src *Source, offerMap map[string]any, offer *pricing.Offer, card sourceCardEntity) error {
	offerMap["purchase_count"] = card.PaidCents / offer.PriceCents
	offerMap["price_cents"] = card.PaidCents
	offerMap["duration_minutes"] = card.PurchasedMinutes
	updatedOffer, err := json.Marshal(offerMap)
	if err != nil {
		return err
	}
	src.Offer = updatedOffer
	offer.PriceCents = card.PaidCents
	return nil
}

func checkCardOfferBounds(card sourceCardEntity, offer pricing.Offer) error {
	if !offer.Valid() || !offer.ServerDuration || card.PaidCents <= 0 || card.PaidCents%offer.PriceCents != 0 || card.PaidCents/offer.PriceCents > math.MaxUint16 || card.PurchasedMinutes > card.MaxMinutes {
		return ErrConflict
	}
	return nil
}

func applyCutoffValues(rule pricing.Rule, offer pricing.Offer, src *Source, saved *sourceCutoffEntity) error {
	var cutoff *time.Time
	if saved != nil {
		t := saved.CutoffAt.UTC()
		cutoff = &t
	}
	if offer.Mode == "amount" && rule.Spec.TimeCharge != nil {
		maxAt := src.Meter.StartedAt.Add(time.Duration(rule.Spec.TimeCharge.MaxMinutes) * time.Minute)
		if cutoff == nil || maxAt.Before(*cutoff) {
			cutoff = &maxAt
		}
	}
	if cutoff != nil {
		if err := pricing.Cutoff(rule.Spec.Mode, &src.Meter, *cutoff); err != nil {
			src.Meter.ReviewRequired = true
		}
		if offer.Mode == "amount" && saved != nil && saved.Reason == "budget_exhausted" && saved.ElectricCents.Valid && saved.ServiceCents.Valid {
			fee, fErr := pricing.SplitFee(saved.ElectricCents.Int64, saved.ServiceCents.Int64)
			if fErr != nil || fee.TotalCents != offer.PriceCents {
				return ErrConflict
			}
			src.FinalFee = &fee
			src.ReviewID = "budget:" + cutoff.Format(time.RFC3339Nano)
		}
	}
	return nil
}

func applyManualSettlementValue(src *Source, man sourceManualEntity) error {
	fee, fErr := pricing.SplitFee(man.ElectricCents, man.ServiceCents)
	if fErr != nil {
		return ErrConflict
	}
	src.FinalFee = &fee
	src.ReviewID = man.RequestID
	return nil
}

func mergeApprovedReviewIntoSource(src *Source, rev sourceReviewEntity) error {
	curOrigRaw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	if !equalJSONValues(rev.OriginalJSON, curOrigRaw) {
		return ErrConflict
	}
	var corr struct {
		Meter pricing.Meter `json:"meter"`
	}
	if err := json.Unmarshal(rev.CorrectedJSON, &corr); err != nil {
		return err
	}
	src.Meter.Segments = corr.Meter.Segments
	curCorrRaw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	if !equalJSONValues(rev.CorrectedJSON, curCorrRaw) {
		return ErrConflict
	}
	return nil
}

// ReadOriginalSourceCtx 在 ctx 事务中读取订单原始计量来源，不含计量分段人工复核改写。
func ReadOriginalSourceCtx(ctx context.Context, orderID uint64) (*Source, error) {
	ord, err := db.Table("charge_order").
		Select("order_no", "user_id").
		SelectRaw("CAST(business_status AS CHAR) AS business_status").
		Select("started_at", "ended_at").
		WhereEq("id", orderID).
		WhereNotNull("ended_at").
		WhereNull("deleted_at").
		First[sourceOrderEntity](ctx)
	if err != nil {
		return nil, err
	}
	snapRaw, err := db.Table("charge_order_pricing").
		WhereEq("charge_order_id", orderID).
		Value[[]byte](ctx, "pricing_snapshot")
	if err != nil {
		return nil, err
	}
	meterRaw, err := db.Table("charge_end_receipt").
		WhereEq("charge_order_id", orderID).
		Value[[]byte](ctx, "meter_json")
	if err != nil {
		return nil, err
	}
	src, rule, offerMap, offer, err := buildBaseSource(orderID, ord, snapRaw, meterRaw)
	if err != nil {
		return nil, err
	}

	card, cardErr := db.Table("card_charge").
		Select("paid_cents", "purchased_minutes", "max_minutes").
		WhereEq("charge_order_id", orderID).
		First[sourceCardEntity](ctx)
	if cardErr != nil && !db.IsNotFound(cardErr) {
		return nil, cardErr
	}
	if cardErr == nil {
		if err := checkCardOfferBounds(card, offer); err != nil {
			return nil, err
		}
		pending, err := db.Table("card_operation").
			WhereEq("charge_order_id", orderID).
			WhereEq("status", "confirming").
			Exists(ctx)
		if err != nil {
			return nil, err
		}
		if pending {
			return nil, ErrPendingCard
		}
		if err := applyCardOfferToSource(src, offerMap, &offer, card); err != nil {
			return nil, err
		}
	}

	cutoffRow, cutErr := db.Table("charge_billing_cutoff").
		Select("cutoff_at").
		SelectRaw("CAST(reason AS CHAR) AS reason").
		Select("electric_cents", "service_cents").
		WhereEq("charge_order_id", orderID).
		First[sourceCutoffEntity](ctx)
	if cutErr != nil && !db.IsNotFound(cutErr) {
		return nil, cutErr
	}
	var savedCutoff *sourceCutoffEntity
	if cutErr == nil {
		savedCutoff = &cutoffRow
	}
	if err := applyCutoffValues(rule, offer, src, savedCutoff); err != nil {
		return nil, err
	}

	man, manErr := db.Table("charge_manual_settlement").
		Select("request_id", "electric_cents", "service_cents").
		WhereEq("charge_order_id", orderID).
		First[sourceManualEntity](ctx)
	if manErr != nil && !db.IsNotFound(manErr) {
		return nil, manErr
	}
	if manErr == nil {
		if err := applyManualSettlementValue(src, man); err != nil {
			return nil, err
		}
	}
	return src, nil
}

func applyApprovedMeterReviewCtx(ctx context.Context, src *Source) error {
	rev, err := db.Table("charge_meter_review").
		Select("original_json", "corrected_json").
		WhereEq("charge_order_id", src.ChargeOrderID).
		WhereEq("status", "approved").
		OrderByDesc("id").
		First[sourceReviewEntity](ctx)
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return mergeApprovedReviewIntoSource(src, rev)
}
