package pricing

import (
	"errors"
	"slices"
)

// BudgetReached 描述预算停机检查结果（已计费用及当计费无歧义时的精确拆分）。
type BudgetReached struct {
	AccruedCents int64
	ExactFee     *Fee
}

// CheckBudgetReached 判断金额计费订单是否达到或超出预付预算，缺失证据时以保守下界判定停机。
func CheckBudgetReached(rule Rule, offer Offer, meter Meter) (*BudgetReached, error) {
	spec := rule.Spec
	if rule.RuleID == 0 ||
		rule.Version == 0 ||
		spec.Electric == nil ||
		!validServerBasis(spec.Mode, spec.Electric.Basis) ||
		(spec.TimeCharge != nil && (spec.TimeCharge.MaxMinutes > 4320 ||
			spec.TimeCharge.FloatPowerDeciWatts > 500 ||
			spec.TimeCharge.FloatSeconds > 10_800)) ||
		!offer.Valid() ||
		offer.Mode != "amount" {
		return nil, ErrInvalid
	}
	if spec.Scheme != nil {
		foundPkg := false
		for _, pkg := range spec.Scheme.Packages {
			if pkg.ID == offer.PackageID && pkg.Mode == offer.Mode && pkg.PriceCents == offer.PriceCents {
				foundPkg = true
				break
			}
		}
		if !foundPkg {
			return nil, ErrInvalid
		}
	}
	if meter.ReviewRequired {
		return nil, ErrMeter
	}

	amount := Amount{
		Algorithm: spec.Mode,
		Periods:   slices.Clone(spec.Electric.Periods),
	}
	maxMins := uint16(1440)
	if spec.Scheme != nil {
		maxMins = spec.Scheme.Policy.MaxMinutes
	}
	policy := AmountPolicy{
		MaxMinutes:       maxMins,
		FreeMinutes:      spec.FreeMinutes,
		MinElectricCents: spec.MinElectricCents,
	}

	fee, err := PriceTariff(amount, policy, meter)
	exact := false
	if err == nil {
		exact = true
	} else if errors.Is(err, ErrMeter) && len(meter.Segments) > 0 {
		lower, lErr := boundTariff(amount, policy, meter, false)
		if lErr != nil {
			return nil, lErr
		}
		upper, uErr := boundTariff(amount, policy, meter, true)
		if uErr == nil &&
			lower.ElectricCents == upper.ElectricCents &&
			lower.ServiceCents == upper.ServiceCents {
			exact = true
		}
		fee = lower
	} else {
		return nil, err
	}

	if fee.TotalCents < offer.PriceCents {
		return nil, nil
	}
	var exactFee *Fee
	if exact {
		capped, err := fee.Cap(offer.PriceCents)
		if err != nil {
			return nil, err
		}
		exactFee = &capped
	}
	return &BudgetReached{
		AccruedCents: fee.TotalCents,
		ExactFee:     exactFee,
	}, nil
}

func validServerBasis(mode Mode, basis string) bool {
	expected, ok := mode.ServerBasis()
	return ok && expected == basis
}

func boundTariff(amount Amount, policy AmountPolicy, meter Meter, upper bool) (Fee, error) {
	combine := func(a, b int64) int64 {
		if upper {
			return max(a, b)
		}
		return min(a, b)
	}
	bounded := Amount{
		Algorithm: amount.Algorithm,
		Periods:   make([]Period, len(amount.Periods)),
	}
	for i, orig := range amount.Periods {
		p := Period{
			ServiceCents:  orig.ServiceCents,
			EndMinute:     orig.EndMinute,
			ElectricCents: orig.ElectricCents,
			Tiers:         slices.Clone(orig.Tiers),
		}
		if amount.Algorithm == ModeServerEnergy {
			for _, cand := range amount.Periods {
				p.ElectricCents = combine(p.ElectricCents, cand.ElectricCents)
				p.ServiceCents = combine(p.ServiceCents, cand.ServiceCents)
			}
		} else {
			for idx := range p.Tiers {
				if amount.Algorithm == ModeServerRealtimePower && !upper && idx > 0 {
					continue
				}
				first := idx
				if upper || amount.Algorithm == ModeServerRealtimePower {
					first = 0
				}
				for _, cand := range orig.Tiers[first:] {
					p.Tiers[idx].ElectricCents = combine(p.Tiers[idx].ElectricCents, cand.ElectricCents)
					p.Tiers[idx].ServiceCents = combine(p.Tiers[idx].ServiceCents, cand.ServiceCents)
				}
			}
		}
		bounded.Periods[i] = p
	}

	mCopy := cloneMeter(meter)
	zero := uint32(0)
	for i := range mCopy.Segments {
		seg := &mCopy.Segments[i]
		if seg.PowerW == nil && (amount.Algorithm == ModeServerRealtimePower || seg.PeakW == 0) {
			seg.PowerW = &zero
		}
	}
	return PriceTariff(bounded, policy, mCopy)
}
