//! 从订单冻结快照恢复对外资费与展示配置。

use serde::{Deserialize, Serialize};
use serde_json::Value;

use super::{Display, Mode, Offer, Scheme};

#[derive(Default, Serialize)]
pub(crate) struct Presentation {
    #[serde(skip_serializing_if = "Option::is_none")]
    display: Option<Display>,
    #[serde(skip_serializing_if = "Option::is_none")]
    offer: Option<Value>,
    #[serde(skip_serializing_if = "Option::is_none")]
    tariff: Option<Value>,
    #[serde(skip_serializing_if = "Option::is_none")]
    tariff_lines: Option<Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    rule_description: Option<String>,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Snapshot {
    rule: Rule,
    offer: Option<Offer>,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Rule {
    spec: Spec,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Spec {
    scheme: Option<Scheme>,
    display: Option<Display>,
}

impl Presentation {
    pub(crate) fn from_snapshot(value: Value) -> Self {
        let Ok(Snapshot { rule, offer }) = serde_json::from_value(value) else {
            return Self::default();
        };
        let Some(scheme) = rule.spec.scheme else {
            return Self::default();
        };
        let visibility = rule.spec.display.unwrap_or_default();
        let tariff_lines = visibility
            .show_tariff
            .then(|| labels(&scheme, offer.as_ref()));
        Self {
            offer: Some(serde_json::to_value(offer).expect("套餐可序列化")),
            tariff: visibility
                .show_tariff
                .then(|| serde_json::to_value(scheme.amount.as_ref()).expect("资费可序列化")),
            tariff_lines,
            rule_description: visibility.show_rule.then_some(scheme.remark),
            display: Some(scheme.display),
        }
    }
}

fn labels(scheme: &Scheme, offer: Option<&Offer>) -> Vec<String> {
    let Some(offer) = offer else {
        return Vec::new();
    };
    let yuan = |cents: i64| cents as f64 / 100.0;
    if offer.mode == "duration" {
        return vec![format!(
            "套餐 ¥{:.2} / {}分钟，按实际完整分钟结算",
            yuan(offer.price_cents),
            offer.duration_minutes
        )];
    }
    if offer.mode == "energy"
        && let Some(energy) = &scheme.energy
    {
        return vec![format!(
            "电费 ¥{:.2} / 度 · 服务费 ¥{:.2} / 度",
            yuan(energy.electric_cents),
            yuan(energy.service_cents)
        )];
    }
    let Some(amount) = &scheme.amount else {
        return Vec::new();
    };
    let mut output = Vec::new();
    let mut begin = 0;
    for period in &amount.periods {
        let end = period.end_minute;
        let span = format!(
            "{:02}:{:02}～{:02}:{:02}",
            begin / 60,
            begin % 60,
            end / 60,
            end % 60
        );
        if amount.algorithm == Mode::ServerEnergy {
            output.push(format!(
                "{span} · 电费 ¥{:.2} / 度 · 服务费 ¥{:.2} / 度",
                yuan(period.electric_cents),
                yuan(period.service_cents)
            ));
        } else {
            let mut low = 0_u64;
            for tier in &period.tiers {
                output.push(format!(
                    "{span} · {low}～{} W · 电费 ¥{:.2} / 小时 · 服务费 ¥{:.2} / 小时",
                    tier.max_watts,
                    yuan(tier.electric_cents),
                    yuan(tier.service_cents)
                ));
                low = u64::from(tier.max_watts) + 1;
            }
        }
        begin = end;
    }
    output
}
