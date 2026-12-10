package pricing

import (
	"fmt"
	"math/big"
	"slices"
	"sort"
	"time"
)

var (
	decimalScale = big.NewInt(10_000_000_000_000_000) // 1e16
	beijingLoc   = time.FixedZone("Asia/Shanghai", 8*3600)
	big60        = big.NewInt(60)
	big1000      = big.NewInt(1000)
	big60s       = big.NewInt(60_000_000_000)
)

func (p Period) equalRate(other Period) bool {
	return p.ElectricCents == other.ElectricCents &&
		p.ServiceCents == other.ServiceCents &&
		slices.Equal(p.Tiers, other.Tiers)
}

func (p Period) tierFor(power uint32) Tier {
	for _, t := range p.Tiers {
		if power <= t.MaxWatts {
			return t
		}
	}
	return p.Tiers[len(p.Tiers)-1]
}

// ValidateAmount 校验金额计费模式下的时段连续性（覆盖 1..=1440 分钟）及功率档位单调递增性。
func ValidateAmount(amount Amount, policy AmountPolicy) error {
	validCents := func(c int64) bool { return c >= 0 && c <= MaxRateCents }
	maxMins := int32(minutesOrDefault(policy.MaxMinutes))
	if policy.MaxMinutes > 4320 ||
		policy.FreeMinutes < 0 || policy.FreeMinutes > maxMins ||
		!validCents(policy.MinElectricCents) ||
		(amount.Algorithm != ModeServerEnergy && amount.Algorithm != ModeServerMaxPower && amount.Algorithm != ModeServerRealtimePower) ||
		len(amount.Periods) < 1 || len(amount.Periods) > 48 {
		return ErrInvalid
	}

	var prevEnd uint16
	for _, period := range amount.Periods {
		if period.EndMinute <= prevEnd || period.EndMinute > 1440 ||
			!validCents(period.ElectricCents) || !validCents(period.ServiceCents) {
			return ErrInvalid
		}
		if amount.Algorithm == ModeServerEnergy {
			if len(period.Tiers) > 0 {
				return ErrInvalid
			}
		} else {
			if period.ElectricCents != 0 || len(period.Tiers) < 1 || len(period.Tiers) > 8 {
				return ErrInvalid
			}
			for i, tier := range period.Tiers {
				if tier.MaxWatts > 9990 || !validCents(tier.ElectricCents) || !validCents(tier.ServiceCents) {
					return ErrInvalid
				}
				if i > 0 && period.Tiers[i-1].MaxWatts >= tier.MaxWatts {
					return ErrInvalid
				}
			}
		}
		prevEnd = period.EndMinute
	}
	if prevEnd != 1440 {
		return ErrInvalid
	}
	return nil
}

func periodAt(periods []Period, at time.Time) Period {
	local := at.In(beijingLoc)
	minute := uint16(local.Hour()*60 + local.Minute())
	idx := sort.Search(len(periods), func(i int) bool {
		return periods[i].EndMinute > minute
	})
	return periods[idx]
}

func periodBoundary(at time.Time, period Period) time.Time {
	local := at.In(beijingLoc)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, beijingLoc)
	return midnight.Add(time.Duration(period.EndMinute) * time.Minute)
}

func uniformRateSpan(periods []Period, start, end time.Time) bool {
	first := periodAt(periods, start)
	for next := periodBoundary(start, first); next.Before(end); {
		p := periodAt(periods, next)
		if !p.equalRate(first) {
			return false
		}
		next = periodBoundary(next, p)
	}
	return true
}

func halfUpBig(num, den *big.Int) *big.Int {
	half := new(big.Int).Quo(den, big.NewInt(2))
	sum := new(big.Int).Add(num, half)
	return sum.Quo(sum, den)
}

type maxPowerPeak struct {
	date    string
	endMin  uint16
	elapsed *big.Int
	peakW   uint32
	period  Period
	started time.Time
	ended   time.Time
}

// PriceTariff 根据北京时间费率表计算金额模式下的电费与服务费。
func PriceTariff(amount Amount, policy AmountPolicy, meter Meter) (Fee, error) {
	return calculateTariff(amount, policy, meter, false)
}

// ExplainTariff 返回附带逐段量价明细（fragments）的金额模式计算结果。
func ExplainTariff(amount Amount, policy AmountPolicy, meter Meter) (Fee, error) {
	return calculateTariff(amount, policy, meter, true)
}

func calculateTariff(amount Amount, policy AmountPolicy, meter Meter, explain bool) (Fee, error) {
	if err := ValidateAmount(amount, policy); err != nil {
		return Fee{}, err
	}
	span, err := regularSpan(meter)
	if err != nil {
		return Fee{}, err
	}
	totalMinutes := int64(span / time.Minute)
	mode := amount.Algorithm
	periods := amount.Periods

	var segments []MeterSegment
	if len(meter.Segments) == 0 {
		if (mode == ModeServerRealtimePower || mode == ModeServerEnergy) &&
			!uniformRateSpan(periods, meter.StartedAt, meter.EndedAt) {
			return Fee{}, ErrMeter
		}
		segments = []MeterSegment{{
			StartedAt: meter.StartedAt,
			EndedAt:   meter.EndedAt,
			EnergyWh:  meter.ChargedWh,
			PeakW:     0,
			PowerW:    nil,
		}}
	} else {
		segments = meter.Segments
	}

	cursor := meter.StartedAt
	var energy uint64
	for _, sample := range segments {
		if !sample.StartedAt.Equal(cursor) ||
			sample.EndedAt.Before(sample.StartedAt) ||
			sample.EndedAt.After(meter.EndedAt) ||
			(sample.StartedAt.Equal(sample.EndedAt) && sample.EnergyWh > 0) ||
			(mode == ModeServerRealtimePower && sample.PowerW == nil) ||
			(mode == ModeServerMaxPower && sample.PeakW == 0 && sample.PowerW == nil && meter.ChargedWh > 0) {
			return Fee{}, ErrMeter
		}
		energy += uint64(sample.EnergyWh)
		cursor = sample.EndedAt
	}
	if !cursor.Equal(meter.EndedAt) || energy != uint64(meter.ChargedWh) {
		return Fee{}, ErrMeter
	}

	if energy == 0 || (policy.FreeMinutes > 0 && totalMinutes <= int64(policy.FreeMinutes)) {
		basis := ""
		if explain {
			basis, _ = mode.ServerBasis()
		}
		return Fee{Basis: basis}, nil
	}

	meteredUntil := meter.StartedAt.Add(time.Duration(totalMinutes) * time.Minute)
	costElectric := big.NewInt(0)
	costService := big.NewInt(0)

	type peakKey struct {
		date   string
		endMin uint16
	}
	peaks := make(map[peakKey]*maxPowerPeak)
	var peakOrder []peakKey

	type fragItem struct {
		start time.Time
		data  map[string]any
	}
	var frags []fragItem

	for _, seg := range segments {
		if mode == ModeServerEnergy {
			if seg.EnergyWh != 0 && !uniformRateSpan(periods, seg.StartedAt, seg.EndedAt) {
				return Fee{}, ErrMeter
			}
			rate := periodAt(periods, seg.StartedAt)
			kwh := new(big.Int).Mul(big.NewInt(int64(seg.EnergyWh)), new(big.Int).Quo(decimalScale, big1000))
			costElectric.Add(costElectric, new(big.Int).Mul(kwh, big.NewInt(rate.ElectricCents)))
			costService.Add(costService, new(big.Int).Mul(kwh, big.NewInt(rate.ServiceCents)))
			if explain {
				frags = append(frags, fragItem{
					start: seg.StartedAt,
					data:  buildFragment(seg.StartedAt, seg.EndedAt, 0, kwh, "度", rate.ElectricCents, rate.ServiceCents),
				})
			}
			continue
		}

		power := seg.PeakW
		if mode != ModeServerMaxPower && seg.PowerW != nil {
			power = *seg.PowerW
		} else if mode != ModeServerMaxPower {
			power = 0
		}
		last := seg.EndedAt
		if meteredUntil.Before(last) {
			last = meteredUntil
		}
		for at := seg.StartedAt; at.Before(last); {
			rate := periodAt(periods, at)
			boundaryAt := periodBoundary(at, rate)
			next := last
			if boundaryAt.Before(next) {
				next = boundaryAt
			}
			nanos := big.NewInt(next.Sub(at).Nanoseconds())
			mins := halfUpBig(new(big.Int).Mul(nanos, decimalScale), big60s)
			if mode == ModeServerMaxPower {
				dateKey := at.In(beijingLoc).Format("2006-01-02")
				pk := peakKey{date: dateKey, endMin: rate.EndMinute}
				entry, exists := peaks[pk]
				if !exists {
					entry = &maxPowerPeak{
						date:    dateKey,
						endMin:  rate.EndMinute,
						elapsed: big.NewInt(0),
						period:  rate,
						started: at,
						ended:   next,
					}
					peaks[pk] = entry
					peakOrder = append(peakOrder, pk)
				}
				entry.elapsed.Add(entry.elapsed, mins)
				if power > entry.peakW {
					entry.peakW = power
				}
				entry.ended = next
			} else {
				tier := rate.tierFor(power)
				addPowerCost(costElectric, costService, mins, tier)
				if explain {
					frags = append(frags, fragItem{
						start: at,
						data:  buildFragment(at, next, power, halfUpBig(mins, big60), "小时", tier.ElectricCents, tier.ServiceCents),
					})
				}
			}
			at = next
		}
	}

	sort.Slice(peakOrder, func(i, j int) bool {
		if peakOrder[i].date == peakOrder[j].date {
			return peakOrder[i].endMin < peakOrder[j].endMin
		}
		return peakOrder[i].date < peakOrder[j].date
	})
	for _, pk := range peakOrder {
		entry := peaks[pk]
		tier := entry.period.tierFor(entry.peakW)
		addPowerCost(costElectric, costService, entry.elapsed, tier)
		if explain {
			frags = append(frags, fragItem{
				start: entry.started,
				data: buildFragment(
					entry.started, entry.ended, entry.peakW,
					halfUpBig(entry.elapsed, big60), "小时",
					tier.ElectricCents, tier.ServiceCents,
				),
			})
		}
	}

	electricVal := halfUpBig(costElectric, decimalScale)
	serviceVal := halfUpBig(costService, decimalScale)
	if !electricVal.IsInt64() || !serviceVal.IsInt64() {
		return Fee{}, ErrInvalid
	}
	electric := electricVal.Int64()
	if totalMinutes > 0 && electric < policy.MinElectricCents {
		electric = policy.MinElectricCents
	}
	fee, err := SplitFee(electric, serviceVal.Int64())
	if err != nil {
		return Fee{}, err
	}
	if explain {
		sort.Slice(frags, func(i, j int) bool {
			return frags[i].start.Before(frags[j].start)
		})
		outFrags := make([]map[string]any, len(frags))
		for i, f := range frags {
			outFrags[i] = f.data
		}
		fee.Fragments = outFrags
		fee.Basis, _ = mode.ServerBasis()
		fee.BillableWh = energy
	}
	return fee, nil
}

func addPowerCost(costElec, costSvc, minutes *big.Int, tier Tier) {
	elecDelta := halfUpBig(new(big.Int).Mul(minutes, big.NewInt(tier.ElectricCents)), big60)
	svcDelta := halfUpBig(new(big.Int).Mul(minutes, big.NewInt(tier.ServiceCents)), big60)
	costElec.Add(costElec, elecDelta)
	costSvc.Add(costSvc, svcDelta)
}

func buildFragment(start, end time.Time, power uint32, qty *big.Int, unit string, elecRate, svcRate int64) map[string]any {
	scaleDiv := new(big.Int).Quo(decimalScale, big.NewInt(1_000_000))
	fmtDec := func(v *big.Int) string {
		fixed := halfUpBig(v, scaleDiv)
		million := big.NewInt(1_000_000)
		whole, rem := new(big.Int).QuoRem(fixed, million, new(big.Int))
		return fmt.Sprintf("%s.%06d", whole.String(), rem.Int64())
	}
	return map[string]any{
		"started_at":     start.UTC().Format(time.RFC3339Nano),
		"ended_at":       end.UTC().Format(time.RFC3339Nano),
		"power_w":        power,
		"quantity":       fmtDec(qty),
		"unit":           unit,
		"electric_rate":  elecRate,
		"service_rate":   svcRate,
		"electric_cents": fmtDec(new(big.Int).Mul(qty, big.NewInt(elecRate))),
		"service_cents":  fmtDec(new(big.Int).Mul(qty, big.NewInt(svcRate))),
	}
}
