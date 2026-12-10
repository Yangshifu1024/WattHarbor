package pricing

import (
	"errors"
	"testing"
	"time"
)

func TestEnergyCutoffKeepsMeasuredAmounts(t *testing.T) {
	start := time.Date(2026, time.September, 30, 1, 0, 0, 0, time.UTC)
	lastPositive := start.Add(30 * time.Minute)
	cut := start.Add(70 * time.Minute)
	end := start.Add(75 * time.Minute)

	t.Run("设备套餐不依赖分段", func(t *testing.T) {
		meter := Meter{StartedAt: start, EndedAt: end, ChargedWh: 1200, ChargedSeconds: 4500}
		if err := Cutoff(ModeDeviceEnergy, &meter, cut); err != nil ||
			meter.ChargedWh != 1200 || !meter.EndedAt.Equal(end) || meter.ChargedSeconds != 4500 {
			t.Fatalf("设备最终计量应保留，实际 %+v，错误 %v", meter, err)
		}
	})

	t.Run("平台零电量尾段跨价可截断", func(t *testing.T) {
		meter := Meter{StartedAt: start, EndedAt: end, ChargedWh: 1000, ChargedSeconds: 4500,
			Segments: []MeterSegment{
				{StartedAt: start, EndedAt: lastPositive, EnergyWh: 1000},
				{StartedAt: lastPositive, EndedAt: end},
			}}
		if err := Cutoff(ModeServerEnergy, &meter, cut); err != nil ||
			len(meter.Segments) != 2 || !meter.Segments[1].EndedAt.Equal(cut) ||
			meter.ChargedWh != 1000 || meter.ChargedSeconds != 4200 {
			t.Fatalf("实测尾段应安全截短，实际 %+v，错误 %v", meter, err)
		}
		fee, err := PriceTariff(Amount{Algorithm: ModeServerEnergy, Periods: []Period{
			{EndMinute: 600, ElectricCents: 100}, {EndMinute: 1440, ElectricCents: 200},
		}}, AmountPolicy{}, meter)
		if err != nil || fee.TotalCents != 100 {
			t.Fatalf("零电量跨价不应影响电费，实际 %+v，错误 %v", fee, err)
		}
	})

	t.Run("平台正电量尾段与缺失分段均需复核", func(t *testing.T) {
		meter := Meter{StartedAt: start, EndedAt: end, ChargedWh: 1000, ChargedSeconds: 4500,
			Segments: []MeterSegment{{StartedAt: start, EndedAt: end, EnergyWh: 1000}}}
		if err := Cutoff(ModeServerEnergy, &meter, cut); !errors.Is(err, ErrMeter) || !meter.EndedAt.Equal(end) {
			t.Fatalf("跨截止的正电量不能推算，实际 %+v，错误 %v", meter, err)
		}
		meter.Segments = nil
		if err := Cutoff(ModeServerEnergy, &meter, cut); !errors.Is(err, ErrMeter) {
			t.Fatalf("缺失计量证据应进入复核，实际 %v", err)
		}
	})
	t.Run("零跨段后仍有电量或证据与结束总量不符", func(t *testing.T) {
		zeroEndedAt := cut.Add(2 * time.Minute)
		meter := Meter{StartedAt: start, EndedAt: end, ChargedWh: 1200, ChargedSeconds: 4500,
			Segments: []MeterSegment{
				{StartedAt: start, EndedAt: lastPositive, EnergyWh: 1000},
				{StartedAt: lastPositive, EndedAt: zeroEndedAt},
				{StartedAt: zeroEndedAt, EndedAt: end, EnergyWh: 200},
			}}
		if err := Cutoff(ModeServerEnergy, &meter, cut); !errors.Is(err, ErrMeter) ||
			meter.ChargedWh != 1200 || !meter.EndedAt.Equal(end) {
			t.Fatalf("截止之后有正电量时必须保留结束证据并转复核，实际 %+v，错误 %v", meter, err)
		}
		meter.Segments[2].EnergyWh = 0
		if err := Cutoff(ModeServerEnergy, &meter, cut); !errors.Is(err, ErrMeter) ||
			meter.ChargedWh != 1200 || !meter.EndedAt.Equal(end) {
			t.Fatalf("分段与结束总量不一致时必须转复核，实际 %+v，错误 %v", meter, err)
		}
	})
}

func TestMatchesGoTariffsAtBeijingBoundary(t *testing.T) {
	// 北京时间 09:30 开始，前后电价在 10:00 切换。
	start := time.Date(2026, 9, 30, 1, 30, 0, 0, time.UTC)
	midpoint := start.Add(30 * time.Minute)
	end := start.Add(time.Hour)
	p600, p180 := uint32(600), uint32(180)
	meter := Meter{
		StartedAt:      start,
		EndedAt:        end,
		ChargedWh:      390,
		ChargedSeconds: 3600,
		Segments: []MeterSegment{
			{StartedAt: start, EndedAt: midpoint, EnergyWh: 300, PeakW: 600, PowerW: &p600},
			{StartedAt: midpoint, EndedAt: end, EnergyWh: 90, PeakW: 180, PowerW: &p180},
		},
	}

	tiers := func(low int64) []Tier {
		return []Tier{
			{MaxWatts: 200, ElectricCents: low, ServiceCents: low / 2},
			{MaxWatts: 1000, ElectricCents: 120, ServiceCents: 60},
		}
	}
	power := Amount{
		Algorithm: ModeServerMaxPower,
		Periods: []Period{
			{EndMinute: 600, Tiers: tiers(80)},
			{EndMinute: 1440, Tiers: tiers(100)},
		},
	}
	res, err := PriceTariff(power, AmountPolicy{}, meter)
	if err != nil || res.ElectricCents != 110 || res.ServiceCents != 55 {
		t.Fatalf("MaxPower 跨时段计价不符: res=%+v err=%v", res, err)
	}

	energy := Amount{
		Algorithm: ModeServerEnergy,
		Periods: []Period{
			{EndMinute: 600, ElectricCents: 60, ServiceCents: 20},
			{EndMinute: 1440, ElectricCents: 100, ServiceCents: 30},
		},
	}
	meter.ChargedWh = 1200
	meter.Segments[0].EnergyWh = 400
	meter.Segments[1].EnergyWh = 800
	res, err = PriceTariff(energy, AmountPolicy{}, meter)
	if err != nil || res.ElectricCents != 104 || res.ServiceCents != 32 {
		t.Fatalf("Energy 跨时段计价不符: res=%+v err=%v", res, err)
	}

	meter.Segments = nil
	if _, err := PriceTariff(energy, AmountPolicy{}, meter); !errors.Is(err, ErrMeter) {
		t.Fatalf("无分段跨时段电量期望 ErrMeter，实际 %v", err)
	}

	// 恰在换价点结束仍采用原费率，多一纳秒才跨价。
	meter.EndedAt = midpoint
	meter.ChargedSeconds = 1800
	res, err = PriceTariff(energy, AmountPolicy{}, meter)
	if err != nil || res.ElectricCents != 72 || res.ServiceCents != 24 {
		t.Fatalf("恰好边界结束计价不符: res=%+v err=%v", res, err)
	}
	meter.EndedAt = meter.EndedAt.Add(time.Nanosecond)
	if _, err := PriceTariff(energy, AmountPolicy{}, meter); !errors.Is(err, ErrMeter) {
		t.Fatalf("跨边界 1ns 期望 ErrMeter，实际 %v", err)
	}
}

func TestBudgetGapUsesLowerBoundAndMatchesAllowance(t *testing.T) {
	start := time.Date(2026, 10, 1, 3, 5, 40, 0, time.UTC)
	at := func(sec int) time.Time { return start.Add(time.Duration(sec) * time.Second) }
	seg := func(from, to int, wh uint32, pw *uint32) MeterSegment {
		var peak uint32
		if pw != nil {
			peak = *pw
		}
		return MeterSegment{StartedAt: at(from), EndedAt: at(to), EnergyWh: wh, PeakW: peak, PowerW: pw}
	}
	p6000 := uint32(6000)
	rule := Rule{
		RuleID: 2, StationID: 1, Version: 2,
		Spec: RuleSpec{
			Mode: ModeServerMaxPower,
			Electric: &ElectricLine{
				Basis: "max_power",
				Periods: []Period{{
					EndMinute: 1440,
					Tiers: []Tier{
						{MaxWatts: 200, ElectricCents: 50, ServiceCents: 10},
						{MaxWatts: 1000, ElectricCents: 100, ServiceCents: 20},
						{MaxWatts: 3500, ElectricCents: 200, ServiceCents: 30},
					},
				}},
			},
		},
	}
	offer := Offer{ID: 201, StationID: 1, Name: "1元预算", Mode: "amount", PriceCents: 100}
	meter := Meter{
		StartedAt:      start,
		EndedAt:        at(1920),
		ChargedSeconds: 1920,
		ChargedWh:      2000,
		Segments: []MeterSegment{
			seg(0, 3, 1, nil),
			seg(3, 1200, 1200, &p6000),
			seg(1200, 1290, 100, nil),
			seg(1290, 1920, 699, &p6000),
		},
	}
	plan, err := CheckBudgetReached(rule, offer, meter)
	if err != nil || plan == nil || plan.AccruedCents != 123 || plan.ExactFee == nil || plan.ExactFee.TotalCents != 100 {
		t.Fatalf("预算保守下界与精确封顶不符: plan=%+v err=%v", plan, err)
	}

	offer.PriceCents = 200
	if plan, err := CheckBudgetReached(rule, offer, meter); err != nil || plan != nil {
		t.Fatalf("未达预算期望 nil，实际 plan=%+v err=%v", plan, err)
	}
}
