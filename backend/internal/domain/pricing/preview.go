package pricing

import (
	"errors"
	"time"
)

const (
	previewInvalidMsg   = "invalid quote input or pricing rule"
	previewEarlyReason  = "提前结束"
	previewFirstCardMsg = "首次扣款并确认启动，设备按累计上限执行"
)

// PreviewSettlement 描述试算结果中的结算金额与执行方信息。
type PreviewSettlement struct {
	Mode          string `json:"mode"`
	Executor      string `json:"executor"`
	ElectricCents int64  `json:"electric_cents"`
	ServiceCents  int64  `json:"service_cents"`
	TotalCents    int64  `json:"total_cents"`
	Estimated     bool   `json:"estimated"`
}

// PreviewReply 描述计费方案预览试算接口的完整响应。
type PreviewReply struct {
	CutoffAt    *time.Time        `json:"cutoff_at,omitempty"`
	WalletAfter *int64            `json:"wallet_after,omitempty"`
	Operations  []string          `json:"operations,omitempty"`
	RawFee      *Fee              `json:"raw_fee,omitempty"`
	PolicyFee   *Fee              `json:"policy_fee,omitempty"`
	Package     Package           `json:"package"`
	PaidCents   int64             `json:"paid_cents"`
	Settlement  PreviewSettlement `json:"settlement"`
	RefundCents int64             `json:"refund_cents"`
	Status      string            `json:"status"`
	Reason      string            `json:"reason"`
}

// PreviewCalculate 复用真实结算与封顶规则执行后台方案试算与模拟场景推演。
func PreviewCalculate(scheme *Scheme, packageID uint64, meter Meter, scenario string, walletCents int64) (*PreviewReply, error) {
	scheme.Normalize()
	if err := scheme.ValidateInput(); err != nil {
		return nil, err
	}
	var pkg *Package
	for i := range scheme.Packages {
		if scheme.Packages[i].ID == packageID {
			pkg = &scheme.Packages[i]
			break
		}
	}
	if pkg == nil {
		return nil, errors.New("请选择方案内套餐")
	}
	res := &PreviewReply{
		Package:   *pkg,
		PaidCents: pkg.PriceCents,
		Status:    "calculated",
		Reason:    previewEarlyReason,
	}

	switch scenario {
	case "":
		if err := res.settle(scheme, meter, 1); err != nil {
			return nil, err
		}
	case "start_failed":
		res.Reason = "明确未启动，全额退款"
		res.RefundCents = pkg.PriceCents
	case "start_unknown":
		res.Status = "confirming"
		res.Reason = "启动确认中：查询／重放同一操作，保留端口占用"
	case "card_extend", "card_failed", "card_unknown":
		if pkg.Mode != "duration" || scheme.Card.PackageID != pkg.ID {
			return nil, errors.New("请选择明确指定的刷卡时长套餐")
		}
		if walletCents < pkg.PriceCents {
			res.Status = "rejected"
			res.Reason = "首次刷卡余额不足，不扣费不启动"
			return res, nil
		}
		paidTwice := 2 * pkg.PriceCents
		var count uint16
		var op string
		switch {
		case walletCents < paidTwice || uint32(pkg.Minutes)*2 > uint32(scheme.Card.MaxMinutes):
			count = 1
			op = "余额或累计上限不足，整次拒绝加时"
		case scenario == "card_failed":
			count = 1
			op = "服务器拒绝本次加时，事务回滚，无扣款，原时长不变"
		case scenario == "card_unknown":
			res.PaidCents = paidTwice
			res.Status = "confirming"
			res.Reason = "模拟事务提交后应答丢失：按同一事件编号查询，不再次扣款"
			res.Operations = []string{previewFirstCardMsg, "查询同一事件的事务结果，重试不再次扣款"}
			after := walletCents - res.PaidCents
			res.WalletAfter = &after
			return res, nil
		default:
			count = 2
			op = "服务器在同一事务中扣款并增加购买时长"
		}
		if err := res.settle(scheme, meter, count); err != nil {
			return nil, err
		}
		res.Settlement.Executor = "server"
		res.Operations = []string{previewFirstCardMsg, op}
		after := walletCents - res.Settlement.TotalCents
		res.WalletAfter = &after
	default:
		return nil, errors.New("预览状态无效")
	}
	return res, nil
}

func (r *PreviewReply) settle(scheme *Scheme, meter Meter, count uint16) error {
	pkg := r.Package
	var amount *Amount
	if pkg.Mode == "amount" {
		amount = scheme.Amount
	}
	modeCode, executor, err := previewModeFor(pkg, amount)
	if err != nil {
		return err
	}
	if amount != nil {
		maximum := time.Duration(scheme.Policy.MaxMinutes) * time.Minute
		if meter.EndedAt.Sub(meter.StartedAt) >= maximum {
			r.Reason = "达到最长时长"
			limit := meter.StartedAt.Add(maximum)
			if err := Cutoff(amount.Algorithm, &meter, limit); err != nil {
				meter.ReviewRequired = true
			}
		}
		if !meter.ReviewRequired {
			if prefix, ok := paidPrefix(*amount, scheme.Policy, meter, pkg.PriceCents); ok {
				at := prefix.EndedAt
				r.CutoffAt = &at
				meter = prefix
			}
		}
	}

	r.PaidCents = pkg.PriceCents * int64(count)
	offer := Offer{
		ID:              100 + pkg.ID,
		PackageID:       pkg.ID,
		StationID:       1,
		Name:            pkg.Name,
		Mode:            pkg.Mode,
		PriceCents:      r.PaidCents,
		DurationMinutes: pkg.Minutes * count,
		PurchaseCount:   count,
		ServerDuration:  count > 1,
		EnergyWh:        uint32(pkg.KWh) * 1000,
	}
	fee, err := PriceScheme(*scheme, offer, meter)
	if errors.Is(err, ErrMeter) {
		r.Status = "meter_review"
		r.Reason = "无法可靠计算／待核对"
		return nil
	}
	if err != nil {
		return errors.New(previewInvalidMsg)
	}
	r.Settlement = PreviewSettlement{
		Mode:          modeCode,
		Executor:      executor,
		ElectricCents: fee.ElectricCents,
		ServiceCents:  fee.ServiceCents,
		TotalCents:    fee.TotalCents,
	}
	if amount != nil {
		if rawFee, err := ExplainTariff(*amount, AmountPolicy{}, meter); err == nil {
			r.RawFee = &rawFee
		}
		if polFee, err := ExplainTariff(*amount, scheme.Policy, meter); err == nil {
			r.PolicyFee = &polFee
		}
	}
	r.RefundCents = r.PaidCents - fee.TotalCents
	if fee.TotalCents >= r.PaidCents {
		r.Reason = "套餐用尽／余额耗尽"
	}
	return nil
}

func previewModeFor(pkg Package, amount *Amount) (string, string, error) {
	switch pkg.Mode {
	case "duration":
		return "device_duration", "device", nil
	case "energy":
		return "device_energy", "device", nil
	case "amount":
		if amount == nil {
			return "", "", errors.New(previewInvalidMsg)
		}
		switch amount.Algorithm {
		case ModeServerRealtimePower:
			return "server_realtime_power", "server", nil
		case ModeServerMaxPower:
			return "server_max_power", "server", nil
		case ModeServerEnergy:
			return "server_energy", "server", nil
		}
	}
	return "", "", errors.New(previewInvalidMsg)
}

func paidPrefix(amount Amount, policy AmountPolicy, meter Meter, paid int64) (Meter, bool) {
	prefix := Meter{
		StartedAt: meter.StartedAt,
		EndedAt:   meter.StartedAt,
		Segments:  make([]MeterSegment, 0, len(meter.Segments)),
	}
	for _, seg := range meter.Segments {
		prefix.EndedAt = seg.EndedAt
		prefix.ChargedSeconds = uint32(prefix.EndedAt.Sub(prefix.StartedAt) / time.Second)
		prefix.ChargedWh += seg.EnergyWh
		prefix.Segments = append(prefix.Segments, seg)
		fee, err := PriceTariff(amount, policy, prefix)
		if err != nil {
			return Meter{}, false
		}
		if fee.TotalCents >= paid {
			return prefix, true
		}
	}
	return Meter{}, false
}
