//! 在线计量只用于展示，沿用冻结套餐和确定的报价规则预估费用。

use std::time::Duration as Timeout;

use anyhow::ensure;
use backend_infra::service_client::Client;
use reqwest::{Method, StatusCode};
use serde::{Deserialize, Serialize};
use serde_json::json;
use sqlx::{MySqlPool, types::Json};
use time::{Duration, OffsetDateTime, format_description::well_known::Rfc3339};
use tokio::time::{Instant, timeout_at};

use super::{
    end::segments::{Event, MAX_SAMPLES, observe},
    pricing::{self, Offer, RuleSpec},
};

const UNAVAILABLE: &str = "设备计量暂不可读取";

#[derive(Serialize)]
pub(crate) struct Live {
    #[serde(with = "time::serde::rfc3339")]
    at: OffsetDateTime,
    stale: bool,
    kwh: f64,
    seconds: u32,
    #[serde(skip_serializing_if = "Option::is_none")]
    fee: Option<Fee>,
    #[serde(skip_serializing_if = "str::is_empty")]
    fee_unavailable: &'static str,
}

#[derive(Serialize)]
struct Fee {
    electric_cents: i64,
    service_cents: i64,
    total_cents: i64,
}

#[derive(Deserialize)]
struct Envelope {
    evidence: Vec<Evidence>,
}

#[derive(Deserialize)]
struct Evidence {
    device_id: String,
    port_no: u8,
    samples: Vec<Event>,
    complete: bool,
    next_after_id: u64,
}

#[derive(Deserialize)]
struct Frozen {
    rule: Rule,
    offer: Option<Offer>,
}

#[derive(Deserialize)]
struct Rule {
    spec: RuleSpec,
}

/// 查询一笔已授权订单的心跳。依赖失败保留之前已读取的展示数据。
pub(crate) async fn read(
    pool: &MySqlPool,
    gateway: Option<&Client>,
    id: u64,
    device: &str,
    port: u8,
    start: OffsetDateTime,
) -> (Option<Live>, &'static str) {
    let Some(gateway) = gateway else {
        return (None, UNAVAILABLE);
    };
    let now = OffsetDateTime::now_utc();
    let deadline = Instant::now() + Timeout::from_secs(4);
    let page = match timeout_at(deadline, evidence(gateway, device, port, start)).await {
        Ok(Ok(page)) => page,
        Ok(Err(cause)) => {
            tracing::warn!(%cause, "读取充电中计量证据失败");
            return (None, UNAVAILABLE);
        }
        Err(_) => return (None, UNAVAILABLE),
    };
    let Some(input) = observe(start, now, device, port, &page.samples) else {
        return (None, UNAVAILABLE);
    };
    let meter = input.meter;
    let mut live = Live {
        at: meter.ended_at,
        stale: now - meter.ended_at > Duration::seconds(30),
        kwh: f64::from(input.charged_mwh) / 1_000_000.0,
        seconds: meter.charged_seconds,
        fee: None,
        fee_unavailable: "",
    };
    if !page.complete {
        live.fee_unavailable = "计量证据超过范围，费用待结算";
        return (Some(live), "");
    }
    let inputs = timeout_at(deadline, price_inputs(pool, id)).await;
    let (frozen, card) = match inputs {
        Ok(Ok(values)) => values,
        Ok(Err(cause)) => {
            tracing::warn!(%cause, "读取实时估算的冻结价格失败");
            return (Some(live), UNAVAILABLE);
        }
        Err(_) => return (Some(live), UNAVAILABLE),
    };
    let Some(Frozen {
        rule,
        offer: Some(mut offer),
    }) = frozen
    else {
        live.fee_unavailable = "缺少订单计费快照";
        return (Some(live), "");
    };
    if let Some((paid, minutes)) = card {
        let original = offer.price_cents;
        if original <= 0
            || paid <= 0
            || paid % original != 0
            || paid / original > i64::from(u16::MAX)
        {
            live.fee_unavailable = "刷卡购买记录待确认";
            return (Some(live), "");
        }
        offer.purchase_count = (paid / original) as u16;
        offer.price_cents = paid;
        offer.duration_minutes = minutes;
    }
    match rule
        .spec
        .scheme
        .as_ref()
        .and_then(|scheme| pricing::price(scheme, &offer, &meter).ok())
    {
        Some(fee) => {
            live.fee = Some(Fee {
                electric_cents: fee.electric_cents,
                service_cents: fee.service_cents,
                total_cents: fee.total_cents,
            });
        }
        None => live.fee_unavailable = "计量不足以计算当前费用",
    }
    (Some(live), "")
}

async fn evidence(
    gateway: &Client,
    device: &str,
    port: u8,
    start: OffsetDateTime,
) -> anyhow::Result<Evidence> {
    let request = gateway.request(Method::POST, &["api", "v1", "internal", "charging-evidence"])
        .json(&json!({"requests": [{
            "device_id": device, "port_no": port, "started_at": start.format(&Rfc3339)?, "after_id": 0,
        }]}));
    let response = Client::send(request).await?;
    let mut reply: Envelope = Client::bounded_json(response, StatusCode::OK, 4 << 20).await?;
    ensure!(reply.evidence.len() == 1, "计量证据批次长度不符");
    let page = reply.evidence.pop().expect("已校验证据数量");
    ensure!(
        page.device_id == device
            && page.port_no == port
            && page.samples.len() <= MAX_SAMPLES
            && (page.complete || page.next_after_id > 0),
        "计量证据端口或分页无效",
    );
    Ok(page)
}

type CardPurchase = (i64, u16);

async fn price_inputs(
    pool: &MySqlPool,
    id: u64,
) -> Result<(Option<Frozen>, Option<CardPurchase>), sqlx::Error> {
    let raw: Option<Json<serde_json::Value>> = sqlx::query_scalar(
        "SELECT pricing_snapshot FROM charge_order_pricing WHERE charge_order_id = ?",
    )
    .bind(id)
    .fetch_optional(pool)
    .await?;
    let card: Option<CardPurchase> = sqlx::query_as(
        "SELECT paid_cents, purchased_minutes FROM card_charge WHERE charge_order_id = ?",
    )
    .bind(id)
    .fetch_optional(pool)
    .await?;
    Ok((
        raw.and_then(|Json(value)| serde_json::from_value(value).ok()),
        card,
    ))
}
