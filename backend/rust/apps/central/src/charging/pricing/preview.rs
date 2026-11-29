//! 只计算方案、结算和退款的模拟结果，复用实际结算规则。

use serde::Serialize;
use time::{Duration, OffsetDateTime};

use super::{
    Amount, AmountPolicy, Error, Fee, Meter, Mode, Offer, Package, Scheme, cutoff, price, tariff,
};

const INVALID: &str = "invalid quote input or pricing rule";
const EARLY: &str = "提前结束";
const FIRST_CARD: &str = "首次扣款并确认启动，设备按累计上限执行";

#[derive(Serialize)]
pub(crate) struct Preview<'a> {
    #[serde(
        with = "time::serde::rfc3339::option",
        skip_serializing_if = "Option::is_none"
    )]
    cutoff_at: Option<OffsetDateTime>,
    #[serde(skip_serializing_if = "Option::is_none")]
    wallet_after: Option<i64>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    operations: Vec<&'static str>,
    #[serde(skip_serializing_if = "Option::is_none")]
    raw_fee: Option<Fee>,
    #[serde(skip_serializing_if = "Option::is_none")]
    policy_fee: Option<Fee>,
    package: &'a Package,
    paid_cents: i64,
    settlement: Settlement,
    refund_cents: i64,
    status: &'static str,
    reason: &'static str,
}

#[derive(Default, Serialize)]
struct Settlement {
    mode: &'static str,
    executor: &'static str,
    electric_cents: i64,
    service_cents: i64,
    total_cents: i64,
    estimated: bool,
}

impl<'a> Preview<'a> {
    fn new(package: &'a Package) -> Self {
        Self {
            cutoff_at: None,
            wallet_after: None,
            operations: Vec::new(),
            raw_fee: None,
            policy_fee: None,
            package,
            paid_cents: package.price_cents,
            settlement: Settlement::default(),
            refund_cents: 0,
            status: "calculated",
            reason: EARLY,
        }
    }

    fn settle(
        &mut self,
        scheme: &Scheme,
        mut meter: Meter,
        count: u16,
    ) -> Result<(), &'static str> {
        let package = self.package;
        let amount = (package.mode == "amount")
            .then_some(scheme.amount.as_ref())
            .flatten();
        let (mode, executor) = mode_for(package, amount)?;
        if let Some(amount) = amount {
            let maximum = Duration::minutes(i64::from(scheme.policy.max_minutes));
            if meter.ended_at - meter.started_at >= maximum {
                self.reason = "达到最长时长";
                let limit = meter.started_at + maximum;
                if cutoff(amount.algorithm, &mut meter, limit).is_err() {
                    meter.review_required = true;
                }
            }
            if !meter.review_required
                && let Some(prefix) =
                    paid_prefix(amount, &scheme.policy, &meter, package.price_cents)
            {
                self.cutoff_at = Some(prefix.ended_at);
                meter = prefix;
            }
        }
        self.paid_cents = package.price_cents * i64::from(count);
        let offer = Offer {
            id: 100 + package.id,
            package_id: package.id,
            station_id: 1,
            name: package.name.clone(),
            mode: package.mode.clone(),
            price_cents: self.paid_cents,
            duration_minutes: package.minutes * count,
            purchase_count: count,
            server_duration: count > 1,
            energy_wh: u32::from(package.kwh) * 1000,
            ..Offer::default()
        };
        let fee = match price(scheme, &offer, &meter) {
            Ok(fee) => fee,
            Err(Error::Meter) => {
                self.status = "meter_review";
                self.reason = "无法可靠计算／待核对";
                return Ok(());
            }
            Err(Error::Invalid) => return Err(INVALID),
        };
        self.settlement = Settlement {
            mode,
            executor,
            electric_cents: fee.electric_cents,
            service_cents: fee.service_cents,
            total_cents: fee.total_cents,
            estimated: false,
        };
        if let Some(amount) = amount {
            self.raw_fee = tariff::explain(amount, &AmountPolicy::default(), &meter).ok();
            self.policy_fee = tariff::explain(amount, &scheme.policy, &meter).ok();
        }
        self.refund_cents = self.paid_cents - fee.total_cents;
        if fee.total_cents >= self.paid_cents {
            self.reason = "套餐用尽／余额耗尽";
        }
        Ok(())
    }
}

fn mode_for(
    package: &Package,
    amount: Option<&Amount>,
) -> Result<(&'static str, &'static str), &'static str> {
    match package.mode.as_str() {
        "duration" => Ok(("device_duration", "device")),
        "energy" => Ok(("device_energy", "device")),
        "amount" => {
            let code = match amount.map(|amount| amount.algorithm) {
                Some(Mode::ServerRealtimePower) => "server_realtime_power",
                Some(Mode::ServerMaxPower) => "server_max_power",
                Some(Mode::ServerEnergy) => "server_energy",
                _ => return Err(INVALID),
            };
            Ok((code, "server"))
        }
        _ => Err(INVALID),
    }
}

/// 费用触顶只使用实际分段的结束时刻，保持与实际证据一致。
fn paid_prefix(amount: &Amount, policy: &AmountPolicy, meter: &Meter, paid: i64) -> Option<Meter> {
    let mut prefix = Meter {
        review_required: false,
        started_at: meter.started_at,
        ended_at: meter.started_at,
        charged_wh: 0,
        charged_seconds: 0,
        segments: Vec::new(),
    };
    for segment in &meter.segments {
        prefix.ended_at = segment.ended_at;
        prefix.charged_seconds =
            u32::try_from((prefix.ended_at - prefix.started_at).whole_seconds()).ok()?;
        prefix.charged_wh = prefix.charged_wh.checked_add(segment.energy_wh)?;
        prefix.segments.push(segment.clone());
        let fee = tariff::price(amount, policy, &prefix).ok()?;
        if fee.total_cents >= paid {
            return Some(prefix);
        }
    }
    None
}

pub(crate) fn preview<'a>(
    scheme: &'a mut Scheme,
    package_id: u64,
    meter: Meter,
    scenario: &str,
    wallet: i64,
) -> Result<Preview<'a>, &'static str> {
    scheme.normalize();
    scheme.validate_input()?;
    let package = scheme
        .packages
        .iter()
        .find(|package| package.id == package_id)
        .ok_or("请选择方案内套餐")?;
    let mut result = Preview::new(package);
    match scenario {
        "" => result.settle(scheme, meter, 1)?,
        "start_failed" => {
            result.reason = "明确未启动，全额退款";
            result.refund_cents = package.price_cents;
        }
        "start_unknown" => {
            result.status = "confirming";
            result.reason = "启动确认中：查询／重放同一操作，保留端口占用";
        }
        "card_extend" | "card_failed" | "card_unknown" => {
            if package.mode != "duration" || scheme.card.package_id != package.id {
                return Err("请选择明确指定的刷卡时长套餐");
            }
            if wallet < package.price_cents {
                result.status = "rejected";
                result.reason = "首次刷卡余额不足，不扣费不启动";
                return Ok(result);
            }
            let paid_twice = 2 * package.price_cents;
            let (count, operation) = if wallet < paid_twice
                || u32::from(package.minutes) * 2 > u32::from(scheme.card.max_minutes)
            {
                (1, "余额或累计上限不足，整次拒绝加时")
            } else if scenario == "card_failed" {
                (1, "服务器拒绝本次加时，事务回滚，无扣款，原时长不变")
            } else if scenario == "card_unknown" {
                result.paid_cents = paid_twice;
                result.status = "confirming";
                result.reason = "模拟事务提交后应答丢失：按同一事件编号查询，不再次扣款";
                result.operations = vec![FIRST_CARD, "查询同一事件的事务结果，重试不再次扣款"];
                result.wallet_after = Some(wallet - result.paid_cents);
                return Ok(result);
            } else {
                (2, "服务器在同一事务中扣款并增加购买时长")
            };
            result.settle(scheme, meter, count)?;
            result.settlement.executor = "server";
            result.operations = vec![FIRST_CARD, operation];
            result.wallet_after = Some(wallet - result.settlement.total_cents);
        }
        _ => return Err("预览状态无效"),
    }
    Ok(result)
}
