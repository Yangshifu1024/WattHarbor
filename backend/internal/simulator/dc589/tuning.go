package dc589

import (
	"math/big"
	"time"

	"wattharbor/internal/protocol/dc589"
)

// detectionRule 表示处于连续低功率或移除判定区间时的停机规则。
type detectionRule struct {
	powerDeciwatts uint16
	hold           time.Duration
}

// chargingRules 保存从当前主板参数提取出的计量与设备自停规则。
type chargingRules struct {
	tierWatts   [5]uint16
	tierRatios  [5]uint8
	amountCents uint16
	removal     detectionRule
	hasFull     bool
	full        detectionRule
}

func newChargingRules(settings Settings) chargingRules {
	table := settings.Parameters.Table()
	rules := chargingRules{
		tierWatts:   table.TierWatts,
		tierRatios:  table.TierRatioPercent,
		amountCents: table.CardAmountCents,
		removal: detectionRule{
			powerDeciwatts: settings.RemovePowerDeciwatts,
			hold:           time.Duration(table.RemoveSeconds) * time.Second,
		},
	}
	if table.StopWhenFull == 1 {
		rules.hasFull = true
		rules.full = detectionRule{
			powerDeciwatts: table.FloatDeciWatts,
			hold:           time.Duration(table.FloatSeconds) * time.Second,
		}
	}
	return rules
}

// detection 记录当前连续移除区间和浮充区间的起点（相对订单已用时长）。
type detection struct {
	removedSince  *time.Duration
	floatingSince *time.Duration
}

func (d *detection) update(elapsed time.Duration, power uint16, connected bool, rules chargingRules) {
	if !connected || power <= rules.removal.powerDeciwatts {
		if d.removedSince == nil {
			v := elapsed
			d.removedSince = &v
		}
	} else {
		d.removedSince = nil
	}
	if power > 0 && rules.hasFull && power <= rules.full.powerDeciwatts {
		if d.floatingSince == nil {
			v := elapsed
			d.floatingSince = &v
		}
	} else {
		d.floatingSince = nil
	}
}

// deadline 返回最早触发的设备自停时刻和结束原因码（两项同时达到时优先浮充原因 2）。
func (d detection) deadline(rules chargingRules) (time.Duration, uint8, bool) {
	var best time.Duration
	var bestReason uint8
	found := false

	if d.floatingSince != nil && rules.hasFull {
		best = *d.floatingSince + rules.full.hold
		bestReason = 2
		found = true
	}
	if d.removedSince != nil {
		rem := *d.removedSince + rules.removal.hold
		if !found || rem < best {
			best = rem
			bestReason = 1
			found = true
		}
	}
	return best, bestReason, found
}

func (rules chargingRules) ratioForBand(band uint8) uint64 {
	if band == 0 || int(band) > len(rules.tierRatios) || rules.tierRatios[band-1] == 0 {
		return 100
	}
	return uint64(rules.tierRatios[band-1])
}

// updateBand 对普通时长/电量订单检查是否需要升档，并按峰值功率调整剩余额度及生成 C2 报文。
func (a *ActiveCharge) updateBand(power uint16, elapsed time.Duration, rules chargingRules) (*dc589.Frame, error) {
	if (a.Authorization.Mode != 0 && a.Authorization.Mode != 1) || elapsed < time.Second {
		return nil, nil
	}
	var band uint8 = 1
	for idx, watts := range rules.tierWatts {
		if watts == 0 {
			break
		}
		band = uint8(idx + 1)
		if uint32(a.Peak) <= uint32(watts)*10 {
			break
		}
	}
	if band <= a.Band {
		return nil, nil
	}
	before := a.meter(power, elapsed).RemainingSeconds / 60
	prevRatio := rules.ratioForBand(a.Band)
	nextRatio := rules.ratioForBand(band)
	if a.Quota.IsEnergy {
		delivered := new(big.Int).Quo(a.energyAt(power, elapsed), bigDeciwattNanosPerMwh)
		target := new(big.Int).SetUint64(uint64(a.Quota.EnergyMwh))
		remaining := new(big.Int).Sub(target, delivered)
		if remaining.Sign() < 0 {
			remaining.SetInt64(0)
		}
		scaled := new(big.Int).Mul(remaining, big.NewInt(int64(nextRatio)))
		scaled.Quo(scaled, big.NewInt(int64(prevRatio)))
		adjusted := new(big.Int).Add(delivered, scaled)
		maxU32 := new(big.Int).SetUint64(uint64(^uint32(0)))
		if adjusted.Cmp(maxU32) > 0 {
			adjusted.Set(maxU32)
		}
		a.Quota.EnergyMwh = uint32(adjusted.Uint64())
	} else {
		rem := time.Duration(0)
		if a.Quota.Duration > elapsed {
			rem = a.Quota.Duration - elapsed
		}
		// 防溢出：先按 uint64 纳秒比例缩放（time.Duration 在 ~290 年内安全，这里再用 big.Int 精确对齐 Rust u128 语义）。
		scaledNs := new(big.Int).Mul(big.NewInt(int64(rem)), big.NewInt(int64(nextRatio)))
		scaledNs.Quo(scaledNs, big.NewInt(int64(prevRatio)))
		maxDur := new(big.Int).SetInt64(int64(^uint64(0) >> 1))
		if scaledNs.Cmp(maxDur) > 0 {
			scaledNs.Set(maxDur)
		}
		a.Quota.Duration = elapsed + time.Duration(scaledNs.Int64())
	}
	after := a.meter(power, elapsed).RemainingSeconds / 60
	frame, err := dc589.ChargingBand(dc589.ChargingBandReport{
		Port:           a.Authorization.Port,
		BandBefore:     a.Band,
		BandAfter:      band,
		MinutesBefore:  uint16(before),
		MinutesAfter:   uint16(after),
		PowerDeciwatts: power,
	})
	if err != nil {
		return nil, err
	}
	a.Band = band
	return &frame, nil
}
