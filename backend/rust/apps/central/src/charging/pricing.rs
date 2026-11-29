//! 以订单冻结的套餐和费率结算，电量按实测分段，金额精确到分。

pub(super) mod budget;
mod catalogue;
mod presentation;
mod preview;
mod tariff;

pub(crate) use catalogue::{
    ActiveRuleError, CardQuote, Catalogue, CheckoutError, CheckoutQuote, Estimate, active_rule,
    first_package_spec,
};
pub(crate) use presentation::Presentation;
pub(crate) use preview::preview;

use serde::{Deserialize, Serialize};
use serde_json::Value;
use time::{Duration, OffsetDateTime};

use crate::charging::{end::MeterSegment, go_zero_time};

const MAX_RATE_CENTS: i64 = 1_000_000;

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq, Default)]
#[serde(default)]
pub(crate) struct Fee {
    pub basis: String,
    pub electric_cents: i64,
    pub service_cents: i64,
    pub total_cents: i64,
    pub billable_wh: u64,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub fragments: Vec<Value>,
}

impl Fee {
    pub(crate) fn split(electric_cents: i64, service_cents: i64) -> Result<Self, Error> {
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

    fn cap(self, limit: i64) -> Result<Self, Error> {
        if self.total_cents <= limit {
            return Ok(self);
        }
        let electric = (i128::from(self.electric_cents) * i128::from(limit)
            / i128::from(self.total_cents)) as i64;
        Self::split(electric, limit - electric)
    }
}

#[derive(Debug, thiserror::Error, PartialEq, Eq)]
pub(crate) enum Error {
    #[error("冻结计价配置无效")]
    Invalid,
    #[error("实测计量需要核实")]
    Meter,
}

#[derive(Clone, Deserialize, Serialize, PartialEq, Eq)]
pub(crate) struct Meter {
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

#[derive(Clone, Copy, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub(crate) enum Mode {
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

impl Mode {
    pub(crate) fn known(code: &str) -> bool {
        matches!(
            code,
            "server_realtime_power"
                | "server_max_power"
                | "server_energy"
                | "device_duration"
                | "device_energy"
                | "device_power"
        )
    }

    fn server_basis(self) -> Option<&'static str> {
        match self {
            Self::ServerRealtimePower => Some("realtime_power"),
            Self::ServerMaxPower => Some("max_power"),
            Self::ServerEnergy => Some("energy"),
            _ => None,
        }
    }
}

#[derive(Default, Serialize)]
pub(crate) struct ProtocolCapabilities {
    pub reports_energy: bool,
    pub reports_segmented_power: bool,
    stop_when_full: bool,
    max_minutes: u16,
    duration: bool,
    energy: bool,
    online_card: bool,
}

pub(crate) fn protocol_capabilities(adapter: &str) -> Result<ProtocolCapabilities, String> {
    if adapter != "dc589" {
        return Err(format!("不支持的设备协议：{adapter}"));
    }
    Ok(ProtocolCapabilities {
        reports_energy: true,
        reports_segmented_power: true,
        stop_when_full: true,
        max_minutes: 4320,
        duration: true,
        energy: true,
        online_card: true,
    })
}

/// 与 Go 的编码顺序及 HTML 转义兼容，用于审计及发布请求摘要。
pub(crate) fn go_json(value: &impl Serialize) -> Result<String, serde_json::Error> {
    Ok(serde_json::to_string(value)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029"))
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default)]
pub(crate) struct Offer {
    #[serde(skip_serializing_if = "default_value")]
    pub server_duration: bool,
    #[serde(skip_serializing_if = "default_value")]
    pub package_id: u64,
    #[serde(skip_serializing_if = "default_value")]
    pub purchase_count: u16,
    #[serde(skip_serializing_if = "default_value")]
    pub energy_wh: u32,
    #[serde(skip_serializing_if = "default_value")]
    max_minutes: u16,
    #[serde(skip_serializing_if = "String::is_empty")]
    device_id: String,
    pub id: u64,
    pub station_id: u64,
    pub name: String,
    pub mode: String,
    pub price_cents: i64,
    pub duration_minutes: u16,
}

impl Offer {
    pub(crate) fn valid(&self) -> bool {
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
pub(crate) struct Rule {
    pub rule_id: u64,
    pub station_id: u64,
    pub version: u32,
    pub spec: RuleSpec,
}

#[derive(Default, Deserialize)]
#[serde(default)]
pub(crate) struct RuleSpec {
    pub mode: Mode,
    pub scheme: Option<Scheme>,
    pub time_charge: Option<TimeCharge>,
    electric: Option<ElectricLine>,
    free_minutes: i32,
    min_electric_cents: i64,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct ElectricLine {
    basis: String,
    periods: Vec<tariff::Period>,
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default)]
pub(crate) struct TimeCharge {
    stop_when_full: bool,
    #[serde(skip_serializing_if = "default_value")]
    pub max_minutes: u16,
    #[serde(skip_serializing_if = "default_value")]
    float_power_deci_watts: u16,
    #[serde(skip_serializing_if = "default_value")]
    float_seconds: u16,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default)]
pub(crate) struct Scheme {
    pub(crate) name: String,
    pub(crate) remark: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    amount: Option<Amount>,
    #[serde(skip_serializing_if = "Option::is_none")]
    energy: Option<Energy>,
    packages: Vec<Package>,
    policy: AmountPolicy,
    stop: TimeCharge,
    card: CardPolicy,
    pub(crate) display: Display,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default)]
pub(crate) struct Package {
    id: u64,
    name: String,
    mode: String,
    price_cents: i64,
    #[serde(skip_serializing_if = "default_value")]
    minutes: u16,
    #[serde(skip_serializing_if = "default_value")]
    kwh: u16,
}

impl Package {
    pub(crate) fn card_duration(&self) -> Option<(u16, i64)> {
        (self.mode == "duration" && self.minutes > 0 && self.price_cents > 0)
            .then_some((self.minutes, self.price_cents))
    }
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default)]
struct Amount {
    algorithm: Mode,
    periods: Vec<tariff::Period>,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default)]
struct Energy {
    electric_cents: i64,
    service_cents: i64,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default)]
struct AmountPolicy {
    free_minutes: i32,
    min_electric_cents: i64,
    max_minutes: u16,
    loss_rate_bp: i32,
    channel_bp: i32,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default)]
struct CardPolicy {
    package_id: u64,
    max_minutes: u16,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default)]
pub(crate) struct Display {
    show_energy: bool,
    show_power: bool,
    show_tariff: bool,
    pub show_fee_split: bool,
    fee_split_inline: bool,
    pub show_fee_on_end: bool,
    show_method: bool,
    show_rule: bool,
    hide_unit: bool,
}

fn default_value<T: Default + PartialEq>(value: &T) -> bool {
    *value == T::default()
}

impl Scheme {
    pub(crate) fn normalize(&mut self) {
        self.policy.max_minutes = minutes_or_default(self.policy.max_minutes);
        self.card.max_minutes = minutes_or_default(self.card.max_minutes);
        if self.policy.channel_bp == 0 {
            self.policy.channel_bp = 10_000;
        }
    }

    fn validate(&self) -> Result<(), Error> {
        self.validate_input().map_err(|_| Error::Invalid)
    }

    /// 运营接口与导入共用的方案校验，返回可向操作员公开的原因。
    pub(crate) fn validate_input(&self) -> Result<(), &'static str> {
        let maximum = minutes_or_default(self.policy.max_minutes);
        let card_maximum = minutes_or_default(self.card.max_minutes);
        if !(1..=64).contains(&self.name.chars().count()) || self.remark.chars().count() > 255 {
            return Err("请填写方案名称（最多64字）及有效说明");
        }
        if !(1..=99).contains(&self.packages.len()) {
            return Err("请配置1～99个支付套餐");
        }
        if !(60..=4320).contains(&maximum) || !(60..=4320).contains(&card_maximum) {
            return Err("金额与刷卡时长上限须为1～72小时");
        }
        if !(0..=i32::from(maximum)).contains(&self.policy.free_minutes)
            || !(0..=MAX_RATE_CENTS).contains(&self.policy.min_electric_cents)
        {
            return Err("免费时长或最低电费无效");
        }
        if self.policy.loss_rate_bp != 0 || !matches!(self.policy.channel_bp, 0 | 10000) {
            return Err("损耗与渠道系数组合规则尚未确认，当前请关闭损耗并使用1倍系数");
        }
        if let Some(amount) = &self.amount {
            if amount.algorithm.server_basis().is_none() {
                return Err("金额模式须选择最大功率、实时功率或电量算法");
            }
            tariff::validate(amount, &self.policy)
                .map_err(|_| "请完整填写全天时段及电费、服务费，功率档位须递增")?;
        }
        if let Some(energy) = &self.energy
            && (!(0..=MAX_RATE_CENTS).contains(&energy.electric_cents)
                || !(0..=MAX_RATE_CENTS).contains(&energy.service_cents)
                || energy.electric_cents + energy.service_cents == 0)
        {
            return Err("请填写设备电量的固定电费与服务费单价");
        }
        let mut ids = std::collections::BTreeSet::new();
        let mut has_amount = false;
        let mut has_energy = false;
        let mut has_card = self.card.package_id == 0;
        for package in &self.packages {
            if !(1..=99).contains(&package.id)
                || !ids.insert(package.id)
                || !(1..=64).contains(&package.name.chars().count())
            {
                return Err("套餐编号须唯一（1～99），名称不能为空");
            }
            match package.mode.as_str() {
                "amount" => {
                    has_amount = true;
                    if self.amount.is_none()
                        || package.minutes != 0
                        || package.kwh != 0
                        || package.price_cents < self.policy.min_electric_cents
                        || !(1..=MAX_RATE_CENTS).contains(&package.price_cents)
                    {
                        return Err("金额套餐须绑定金额算法，价格不能低于最低电费");
                    }
                }
                "duration" => {
                    if !(1..=4320).contains(&package.minutes)
                        || package.kwh != 0
                        || !(1..=MAX_RATE_CENTS).contains(&package.price_cents)
                    {
                        return Err("时长套餐须填写价格与1～4320分钟");
                    }
                    if self.card.package_id == package.id {
                        has_card = true;
                        if package.minutes > card_maximum {
                            return Err("刷卡套餐不能超过累计上限");
                        }
                    }
                }
                "energy" => {
                    has_energy = true;
                    let Some(energy) = &self.energy else {
                        return Err("电量套餐须为1～65整数度并配置固定单价");
                    };
                    if !(1..=65).contains(&package.kwh) || package.minutes != 0 {
                        return Err("电量套餐须为1～65整数度并配置固定单价");
                    }
                    let expected =
                        i64::from(package.kwh) * (energy.electric_cents + energy.service_cents);
                    if package.price_cents != expected || package.price_cents > MAX_RATE_CENTS {
                        return Err("电量套餐价格必须由度数及电费、服务费自动计算");
                    }
                }
                _ => return Err("套餐仅支持金额、时长、电量"),
            }
        }
        if (self.amount.is_some() && !has_amount) || (self.energy.is_some() && !has_energy) {
            return Err("已启用的模式必须配置支付套餐");
        }
        if !has_card {
            return Err("刷卡须明确选择一个已有时长套餐");
        }
        Ok(())
    }

    pub(crate) fn offers(&self, id: u64, station: u64, device: &str) -> Result<Vec<Offer>, Error> {
        self.packages
            .iter()
            .map(|package| {
                let offer = id
                    .checked_mul(100)
                    .and_then(|value| value.checked_add(package.id))
                    .ok_or(Error::Invalid)?;
                Ok(Offer {
                    id: offer,
                    package_id: package.id,
                    station_id: station,
                    device_id: device.to_owned(),
                    name: package.name.clone(),
                    mode: package.mode.clone(),
                    price_cents: package.price_cents,
                    duration_minutes: package.minutes,
                    energy_wh: u32::from(package.kwh) * 1000,
                    max_minutes: minutes_or_default(self.policy.max_minutes),
                    ..Offer::default()
                })
            })
            .collect()
    }
}

fn minutes_or_default(value: u16) -> u16 {
    if value == 0 { 600 } else { value }
}

pub(crate) fn price(scheme: &Scheme, offer: &Offer, meter: &Meter) -> Result<Fee, Error> {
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
            tariff::price(amount, &scheme.policy, meter)?.cap(offer.price_cents)
        }
        _ => Err(Error::Invalid),
    }
}

/// 截点落在段中时，按原规则只允许缩短可证实的功率计费段。
pub(crate) fn cutoff(mode: Mode, meter: &mut Meter, at: OffsetDateTime) -> Result<(), Error> {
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
        || meter.segments.len() > super::end::segments::MAX_SESSION_SAMPLES + 1
    {
        return Err(Error::Meter);
    }
    Ok(duration)
}
