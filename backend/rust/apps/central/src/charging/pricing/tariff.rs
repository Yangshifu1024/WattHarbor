//! 当日分段和功率档位的定价精度与 Go 冻结快照保持一致。

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use time::{Duration, OffsetDateTime, UtcOffset, format_description::well_known::Rfc3339};

use super::{
    Amount, AmountPolicy, Error, Fee, MAX_RATE_CENTS, Meter, MeterSegment, Mode, default_value,
    regular_span,
};

const DECIMAL_SCALE: i128 = 10_000_000_000_000_000;
const BEIJING: UtcOffset = match UtcOffset::from_hms(8, 0, 0) {
    Ok(offset) => offset,
    Err(_) => panic!("固定 UTC+8 偏移有效"),
};

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default)]
pub(super) struct Period {
    #[serde(skip_serializing_if = "default_value")]
    pub(super) service_cents: i64,
    pub(super) end_minute: u16,
    #[serde(skip_serializing_if = "default_value")]
    pub(super) electric_cents: i64,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub(super) tiers: Vec<Tier>,
}

#[derive(Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(default)]
pub(super) struct Tier {
    pub(super) max_watts: u32,
    pub(super) electric_cents: i64,
    #[serde(skip_serializing_if = "default_value")]
    pub(super) service_cents: i64,
}

impl Period {
    fn equal_rate(&self, other: &Self) -> bool {
        self.electric_cents == other.electric_cents
            && self.service_cents == other.service_cents
            && self.tiers == other.tiers
    }

    fn tier(&self, power: u32) -> &Tier {
        self.tiers
            .iter()
            .find(|tier| power <= tier.max_watts)
            .unwrap_or_else(|| self.tiers.last().expect("已校验至少一档功率"))
    }
}

pub(super) fn validate(amount: &Amount, policy: &AmountPolicy) -> Result<(), Error> {
    let valid_cents = |cents| (0..=MAX_RATE_CENTS).contains(&cents);
    if policy.max_minutes > 4320
        || !(0..=i32::from(super::minutes_or_default(policy.max_minutes)))
            .contains(&policy.free_minutes)
        || !valid_cents(policy.min_electric_cents)
        || !matches!(
            amount.algorithm,
            Mode::ServerEnergy | Mode::ServerMaxPower | Mode::ServerRealtimePower
        )
        || !(1..=48).contains(&amount.periods.len())
    {
        return Err(Error::Invalid);
    }
    let mut end = 0;
    for period in &amount.periods {
        if period.end_minute <= end
            || period.end_minute > 1440
            || !valid_cents(period.electric_cents)
            || !valid_cents(period.service_cents)
        {
            return Err(Error::Invalid);
        }
        if amount.algorithm == Mode::ServerEnergy {
            if !period.tiers.is_empty() {
                return Err(Error::Invalid);
            }
        } else if period.electric_cents != 0
            || !(1..=8).contains(&period.tiers.len())
            || period
                .tiers
                .windows(2)
                .any(|pair| pair[0].max_watts >= pair[1].max_watts)
            || period.tiers.iter().any(|tier| {
                tier.max_watts > 9990
                    || !valid_cents(tier.electric_cents)
                    || !valid_cents(tier.service_cents)
            })
        {
            return Err(Error::Invalid);
        }
        end = period.end_minute;
    }
    if end != 1440 {
        return Err(Error::Invalid);
    }
    Ok(())
}

fn period_at(periods: &[Period], at: OffsetDateTime) -> &Period {
    let local = at.to_offset(BEIJING);
    let minute = u16::from(local.hour()) * 60 + u16::from(local.minute());
    &periods[periods.partition_point(|period| period.end_minute <= minute)]
}

fn boundary(at: OffsetDateTime, period: &Period) -> Option<OffsetDateTime> {
    let midnight = at
        .to_offset(BEIJING)
        .date()
        .midnight()
        .assume_offset(BEIJING);
    midnight.checked_add(Duration::minutes(i64::from(period.end_minute)))
}

fn uniform(periods: &[Period], start: OffsetDateTime, end: OffsetDateTime) -> bool {
    let first = period_at(periods, start);
    let mut next = boundary(start, first);
    while let Some(at) = next.filter(|at| *at < end) {
        let period = period_at(periods, at);
        if !period.equal_rate(first) {
            return false;
        }
        next = boundary(at, period);
    }
    true
}

/// 旧计价先将每段分钟保留 16 位小数，再用单价乘分钟数除以 60。
fn half_up(value: i128, denominator: i128) -> i128 {
    (value + denominator / 2) / denominator
}

#[derive(Default)]
struct Cost {
    electric: i128,
    service: i128,
}

impl Cost {
    fn add_power(&mut self, minutes: i128, tier: &Tier) {
        self.electric += half_up(minutes * i128::from(tier.electric_cents), 60);
        self.service += half_up(minutes * i128::from(tier.service_cents), 60);
    }
}

pub(super) fn price(amount: &Amount, policy: &AmountPolicy, meter: &Meter) -> Result<Fee, Error> {
    calculate(amount, policy, meter, false)
}

/// 预览额外返回逐段量价，分项账务仍走同一条计价路径。
pub(super) fn explain(amount: &Amount, policy: &AmountPolicy, meter: &Meter) -> Result<Fee, Error> {
    calculate(amount, policy, meter, true)
}

fn calculate(
    amount: &Amount,
    policy: &AmountPolicy,
    meter: &Meter,
    explain: bool,
) -> Result<Fee, Error> {
    validate(amount, policy)?;
    let minutes = regular_span(meter)?.whole_minutes();
    if meter.started_at.checked_to_offset(BEIJING).is_none()
        || meter.ended_at.checked_to_offset(BEIJING).is_none()
    {
        return Err(Error::Meter);
    }
    let mode = amount.algorithm;
    let periods = &amount.periods;
    let fallback = [MeterSegment {
        started_at: meter.started_at,
        ended_at: meter.ended_at,
        energy_wh: meter.charged_wh,
        peak_w: 0,
        power_w: None,
    }];
    let segments = if meter.segments.is_empty() {
        if matches!(mode, Mode::ServerRealtimePower | Mode::ServerEnergy)
            && !uniform(periods, meter.started_at, meter.ended_at)
        {
            return Err(Error::Meter);
        }
        &fallback[..]
    } else {
        &meter.segments
    };
    let mut cursor = meter.started_at;
    let mut energy = 0_u64;
    for sample in segments {
        if sample.started_at != cursor
            || sample.ended_at < sample.started_at
            || sample.ended_at > meter.ended_at
            || (sample.started_at == sample.ended_at && sample.energy_wh > 0)
            || (mode == Mode::ServerRealtimePower && sample.power_w.is_none())
            || (mode == Mode::ServerMaxPower
                && sample.peak_w == 0
                && sample.power_w.is_none()
                && meter.charged_wh > 0)
        {
            return Err(Error::Meter);
        }
        energy += u64::from(sample.energy_wh);
        cursor = sample.ended_at;
    }
    if cursor != meter.ended_at || energy != u64::from(meter.charged_wh) {
        return Err(Error::Meter);
    }
    if energy == 0 || (policy.free_minutes > 0 && minutes <= i64::from(policy.free_minutes)) {
        return Ok(Fee {
            basis: if explain {
                mode.server_basis().unwrap_or_default().into()
            } else {
                String::new()
            },
            ..Fee::default()
        });
    }
    let metered_until = meter.started_at + Duration::minutes(minutes);
    let mut cost = Cost::default();
    let mut peaks = BTreeMap::new();
    let mut fragments = Vec::new();
    for segment in segments {
        if mode == Mode::ServerEnergy {
            if !uniform(periods, segment.started_at, segment.ended_at) {
                return Err(Error::Meter);
            }
            let rate = period_at(periods, segment.started_at);
            let kwh = i128::from(segment.energy_wh) * (DECIMAL_SCALE / 1000);
            cost.electric += kwh * i128::from(rate.electric_cents);
            cost.service += kwh * i128::from(rate.service_cents);
            if explain {
                fragments.push(fragment(
                    (segment.started_at, segment.ended_at),
                    0,
                    kwh,
                    "度",
                    (rate.electric_cents, rate.service_cents),
                )?);
            }
            continue;
        }
        let power = if mode == Mode::ServerMaxPower {
            segment.peak_w
        } else {
            segment.power_w.unwrap_or_default()
        };
        let last = segment.ended_at.min(metered_until);
        let mut at = segment.started_at;
        while at < last {
            let rate = period_at(periods, at);
            let next = boundary(at, rate).map_or(last, |boundary| last.min(boundary));
            let minutes = half_up(
                (next - at).whole_nanoseconds() * DECIMAL_SCALE,
                60_000_000_000,
            );
            if mode == Mode::ServerMaxPower {
                let key = (at.to_offset(BEIJING).date(), rate.end_minute);
                let (elapsed, peak, _, _, end) = peaks.entry(key).or_insert((0, 0, rate, at, next));
                *elapsed += minutes;
                *peak = (*peak).max(power);
                *end = next;
            } else {
                let tier = rate.tier(power);
                cost.add_power(minutes, tier);
                if explain {
                    fragments.push(fragment(
                        (at, next),
                        power,
                        half_up(minutes, 60),
                        "小时",
                        (tier.electric_cents, tier.service_cents),
                    )?);
                }
            }
            at = next;
        }
    }
    for (_, (minutes, power, rate, start, end)) in peaks {
        let tier = rate.tier(power);
        cost.add_power(minutes, tier);
        if explain {
            fragments.push(fragment(
                (start, end),
                power,
                half_up(minutes, 60),
                "小时",
                (tier.electric_cents, tier.service_cents),
            )?);
        }
    }
    let to_cents = |value| i64::try_from(half_up(value, DECIMAL_SCALE)).map_err(|_| Error::Invalid);
    let electric = to_cents(cost.electric)?;
    let electric = if minutes > 0 {
        electric.max(policy.min_electric_cents)
    } else {
        electric
    };
    let mut fee = Fee::split(electric, to_cents(cost.service)?)?;
    if explain {
        fragments.sort_by_key(|(start, _)| *start);
        fee.fragments = fragments.into_iter().map(|(_, part)| part).collect();
        fee.basis = mode.server_basis().unwrap_or_default().into();
        fee.billable_wh = energy;
    }
    Ok(fee)
}

fn fragment(
    (start, end): (OffsetDateTime, OffsetDateTime),
    power: u32,
    quantity: i128,
    unit: &str,
    (electric, service): (i64, i64),
) -> Result<(OffsetDateTime, Value), Error> {
    let dec = |value| {
        let fixed = half_up(value, DECIMAL_SCALE / 1_000_000);
        let (whole, fraction) = (fixed / 1_000_000, fixed % 1_000_000);
        format!("{whole}.{fraction:06}")
    };
    Ok((
        start,
        json!({
            "started_at":start.format(&Rfc3339).map_err(|_| Error::Meter)?,
            "ended_at":end.format(&Rfc3339).map_err(|_| Error::Meter)?,
            "power_w":power,"quantity":dec(quantity),"unit":unit,
            "electric_rate":electric,"service_rate":service,
            "electric_cents":dec(quantity * i128::from(electric)),
            "service_cents":dec(quantity * i128::from(service)),
        }),
    ))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn segment(meter: &mut Meter, end: OffsetDateTime, energy_wh: u32, power_w: u32) {
        let start = meter
            .segments
            .last()
            .map_or(meter.started_at, |slice| slice.ended_at);
        meter.segments.push(MeterSegment {
            started_at: start,
            ended_at: end,
            energy_wh,
            peak_w: power_w,
            power_w: Some(power_w),
        });
    }

    #[test]
    fn matches_go_tariffs_at_beijing_boundary() {
        // 北京时间 09:30 开始，前后电价在 10:00 切换。
        let start = OffsetDateTime::parse(
            "2026-09-30T01:30:00Z",
            &time::format_description::well_known::Rfc3339,
        )
        .unwrap();
        let mut meter = Meter {
            review_required: false,
            started_at: start,
            ended_at: start + Duration::hours(1),
            charged_wh: 390,
            charged_seconds: 3600,
            segments: Vec::new(),
        };
        let midpoint = start + Duration::minutes(30);
        let end = meter.ended_at;
        segment(&mut meter, midpoint, 300, 600);
        segment(&mut meter, end, 90, 180);
        let tiers = |low| {
            vec![
                Tier {
                    max_watts: 200,
                    electric_cents: low,
                    service_cents: low / 2,
                },
                Tier {
                    max_watts: 1000,
                    electric_cents: 120,
                    service_cents: 60,
                },
            ]
        };
        let power = Amount {
            algorithm: Mode::ServerMaxPower,
            periods: vec![
                Period {
                    end_minute: 600,
                    tiers: tiers(80),
                    ..Period::default()
                },
                Period {
                    end_minute: 1440,
                    tiers: tiers(100),
                    ..Period::default()
                },
            ],
        };
        let result = price(&power, &AmountPolicy::default(), &meter).unwrap();
        assert_eq!(result, Fee::split(110, 55).unwrap());

        let energy = Amount {
            algorithm: Mode::ServerEnergy,
            periods: vec![
                Period {
                    end_minute: 600,
                    electric_cents: 60,
                    service_cents: 20,
                    tiers: Vec::new(),
                },
                Period {
                    end_minute: 1440,
                    electric_cents: 100,
                    service_cents: 30,
                    tiers: Vec::new(),
                },
            ],
        };
        meter.charged_wh = 1200;
        meter.segments[0].energy_wh = 400;
        meter.segments[1].energy_wh = 800;
        let result = price(&energy, &AmountPolicy::default(), &meter).unwrap();
        assert_eq!(result, Fee::split(104, 32).unwrap());
        meter.segments.clear();
        assert_eq!(
            price(&energy, &AmountPolicy::default(), &meter),
            Err(Error::Meter)
        );

        // 只有累计读数时，恰在换价点结束仍全部采用原费率，多一纳秒才跨价。
        meter.ended_at = midpoint;
        meter.charged_seconds = 1800;
        assert_eq!(
            price(&energy, &AmountPolicy::default(), &meter).unwrap(),
            Fee::split(72, 24).unwrap()
        );
        meter.ended_at += Duration::nanoseconds(1);
        assert_eq!(
            price(&energy, &AmountPolicy::default(), &meter),
            Err(Error::Meter)
        );
    }
}
