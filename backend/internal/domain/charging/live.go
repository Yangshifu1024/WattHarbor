package charging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/platform/serviceclient"
)

const liveUnavailableMsg = "设备计量暂不可读取"

// LiveReply 表示单笔实时估费查询结果（视图及不可用原因文案）。
type LiveReply struct {
	View        *Live
	Unavailable string
}

type frozenOrderRule struct {
	Rule struct {
		Spec pricing.RuleSpec `json:"spec"`
	} `json:"rule"`
	Offer *pricing.Offer `json:"offer"`
}

type cardPurchase struct {
	paidCents        int64
	purchasedMinutes uint16
}

type pricedCandidate struct {
	index   int
	orderID uint64
	meter   pricing.Meter
}

// ReadLive 查询单笔进行中订单的实时心跳与估费。
func ReadLive(ctx context.Context, db *sql.DB, gw *serviceclient.Client, id uint64, device string, port uint8, startedAt time.Time) LiveReply {
	res := ReadLiveBatch(ctx, db, gw, []TargetOrder{{
		ID:        id,
		DeviceID:  device,
		PortNo:    port,
		StartedAt: startedAt,
	}})
	if len(res) == 0 {
		return LiveReply{Unavailable: liveUnavailableMsg}
	}
	return res[0]
}

// ReadLiveBatch 每批至多向 Gateway 查询 20 笔订单心跳（总时限 4 秒，遇到 400 或超限自动折半隔离），再批量读取冻结套餐与刷卡扩展信息估算费用。
func ReadLiveBatch(ctx context.Context, db *sql.DB, gw *serviceclient.Client, orders []TargetOrder) []LiveReply {
	results := make([]LiveReply, len(orders))
	for i := range results {
		results[i].Unavailable = liveUnavailableMsg
	}
	if gw == nil || len(orders) == 0 {
		return results
	}

	now := time.Now().UTC()
	budgetCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	type indexedOrder struct {
		idx   int
		order TargetOrder
	}
	windowStart := now.Add(-7 * 24 * time.Hour)
	var eligible []indexedOrder
	for i, o := range orders {
		st := o.StartedAt.UTC()
		if !st.Before(windowStart) && !st.After(now) {
			eligible = append(eligible, indexedOrder{idx: i, order: o})
		}
	}

	var stack [][]indexedOrder
	for i := 0; i < len(eligible); i += maxEvidenceBatch {
		end := min(i+maxEvidenceBatch, len(eligible))
		stack = append(stack, eligible[i:end])
	}
	// 逆序压栈以便按原始批次顺序弹出处理。
	for i, j := 0, len(stack)-1; i < j; i, j = i+1, j-1 {
		stack[i], stack[j] = stack[j], stack[i]
	}

	var priced []pricedCandidate
	for len(stack) > 0 {
		if budgetCtx.Err() != nil {
			break
		}
		batch := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		targets := make([]EvidenceTarget, len(batch))
		for i, item := range batch {
			targets[i] = EvidenceTarget{
				DeviceID:  item.order.DeviceID,
				PortNo:    item.order.PortNo,
				StartedAt: item.order.StartedAt.UTC(),
				AfterID:   0,
			}
		}
		pages, err := ReadLiveEvidence(budgetCtx, gw, targets, now)
		if err != nil {
			if len(batch) > 1 && (errors.Is(err, ErrBadGatewayRequest) || errors.Is(err, serviceclient.ErrResponseTooLarge)) {
				mid := len(batch) / 2
				stack = append(stack, batch[mid:], batch[:mid])
				continue
			}
			if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				slog.Warn("读取充电中计量证据失败", "error", err)
			}
			continue
		}

		for i, page := range pages {
			item := batch[i]
			if !page.Complete && !page.LatestOnly {
				continue
			}
			obs, ok := Observe(item.order.StartedAt, now, item.order.DeviceID, item.order.PortNo, page.Samples)
			if !ok {
				continue
			}
			feeUnavailable := ""
			if !page.Complete {
				feeUnavailable = "计量证据超过范围，费用待结算"
			}
			results[item.idx] = LiveReply{
				View: &Live{
					At:             obs.Meter.EndedAt,
					Stale:          now.Sub(obs.Meter.EndedAt) > 30*time.Second,
					KWh:            float64(obs.ChargedMWh) / 1_000_000.0,
					Seconds:        obs.Meter.ChargedSeconds,
					FeeUnavailable: feeUnavailable,
				},
				Unavailable: "",
			}
			if page.Complete {
				priced = append(priced, pricedCandidate{
					index:   item.idx,
					orderID: item.order.ID,
					meter:   obs.Meter,
				})
			}
		}
	}

	if len(priced) == 0 || db == nil {
		return results
	}
	ids := make([]uint64, len(priced))
	for i, p := range priced {
		ids[i] = p.orderID
	}
	snapshots, cards, err := loadLivePriceInputs(budgetCtx, db, ids)
	if err != nil {
		if !errors.Is(err, context.DeadlineExceeded) {
			slog.Warn("读取实时估算的冻结价格失败", "error", err)
		}
		for _, p := range priced {
			results[p.index].Unavailable = liveUnavailableMsg
		}
		return results
	}
	for _, p := range priced {
		snap, hasSnap := snapshots[p.orderID]
		var snapPtr *frozenOrderRule
		if hasSnap {
			snapPtr = &snap
		}
		var cardPtr *cardPurchase
		if cp, ok := cards[p.orderID]; ok {
			cardPtr = &cp
		}
		applyLivePrice(results[p.index].View, p.meter, snapPtr, cardPtr)
	}
	return results
}

func applyLivePrice(live *Live, meter pricing.Meter, frozen *frozenOrderRule, card *cardPurchase) {
	if live == nil {
		return
	}
	if frozen == nil || frozen.Offer == nil {
		live.FeeUnavailable = "缺少订单计费快照"
		return
	}
	offer := *frozen.Offer
	if card != nil {
		original := offer.PriceCents
		if original <= 0 || card.paidCents <= 0 || card.paidCents%original != 0 || card.paidCents/original > math.MaxUint16 {
			live.FeeUnavailable = "刷卡购买记录待确认"
			return
		}
		offer.PurchaseCount = uint16(card.paidCents / original)
		offer.PriceCents = card.paidCents
		offer.DurationMinutes = card.purchasedMinutes
	}
	if frozen.Rule.Spec.Scheme == nil {
		live.FeeUnavailable = "计量不足以计算当前费用"
		return
	}
	fee, err := pricing.PriceScheme(*frozen.Rule.Spec.Scheme, offer, meter)
	if err != nil {
		live.FeeUnavailable = "计量不足以计算当前费用"
		return
	}
	live.Fee = &LiveFee{
		ElectricCents: fee.ElectricCents,
		ServiceCents:  fee.ServiceCents,
		TotalCents:    fee.TotalCents,
	}
}

func loadLivePriceInputs(ctx context.Context, db *sql.DB, ids []uint64) (map[uint64]frozenOrderRule, map[uint64]cardPurchase, error) {
	placeholders := strings.Repeat("?,", len(ids))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}

	snapshots := make(map[uint64]frozenOrderRule, len(ids))
	if err := func() error {
		sRows, err := db.QueryContext(
			ctx,
			fmt.Sprintf("SELECT charge_order_id, pricing_snapshot FROM charge_order_pricing WHERE charge_order_id IN (%s)", placeholders),
			args...,
		)
		if err != nil {
			return err
		}
		defer func() { _ = sRows.Close() }()
		for sRows.Next() {
			var orderID uint64
			var raw []byte
			if scanErr := sRows.Scan(&orderID, &raw); scanErr != nil {
				return scanErr
			}
			var fr frozenOrderRule
			if json.Unmarshal(raw, &fr) == nil {
				snapshots[orderID] = fr
			}
		}
		return sRows.Err()
	}(); err != nil {
		return nil, nil, err
	}

	cards := make(map[uint64]cardPurchase)
	if err := func() error {
		cRows, err := db.QueryContext(
			ctx,
			fmt.Sprintf("SELECT charge_order_id, paid_cents, purchased_minutes FROM card_charge WHERE charge_order_id IN (%s)", placeholders),
			args...,
		)
		if err != nil {
			return err
		}
		defer func() { _ = cRows.Close() }()
		for cRows.Next() {
			var orderID uint64
			var cp cardPurchase
			if scanErr := cRows.Scan(&orderID, &cp.paidCents, &cp.purchasedMinutes); scanErr != nil {
				return scanErr
			}
			cards[orderID] = cp
		}
		return cRows.Err()
	}(); err != nil {
		return nil, nil, err
	}

	return snapshots, cards, nil
}
