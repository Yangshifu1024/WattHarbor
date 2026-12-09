package charging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"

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

// ReadSource 在计费任务锁中读取最终计价来源（包含人工已批准计量复核）。
func ReadSource(ctx context.Context, tx *sql.Tx, orderID uint64) (*Source, error) {
	src, err := ReadOriginalSource(ctx, tx, orderID)
	if err != nil {
		return nil, err
	}
	if src.FinalFee == nil {
		if err := applyApprovedMeterReview(ctx, tx, src); err != nil {
			return nil, err
		}
	}
	return src, nil
}

// ReadOriginalSource 读取订单原始计量来源（叠加卡合并、停机截断与人工直定金额），不含计量分段人工复核改写。
func ReadOriginalSource(ctx context.Context, tx *sql.Tx, orderID uint64) (*Source, error) {
	var (
		orderNo, bizStatus string
		userID             uint64
		startedAt          sql.NullTime
		endedAt            time.Time
	)
	if err := tx.QueryRowContext(
		ctx,
		`SELECT order_no, user_id, CAST(business_status AS CHAR), started_at, ended_at
		 FROM charge_order WHERE id = ? AND ended_at IS NOT NULL AND deleted_at IS NULL LIMIT 1`,
		orderID,
	).Scan(&orderNo, &userID, &bizStatus, &startedAt, &endedAt); err != nil {
		return nil, err
	}
	if bizStatus != "completed" || !startedAt.Valid {
		return nil, ErrConflict
	}
	startUTC := startedAt.Time.UTC()
	endUTC := endedAt.UTC()

	var snapRaw []byte
	if err := tx.QueryRowContext(
		ctx,
		"SELECT pricing_snapshot FROM charge_order_pricing WHERE charge_order_id = ?",
		orderID,
	).Scan(&snapRaw); err != nil {
		return nil, err
	}
	var snap struct {
		Rule  json.RawMessage `json:"rule"`
		Offer json.RawMessage `json:"offer"`
	}
	if err := json.Unmarshal(snapRaw, &snap); err != nil {
		return nil, err
	}
	var rule pricing.Rule
	if err := json.Unmarshal(snap.Rule, &rule); err != nil {
		return nil, err
	}
	var offerMap map[string]any
	if err := json.Unmarshal(snap.Offer, &offerMap); err != nil || rule.Spec.Scheme == nil || offerMap == nil {
		return nil, ErrConflict
	}

	var meterRaw []byte
	if err := tx.QueryRowContext(
		ctx,
		"SELECT meter_json FROM charge_end_receipt WHERE charge_order_id = ?",
		orderID,
	).Scan(&meterRaw); err != nil {
		return nil, err
	}
	var endMeter EndMeter
	if err := json.Unmarshal(meterRaw, &endMeter); err != nil {
		return nil, err
	}
	if !endMeter.EndedAt.UTC().Equal(endUTC) {
		return nil, ErrConflict
	}

	src := &Source{
		ChargeOrderID: orderID,
		OrderNo:       orderNo,
		UserID:        userID,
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
		return nil, err
	}

	var cardPaid int64
	var cardMins, cardMax uint16
	cardErr := tx.QueryRowContext(
		ctx,
		"SELECT paid_cents, purchased_minutes, max_minutes FROM card_charge WHERE charge_order_id = ?",
		orderID,
	).Scan(&cardPaid, &cardMins, &cardMax)
	if cardErr != nil && !errors.Is(cardErr, sql.ErrNoRows) {
		return nil, cardErr
	}
	if cardErr == nil {
		if err := reconcileCard(ctx, tx, orderID, cardPaid, cardMins, cardMax, offer); err != nil {
			return nil, err
		}
		offerMap["purchase_count"] = cardPaid / offer.PriceCents
		offerMap["price_cents"] = cardPaid
		offerMap["duration_minutes"] = cardMins
		updatedOffer, mErr := json.Marshal(offerMap)
		if mErr != nil {
			return nil, mErr
		}
		src.Offer = updatedOffer
		offer.PriceCents = cardPaid
	}

	if err := applyCutoff(ctx, tx, rule, offer, src); err != nil {
		return nil, err
	}

	var reqID string
	var manElec, manSvc int64
	manErr := tx.QueryRowContext(
		ctx,
		"SELECT request_id, electric_cents, service_cents FROM charge_manual_settlement WHERE charge_order_id = ?",
		orderID,
	).Scan(&reqID, &manElec, &manSvc)
	if manErr != nil && !errors.Is(manErr, sql.ErrNoRows) {
		return nil, manErr
	}
	if manErr == nil {
		fee, fErr := pricing.SplitFee(manElec, manSvc)
		if fErr != nil {
			return nil, ErrConflict
		}
		src.FinalFee = &fee
		src.ReviewID = reqID
	}
	return src, nil
}

func reconcileCard(ctx context.Context, tx *sql.Tx, orderID uint64, paid int64, purchased, maxMins uint16, offer pricing.Offer) error {
	if !offer.Valid() || !offer.ServerDuration || paid <= 0 || paid%offer.PriceCents != 0 || paid/offer.PriceCents > math.MaxUint16 || purchased > maxMins {
		return ErrConflict
	}
	var pending bool
	if err := tx.QueryRowContext(
		ctx,
		"SELECT EXISTS (SELECT 1 FROM card_operation WHERE charge_order_id = ? AND status = 'confirming')",
		orderID,
	).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return ErrPendingCard
	}
	return nil
}

func applyCutoff(ctx context.Context, tx *sql.Tx, rule pricing.Rule, offer pricing.Offer, src *Source) error {
	var cutoffAt time.Time
	var reason string
	var elec, svc sql.NullInt64
	err := tx.QueryRowContext(
		ctx,
		`SELECT cutoff_at, CAST(reason AS CHAR) AS reason, electric_cents, service_cents
		 FROM charge_billing_cutoff WHERE charge_order_id = ?`,
		src.ChargeOrderID,
	).Scan(&cutoffAt, &reason, &elec, &svc)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	hasSaved := err == nil
	var cutoff *time.Time
	if hasSaved {
		t := cutoffAt.UTC()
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
		if offer.Mode == "amount" && hasSaved && reason == "budget_exhausted" && elec.Valid && svc.Valid {
			fee, fErr := pricing.SplitFee(elec.Int64, svc.Int64)
			if fErr != nil || fee.TotalCents != offer.PriceCents {
				return ErrConflict
			}
			src.FinalFee = &fee
			src.ReviewID = "budget:" + cutoff.Format(time.RFC3339Nano)
		}
	}
	return nil
}

func applyApprovedMeterReview(ctx context.Context, tx *sql.Tx, src *Source) error {
	var origRaw, corrRaw []byte
	err := tx.QueryRowContext(
		ctx,
		`SELECT original_json, corrected_json FROM charge_meter_review
		 WHERE charge_order_id = ? AND status = 'approved' ORDER BY id DESC LIMIT 1`,
		src.ChargeOrderID,
	).Scan(&origRaw, &corrRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	curOrigRaw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	if !equalJSONValues(origRaw, curOrigRaw) {
		return ErrConflict
	}
	var corr struct {
		Meter pricing.Meter `json:"meter"`
	}
	if err := json.Unmarshal(corrRaw, &corr); err != nil {
		return err
	}
	src.Meter.Segments = corr.Meter.Segments
	curCorrRaw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	if !equalJSONValues(corrRaw, curCorrRaw) {
		return ErrConflict
	}
	return nil
}
