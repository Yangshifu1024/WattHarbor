//! 以订单冻结的套餐和费率结算，电量按实测分段，金额精确到分。

mod tariff;

use serde::{Deserialize, Serialize};
use serde_json::Value;
use time::{Duration, OffsetDateTime};

use crate::charging::{end::MeterSegment, go_zero_time};

const MAX_RATE_CENTS: i64 = 1_000_000;

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq, Default)]
#[serde(default)]
pub(super) struct Fee {
    pub basis: String,
    pub electric_cents: i64,
    pub service_cents: i64,
    pub total_cents: i64,
    pub billable_wh: u64,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub fragments: Vec<Value>,
}

impl Fee {
    pub(super) fn split(electric_cents: i64, service_cents: i64) -> Result<Self, Error> {
        if electric_cents < 0 || service_cents < 0 {
            return Err(Error::Invalid);
        }
        let total_cents = electric_cents
            .checked_add(service_cents)
            .ok_or(Error::Invalid)?;
        Ok(Self {
            electric_cents,
            service_cents,
            total_cents,
            ..Self::default()
        })
    }
}

#[derive(Debug, thiserror::Error, PartialEq, Eq)]
pub(super) enum Error {
    #[error("冻结计价配置无效")]
    Invalid,
    #[error("实测计量需要核实")]
    Meter,
}

#[derive(Clone, Deserialize, Serialize, PartialEq, Eq)]
pub(super) struct Meter {
    #[serde(default, skip_serializing_if = "is_false")]
    pub review_required: bool,
    #[serde(with = "time::serde::rfc3339")]
    pub started_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339")]
    pub ended_at: OffsetDateTime,
    pub charged_wh: u32,
    pub charged_seconds: u32,
    #[serde(
        default,
        deserialize_with = "crate::charging::end::optional_segments",
        skip_serializing_if = "Vec::is_empty"
    )]
    pub segments: Vec<MeterSegment>,
}

fn is_false(value: &bool) -> bool {
    !*value
}

#[derive(Clone, Copy, Default, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub(super) enum Mode {
    ServerRealtimePower,
    ServerMaxPower,
    ServerEnergy,
    DeviceDuration,
    DeviceEnergy,
    DevicePower,
    #[serde(other)]
    #[default]
    Invalid,
}

#[derive(Clone, Default, Deserialize)]
#[serde(default)]
pub(super) struct Offer {
    pub server_duration: bool,
    pub package_id: u64,
    pub purchase_count: u16,
    pub energy_wh: u32,
    pub id: u64,
    pub station_id: u64,
    pub name: String,
    pub mode: String,
    pub price_cents: i64,
    pub duration_minutes: u16,
}

impl Offer {
    pub(super) fn valid(&self) -> bool {
        (!self.server_duration || self.mode == "duration")
            && self.id > 0
            && self.station_id > 0
            && !self.name.is_empty()
            && (1..=MAX_RATE_CENTS * i64::from(self.purchase_count.max(1)))
                .contains(&self.price_cents)
            && match self.mode.as_str() {
                "amount" => self.duration_minutes == 0 && self.energy_wh == 0,
                "duration" => (1..=4320).contains(&self.duration_minutes) && self.energy_wh == 0,
                "energy" => {
                    self.duration_minutes == 0
                        && (1000..=65_000).contains(&self.energy_wh)
                        && self.energy_wh.is_multiple_of(1000)
                }
                _ => false,
            }
    }
}

#[derive(Deserialize)]
pub(super) struct Rule {
    pub rule_id: u64,
    pub station_id: u64,
    pub version: u32,
    pub spec: RuleSpec,
}

#[derive(Default, Deserialize)]
#[serde(default)]
pub(super) struct RuleSpec {
    pub mode: Mode,
    pub scheme: Option<Scheme>,
    pub time_charge: Option<TimeCharge>,
}

#[derive(Default, Deserialize)]
#[serde(default)]
pub(super) struct TimeCharge {
    pub max_minutes: u16,
    float_power_deci_watts: u16,
    float_seconds: u16,
}

#[derive(Default, Deserialize)]
#[serde(default)]
pub(super) struct Scheme {
    packages: Vec<Package>,
    amount: Option<Amount>,
    energy: Option<Energy>,
    policy: AmountPolicy,
    stop: TimeCharge,
    card: CardPolicy,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Package {
    id: u64,
    mode: String,
    price_cents: i64,
    minutes: u16,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Amount {
    algorithm: Mode,
    periods: Vec<tariff::Period>,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Energy {
    electric_cents: i64,
    service_cents: i64,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct AmountPolicy {
    free_minutes: i32,
    min_electric_cents: i64,
    max_minutes: u16,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct CardPolicy {
    max_minutes: u16,
}

pub(super) fn price(scheme: &Scheme, offer: &Offer, meter: &Meter) -> Result<Fee, Error> {
    if meter.review_required {
        return Err(Error::Meter);
    }
    let selected = scheme
        .packages
        .iter()
        .find(|p| p.id == offer.package_id)
        .ok_or(Error::Invalid)?;
    let count = i64::from(offer.purchase_count.max(1));
    if !offer.valid()
        || selected.price_cents.checked_mul(count) != Some(offer.price_cents)
        || selected.mode != offer.mode
        || scheme.card.max_minutes > 4320
        || (selected.mode == "duration"
            && i64::from(selected.minutes) * count != i64::from(offer.duration_minutes))
    {
        return Err(Error::Invalid);
    }
    if selected.mode != "amount"
        && (scheme.stop.max_minutes > 4320
            || scheme.stop.float_power_deci_watts > 500
            || scheme.stop.float_seconds > 10_800)
    {
        return Err(Error::Invalid);
    }
    match selected.mode.as_str() {
        "duration" => {
            let used = i64::from(meter.charged_seconds / 60).min(i64::from(offer.duration_minutes));
            let cents = offer.price_cents * used / i64::from(offer.duration_minutes);
            Fee::split(0, cents)
        }
        "energy" => {
            let rate = scheme.energy.as_ref().ok_or(Error::Invalid)?;
            let unit = rate
                .electric_cents
                .checked_add(rate.service_cents)
                .filter(|unit| *unit > 0)
                .ok_or(Error::Invalid)?;
            if rate.electric_cents < 0 || rate.service_cents < 0 {
                return Err(Error::Invalid);
            }
            let amount = (i128::from(meter.charged_wh) * i128::from(unit) / 1000)
                .min(i128::from(offer.price_cents));
            let electric = (amount * i128::from(rate.electric_cents) / i128::from(unit)) as i64;
            Fee::split(electric, amount as i64 - electric)
        }
        "amount" => {
            let amount = scheme.amount.as_ref().ok_or(Error::Invalid)?;
            if scheme.policy.max_minutes > 4320 {
                return Err(Error::Invalid);
            }
            let fee = tariff::price(amount, &scheme.policy, meter)?;
            let total = fee.total_cents.min(offer.price_cents);
            if total < fee.total_cents {
                let electric = (i128::from(fee.electric_cents) * i128::from(total)
                    / i128::from(fee.total_cents)) as i64;
                Fee::split(electric, total - electric)
            } else {
                Ok(fee)
            }
        }
        _ => Err(Error::Invalid),
    }
}

/// 截点落在段中时，按原规则只允许缩短可证实的功率计费段。
pub(super) fn cutoff(mode: Mode, meter: &mut Meter, at: OffsetDateTime) -> Result<(), Error> {
    if at >= meter.ended_at {
        return Ok(());
    }
    if at < meter.started_at {
        return Err(Error::Meter);
    }
    let seconds =
        u32::try_from((at - meter.started_at).whole_seconds()).map_err(|_| Error::Meter)?;
    if mode == Mode::DeviceDuration {
        meter.charged_seconds = meter.charged_seconds.min(seconds);
        meter.ended_at = at;
        return Ok(());
    }
    let mut segments = Vec::new();
    let mut energy = 0_u32;
    for original in meter.segments.iter().take_while(|s| s.started_at < at) {
        let mut segment = original.clone();
        if segment.ended_at > at {
            if matches!(mode, Mode::ServerEnergy | Mode::DeviceEnergy)
                || segment
                    .power_w
                    .is_none_or(|w| mode == Mode::ServerMaxPower && segment.peak_w > w)
            {
                return Err(Error::Meter);
            }
            segment.ended_at = at;
        }
        energy = energy.checked_add(segment.energy_wh).ok_or(Error::Meter)?;
        segments.push(segment);
    }
    if segments.last().is_none_or(|s| s.ended_at != at) {
        return Err(Error::Meter);
    }
    meter.segments = segments;
    meter.ended_at = at;
    meter.charged_seconds = seconds;
    meter.charged_wh = energy;
    Ok(())
}

fn regular_span(meter: &Meter) -> Result<Duration, Error> {
    let duration = meter.ended_at - meter.started_at;
    if meter.started_at == go_zero_time()
        || duration.is_negative()
        || duration > Duration::days(7)
        || Duration::seconds(i64::from(meter.charged_seconds)) > duration + Duration::minutes(5)
        || meter.segments.len() > 10080
    {
        return Err(Error::Meter);
    }
    Ok(duration)
}
