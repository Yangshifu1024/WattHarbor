use protocol_dc589::{ChargingBandReport, Frame, FrameError, charging_band};

use super::DECIWATT_NANOS_PER_MWH;
use super::{ActiveCharge, Duration, Quota, Settings};

/// 从当前主板参数提取计量和停机所用的规则。
pub(super) struct ChargingRules {
    /// 依档位升序的功率上限，单位 W，首个零值结束档位表。
    tier_watts: [u16; 5],
    /// 各档剩余额度的调整比例。
    tier_ratios: [u8; 5],
    /// 本地投币、离线卡的 BB 金额，单位分。
    pub(super) amount_cents: u16,
    /// 拔出或功率低于阈值时触发移除计时。
    pub(super) removal: DetectionRule,
    /// 开启充满自停时，低功率区间触发浮充计时。
    pub(super) full: Option<DetectionRule>,
}

/// 连续处于判定功率区间的停止条件。
#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) struct DetectionRule {
    /// 闭区间上限，单位 0.1 W。
    power_deciwatts: u16,
    /// 条件保持的时长。
    hold: Duration,
}

impl From<&Settings> for ChargingRules {
    fn from(settings: &Settings) -> Self {
        let table = settings.parameters.table();
        Self {
            tier_watts: table.tier_watts,
            tier_ratios: table.tier_ratio_percent,
            amount_cents: table.card_amount_cents,
            removal: DetectionRule {
                power_deciwatts: settings.remove_power_deciwatts,
                hold: Duration::from_secs(u64::from(table.remove_seconds)),
            },
            full: (table.stop_when_full == 1).then_some(DetectionRule {
                power_deciwatts: table.float_deci_watts,
                hold: Duration::from_secs(u64::from(table.float_seconds)),
            }),
        }
    }
}

/// 当前连续检测区间的起点，以订单已用时表示。
#[derive(Default)]
pub(super) struct Detection {
    /// 进入移除检测区间的时刻。
    pub(super) removed_since: Option<Duration>,
    /// 进入浮充区间的时刻。
    pub(super) floating_since: Option<Duration>,
}

impl Detection {
    /// 在订单启动、状态恢复、配置及功率变化时更新连续区间。
    pub(super) fn update(
        &mut self,
        elapsed: Duration,
        power: u16,
        connected: bool,
        rules: &ChargingRules,
    ) {
        if !connected || power <= rules.removal.power_deciwatts {
            self.removed_since.get_or_insert(elapsed);
        } else {
            self.removed_since = None;
        }
        if power > 0 && rules.full.is_some_and(|rule| power <= rule.power_deciwatts) {
            self.floating_since.get_or_insert(elapsed);
        } else {
            self.floating_since = None;
        }
    }

    /// 返回最早达到的设备停机条件。两项同时达到时沿用 Go 的浮充优先级。
    pub(super) fn deadline(&self, rules: &ChargingRules) -> Option<(Duration, u8)> {
        let full = self
            .floating_since
            .zip(rules.full)
            .map(|(since, rule)| (since.saturating_add(rule.hold), 2));
        let removed = self
            .removed_since
            .map(|since| (since.saturating_add(rules.removal.hold), 1));
        full.into_iter()
            .chain(removed)
            .min_by_key(|&(elapsed, _)| elapsed)
    }
}

impl ActiveCharge {
    /// 普通时长和电量订单只升档。按 Go 的整瓦档位阈值和峰值调整剩余额度。
    pub(super) fn update_band(
        &mut self,
        power: u16,
        elapsed: Duration,
        rules: &ChargingRules,
    ) -> Result<Option<Frame>, FrameError> {
        if !matches!(self.authorization.mode, 0 | 1) || elapsed < Duration::from_secs(1) {
            return Ok(None);
        }
        let mut band = 1;
        for (index, watts) in rules
            .tier_watts
            .into_iter()
            .take_while(|&watts| watts != 0)
            .enumerate()
        {
            band = (index + 1) as u8;
            if u32::from(self.peak) <= u32::from(watts) * 10 {
                break;
            }
        }
        if band <= self.band {
            return Ok(None);
        }
        let before = self.meter(power, elapsed).remaining_seconds / 60;
        let ratio = |band: u8| match rules.tier_ratios[usize::from(band - 1)] {
            0 => 100,
            value => u32::from(value),
        };
        let previous = ratio(self.band);
        let next = ratio(band);
        self.quota = match self.quota {
            Quota::Duration(limit) => {
                let remaining = limit.saturating_sub(elapsed).saturating_mul(next) / previous;
                Quota::Duration(elapsed.saturating_add(remaining))
            }
            Quota::EnergyMwh(target) => {
                let delivered = self.energy_at(power, elapsed) / DECIWATT_NANOS_PER_MWH;
                let remaining = u128::from(target).saturating_sub(delivered);
                let adjusted =
                    delivered.saturating_add(remaining * u128::from(next) / u128::from(previous));
                Quota::EnergyMwh(adjusted.min(u128::from(u32::MAX)) as u32)
            }
        };
        let after = self.meter(power, elapsed).remaining_seconds / 60;
        let report = charging_band(&ChargingBandReport {
            port: self.authorization.port,
            band_before: self.band,
            band_after: band,
            minutes_before: before as u16,
            minutes_after: after as u16,
            power_deciwatts: power,
        })?;
        self.band = band;
        Ok(Some(report))
    }
}
