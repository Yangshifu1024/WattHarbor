package pricing

import (
	"encoding/json"
	"fmt"
)

// Presentation 描述订单详情对用户端展示的资费与展示开关视图。
type Presentation struct {
	Display         *Display `json:"display,omitempty"`
	Offer           any      `json:"offer,omitempty"`
	Tariff          any      `json:"tariff,omitempty"`
	TariffLines     []string `json:"tariff_lines,omitempty"`
	RuleDescription *string  `json:"rule_description,omitempty"`
}

// PresentationFromSnapshot 从订单冻结快照恢复用户侧费率文案与展示开关配置。
func PresentationFromSnapshot(raw json.RawMessage) Presentation {
	if len(raw) == 0 {
		return Presentation{}
	}
	var snap struct {
		Rule struct {
			Spec struct {
				Scheme  *Scheme  `json:"scheme"`
				Display *Display `json:"display"`
			} `json:"spec"`
		} `json:"rule"`
		Offer *Offer `json:"offer"`
	}
	if err := json.Unmarshal(raw, &snap); err != nil || snap.Rule.Spec.Scheme == nil {
		return Presentation{}
	}
	scheme := snap.Rule.Spec.Scheme
	vis := Display{}
	if snap.Rule.Spec.Display != nil {
		vis = *snap.Rule.Spec.Display
	}
	out := Presentation{
		Offer:   snap.Offer,
		Display: &scheme.Display,
	}
	if vis.ShowTariff {
		out.Tariff = scheme.Amount
		out.TariffLines = buildTariffLines(scheme, snap.Offer)
	}
	if vis.ShowRule {
		rem := scheme.Remark
		out.RuleDescription = &rem
	}
	return out
}

func buildTariffLines(scheme *Scheme, offer *Offer) []string {
	if offer == nil {
		return []string{}
	}
	yuan := func(cents int64) float64 { return float64(cents) / 100.0 }
	if offer.Mode == "duration" {
		return []string{fmt.Sprintf("套餐 ¥%.2f / %d分钟，按实际完整分钟结算", yuan(offer.PriceCents), offer.DurationMinutes)}
	}
	if offer.Mode == "energy" && scheme.Energy != nil {
		return []string{fmt.Sprintf("电费 ¥%.2f / 度 · 服务费 ¥%.2f / 度", yuan(scheme.Energy.ElectricCents), yuan(scheme.Energy.ServiceCents))}
	}
	if scheme.Amount == nil {
		return []string{}
	}
	out := make([]string, 0)
	var begin uint16
	for _, p := range scheme.Amount.Periods {
		span := fmt.Sprintf("%02d:%02d～%02d:%02d", begin/60, begin%60, p.EndMinute/60, p.EndMinute%60)
		if scheme.Amount.Algorithm == ModeServerEnergy {
			out = append(out, fmt.Sprintf("%s · 电费 ¥%.2f / 度 · 服务费 ¥%.2f / 度", span, yuan(p.ElectricCents), yuan(p.ServiceCents)))
		} else {
			var low uint64
			for _, t := range p.Tiers {
				out = append(out, fmt.Sprintf("%s · %d～%d W · 电费 ¥%.2f / 小时 · 服务费 ¥%.2f / 小时", span, low, t.MaxWatts, yuan(t.ElectricCents), yuan(t.ServiceCents)))
				low = uint64(t.MaxWatts) + 1
			}
		}
		begin = p.EndMinute
	}
	return out
}
