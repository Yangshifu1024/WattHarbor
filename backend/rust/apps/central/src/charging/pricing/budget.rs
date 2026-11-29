//! 预算停机按可证实费用下界判断；费用拆分须有确定结果。

use super::{Amount, AmountPolicy, Error, Fee, Meter, Mode, Offer, Rule, tariff};

pub(crate) struct Reached {
    pub accrued_cents: i64,
    pub exact_fee: Option<Fee>,
}

pub(crate) fn reached(rule: &Rule, offer: &Offer, meter: &Meter) -> Result<Option<Reached>, Error> {
    let spec = &rule.spec;
    let line = spec.electric.as_ref().ok_or(Error::Invalid)?;
    if rule.rule_id == 0
        || rule.version == 0
        || spec.mode.server_basis() != Some(line.basis.as_str())
        || spec.time_charge.as_ref().is_some_and(|time| {
            time.max_minutes > 4320
                || time.float_power_deci_watts > 500
                || time.float_seconds > 10_800
        })
        || !offer.valid()
        || offer.mode != "amount"
        || spec.scheme.as_ref().is_some_and(|scheme| {
            !scheme.packages.iter().any(|package| {
                package.id == offer.package_id
                    && package.mode == offer.mode
                    && package.price_cents == offer.price_cents
            })
        })
    {
        return Err(Error::Invalid);
    }
    if meter.review_required {
        return Err(Error::Meter);
    }
    let amount = Amount {
        algorithm: spec.mode,
        periods: line.periods.clone(),
    };
    let policy = AmountPolicy {
        // 已发布方案沿用冻结的时长上限；无方案的旧规则沿用一天的免费时长上限。
        max_minutes: spec
            .scheme
            .as_ref()
            .map_or(1440, |scheme| scheme.policy.max_minutes),
        free_minutes: spec.free_minutes,
        min_electric_cents: spec.min_electric_cents,
        ..AmountPolicy::default()
    };
    let (fee, exact) = match tariff::price(&amount, &policy, meter) {
        Ok(fee) => (fee, true),
        Err(Error::Meter) if !meter.segments.is_empty() => {
            let lower = bound(&amount, &policy, meter, false)?;
            let upper = bound(&amount, &policy, meter, true);
            let exact = upper.is_ok_and(|upper| {
                lower.electric_cents == upper.electric_cents
                    && lower.service_cents == upper.service_cents
            });
            (lower, exact)
        }
        Err(error) => return Err(error),
    };
    let accrued_cents = fee.total_cents;
    if accrued_cents < offer.price_cents {
        return Ok(None);
    }
    let exact_fee = if exact {
        Some(fee.cap(offer.price_cents)?)
    } else {
        None
    };
    Ok(Some(Reached {
        accrued_cents,
        exact_fee,
    }))
}

fn bound(amount: &Amount, policy: &AmountPolicy, meter: &Meter, upper: bool) -> Result<Fee, Error> {
    let combine = |a: i64, b: i64| if upper { a.max(b) } else { a.min(b) };
    let mut bounded = amount.clone();
    for (period, original) in bounded.periods.iter_mut().zip(&amount.periods) {
        if amount.algorithm == Mode::ServerEnergy {
            // 缺失费率边界的电量时使用单价范围，保持原始电量完整。
            for candidate in &amount.periods {
                period.electric_cents = combine(period.electric_cents, candidate.electric_cents);
                period.service_cents = combine(period.service_cents, candidate.service_cents);
            }
            continue;
        }
        for (index, tier) in period.tiers.iter_mut().enumerate() {
            if amount.algorithm == Mode::ServerRealtimePower && !upper && index > 0 {
                continue;
            }
            let first = if upper || amount.algorithm == Mode::ServerRealtimePower {
                0
            } else {
                index
            };
            for candidate in &original.tiers[first..] {
                tier.electric_cents = combine(tier.electric_cents, candidate.electric_cents);
                tier.service_cents = combine(tier.service_cents, candidate.service_cents);
            }
        }
    }
    let mut meter = meter.clone();
    for segment in &mut meter.segments {
        if segment.power_w.is_none()
            && (amount.algorithm == Mode::ServerRealtimePower || segment.peak_w == 0)
        {
            segment.power_w = Some(0);
        }
    }
    tariff::price(&bounded, policy, &meter)
}

#[cfg(test)]
mod tests {
    use serde_json::json;
    use time::{Duration, OffsetDateTime, format_description::well_known::Rfc3339};

    use super::*;
    use crate::charging::end::MeterSegment;

    fn fixture() -> (Rule, Offer, Meter) {
        let start = OffsetDateTime::parse("2026-10-01T03:05:40Z", &Rfc3339).unwrap();
        let at = |seconds| start + Duration::seconds(seconds);
        let segment = |from, to, energy_wh, power_w: Option<u32>| MeterSegment {
            started_at: at(from),
            ended_at: at(to),
            energy_wh,
            peak_w: power_w.unwrap_or_default(),
            power_w,
        };
        let rule = serde_json::from_value(json!({
            "rule_id": 2, "station_id": 1, "version": 2, "spec": {
                "mode":"server_max_power","electric":{"basis":"max_power","periods":[{
                    "end_minute":1440,"tiers":[
                        {"max_watts":200,"electric_cents":50,"service_cents":10},
                        {"max_watts":1000,"electric_cents":100,"service_cents":20},
                        {"max_watts":3500,"electric_cents":200,"service_cents":30}
                    ]
                }]}
            }
        }))
        .unwrap();
        let offer = serde_json::from_value(json!({
            "id":201, "station_id":1,"name":"1 元预算","mode":"amount","price_cents":100
        }))
        .unwrap();
        let meter = Meter {
            review_required: false,
            started_at: start,
            ended_at: at(1920),
            charged_seconds: 1920,
            charged_wh: 2000,
            segments: vec![
                segment(0, 3, 1, None),
                segment(3, 1200, 1200, Some(6000)),
                segment(1200, 1290, 100, None),
                segment(1290, 1920, 699, Some(6000)),
            ],
        };
        (rule, offer, meter)
    }

    #[test]
    fn budget_gap_uses_lower_bound_and_preserves_strict_evidence() {
        let (mut rule, mut offer, mut meter) = fixture();
        let original = meter.clone();
        let plan = reached(&rule, &offer, &meter).unwrap().unwrap();
        assert_eq!(plan.accrued_cents, 123);
        let fee = plan.exact_fee.unwrap();
        assert_eq!(fee.total_cents, 100);
        assert_eq!(fee.electric_cents + fee.service_cents, 100);
        assert!(meter == original);
        offer.price_cents = 200;
        assert!(reached(&rule, &offer, &meter).unwrap().is_none());
        offer.price_cents = 100;
        rule.spec.free_minutes = 40;
        assert!(reached(&rule, &offer, &meter).unwrap().is_none());
        rule.spec.free_minutes = 0;
        rule.spec.mode = Mode::ServerRealtimePower;
        rule.spec.electric.as_mut().unwrap().basis = "realtime_power".into();
        let plan = reached(&rule, &offer, &meter).unwrap().unwrap();
        assert!(plan.accrued_cents >= 100 && plan.exact_fee.is_none());
        meter.charged_wh += 1;
        assert!(matches!(reached(&rule, &offer, &meter), Err(Error::Meter)));
    }

    #[test]
    fn published_multi_day_allowance_matches_billing_and_auto_stop() {
        use super::super::{Scheme, first_package_spec, price};
        let mut scheme: Scheme = serde_json::from_value(json!({
            "name":"两天套餐", "policy":{"max_minutes":2880,"free_minutes":1500},
            "amount":{"algorithm":"server_energy","periods":[{"end_minute":1440,"electric_cents":100}]},
            "packages":[{"id":1,"name":"预付","mode":"amount","price_cents":100}]
        })).unwrap();
        scheme.normalize();
        scheme.validate_input().unwrap();
        let spec = serde_json::from_str(&first_package_spec(&scheme).unwrap()).unwrap();
        let rule = Rule {
            rule_id: 1,
            station_id: 1,
            version: 1,
            spec,
        };
        let offer = scheme.offers(1, 1, "fixture").unwrap().remove(0);
        let (_, _, mut meter) = fixture();
        meter.segments.clear();
        meter.charged_wh = 1000;
        for (minutes, cents) in [(1500, 0), (1501, 100)] {
            meter.ended_at = meter.started_at + Duration::minutes(minutes);
            meter.charged_seconds = (minutes * 60) as u32;
            assert_eq!(price(&scheme, &offer, &meter).unwrap().total_cents, cents);
            assert_eq!(
                reached(&rule, &offer, &meter)
                    .unwrap()
                    .map(|v| v.accrued_cents)
                    .unwrap_or(0),
                cents
            );
        }
        scheme.policy.free_minutes = 2881;
        assert!(scheme.validate_input().is_err());
        assert!(matches!(
            price(&scheme, &offer, &meter),
            Err(Error::Invalid)
        ));
    }

    #[test]
    fn budget_never_assumes_monotonic_power_prices_or_allocates_energy_by_time() {
        let (mut rule, mut offer, mut meter) = fixture();
        for segment in &mut meter.segments {
            if segment.power_w.is_some() {
                segment.power_w = Some(600);
                segment.peak_w = 600;
            }
        }
        let top = &mut rule.spec.electric.as_mut().unwrap().periods[0].tiers[2];
        top.electric_cents = 10;
        top.service_cents = 0;
        assert!(reached(&rule, &offer, &meter).unwrap().is_none());

        let start = OffsetDateTime::parse("2026-10-01T03:55:00Z", &Rfc3339).unwrap();
        let end = start + Duration::minutes(10);
        let rule = serde_json::from_value(json!({
            "rule_id":1, "station_id":1,"version":1,"spec":{
                "mode":"server_energy","electric":{"basis":"energy","periods":[
                    {"end_minute":720,"electric_cents":100,"service_cents":10},
                    {"end_minute":1440,"electric_cents":200,"service_cents":30}
                ]}
            }
        }))
        .unwrap();
        meter.started_at = start;
        meter.ended_at = end;
        meter.charged_seconds = 600;
        meter.segments = vec![MeterSegment {
            started_at: start,
            ended_at: end,
            energy_wh: 2000,
            power_w: None,
            peak_w: 0,
        }];
        offer.price_cents = 200;
        let plan = reached(&rule, &offer, &meter).unwrap().unwrap();
        assert_eq!(plan.accrued_cents, 220);
        assert!(plan.exact_fee.is_none());
    }
}
