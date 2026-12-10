package pricing

import (
	"slices"
	"time"
)

// PriceScheme 按冻结方案与套餐计算实测计量的电费与服务费。
func PriceScheme(scheme Scheme, offer Offer, meter Meter) (Fee, error) {
	if meter.ReviewRequired {
		return Fee{}, ErrMeter
	}
	var selected *Package
	for i := range scheme.Packages {
		if scheme.Packages[i].ID == offer.PackageID {
			selected = &scheme.Packages[i]
			break
		}
	}
	if selected == nil {
		return Fee{}, ErrInvalid
	}
	count := max(int64(offer.PurchaseCount), 1)
	if !offer.Valid() ||
		selected.PriceCents*count != offer.PriceCents ||
		selected.Mode != offer.Mode ||
		scheme.Card.MaxMinutes > 4320 ||
		(selected.Mode == "duration" && int64(selected.Minutes)*count != int64(offer.DurationMinutes)) {
		return Fee{}, ErrInvalid
	}
	if selected.Mode != "amount" &&
		(scheme.Stop.MaxMinutes > 4320 ||
			scheme.Stop.FloatPowerDeciWatts > 500 ||
			scheme.Stop.FloatSeconds > 10_800) {
		return Fee{}, ErrInvalid
	}

	switch selected.Mode {
	case "duration":
		used := min(int64(meter.ChargedSeconds/60), int64(offer.DurationMinutes))
		cents := (offer.PriceCents * used) / int64(offer.DurationMinutes)
		return SplitFee(0, cents)
	case "energy":
		if scheme.Energy == nil || scheme.Energy.ElectricCents < 0 || scheme.Energy.ServiceCents < 0 {
			return Fee{}, ErrInvalid
		}
		unit := scheme.Energy.ElectricCents + scheme.Energy.ServiceCents
		if unit <= 0 {
			return Fee{}, ErrInvalid
		}
		amount := min((int64(meter.ChargedWh)*unit)/1000, offer.PriceCents)
		electric := (amount * scheme.Energy.ElectricCents) / unit
		return SplitFee(electric, amount-electric)
	case "amount":
		if scheme.Amount == nil || scheme.Policy.MaxMinutes > 4320 {
			return Fee{}, ErrInvalid
		}
		fee, err := PriceTariff(*scheme.Amount, scheme.Policy, meter)
		if err != nil {
			return Fee{}, err
		}
		return fee.Cap(offer.PriceCents)
	default:
		return Fee{}, ErrInvalid
	}
}

// Cutoff 按计费模式截断可核实的计量。设备电量套餐使用设备结束帧的最终总电量。
func Cutoff(mode Mode, meter *Meter, at time.Time) error {
	if !at.Before(meter.EndedAt) {
		return nil
	}
	if at.Before(meter.StartedAt) {
		return ErrMeter
	}
	if mode == ModeDeviceEnergy && at.After(meter.StartedAt) {
		return nil
	}
	seconds := uint32(at.Sub(meter.StartedAt) / time.Second)
	if mode == ModeDeviceDuration {
		if seconds < meter.ChargedSeconds {
			meter.ChargedSeconds = seconds
		}
		meter.EndedAt = at
		return nil
	}
	if mode == ModeServerEnergy && !measuredZeroEnergyTail(meter, at) {
		return ErrMeter
	}

	segments := make([]MeterSegment, 0, len(meter.Segments))
	var energy uint32
	for _, orig := range meter.Segments {
		if !orig.StartedAt.Before(at) {
			break
		}
		seg := orig
		if seg.EndedAt.After(at) {
			if mode != ModeServerEnergy &&
				(seg.PowerW == nil || (mode == ModeServerMaxPower && seg.PeakW > *seg.PowerW)) {
				return ErrMeter
			}
			seg.EndedAt = at
		}
		if energy > ^uint32(0)-seg.EnergyWh {
			return ErrMeter
		}
		energy += seg.EnergyWh
		segments = append(segments, seg)
	}
	if len(segments) == 0 || !segments[len(segments)-1].EndedAt.Equal(at) {
		return ErrMeter
	}
	meter.Segments = segments
	meter.EndedAt = at
	meter.ChargedSeconds = seconds
	meter.ChargedWh = energy
	return nil
}

// measuredZeroEnergyTail 用完整分段与结束总量核对截止之后的电量。只有可以证实尾部全程为零时才截断。
func measuredZeroEnergyTail(meter *Meter, cutoff time.Time) bool {
	cursor := meter.StartedAt
	var energy uint64
	for _, segment := range meter.Segments {
		if !segment.StartedAt.Equal(cursor) || !segment.EndedAt.After(cursor) ||
			(segment.EndedAt.After(cutoff) && segment.EnergyWh != 0) {
			return false
		}
		cursor = segment.EndedAt
		energy += uint64(segment.EnergyWh)
	}
	return cursor.Equal(meter.EndedAt) && energy == uint64(meter.ChargedWh)
}

func regularSpan(meter Meter) (time.Duration, error) {
	dur := meter.EndedAt.Sub(meter.StartedAt)
	if meter.StartedAt.Equal(GoZeroTime()) ||
		dur < 0 ||
		dur > 7*24*time.Hour ||
		time.Duration(meter.ChargedSeconds)*time.Second > dur+5*time.Minute ||
		len(meter.Segments) > MaxSessionSamples+1 {
		return 0, ErrMeter
	}
	return dur, nil
}

func cloneMeter(m Meter) Meter {
	out := m
	out.Segments = slices.Clone(m.Segments)
	return out
}
