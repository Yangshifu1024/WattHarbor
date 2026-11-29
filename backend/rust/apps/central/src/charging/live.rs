//! 在线计量只用于展示，沿用冻结套餐和确定的报价规则预估费用。

use std::{collections::HashMap, time::Duration as Timeout};

use backend_infra::service_client::Client;
use serde::{Deserialize, Serialize};
use sqlx::{MySql, MySqlPool, QueryBuilder, types::Json};
use time::{Duration, OffsetDateTime};
use tokio::time::{Instant, timeout_at};

use super::{
    end::segments::{Observation, observe},
    evidence::{self, MAX_BATCH, Target},
    pricing::{self, Meter, Offer, RuleSpec},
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
struct Frozen {
    rule: Rule,
    offer: Option<Offer>,
}

#[derive(Deserialize)]
struct Rule {
    spec: RuleSpec,
}

pub(crate) struct TargetOrder<'a> {
    pub id: u64,
    pub device: &'a str,
    pub port: u8,
    pub started_at: OffsetDateTime,
}

type ResultView = (Option<Live>, &'static str);

/// 查询一笔已授权订单的心跳。
pub(crate) async fn read(
    pool: &MySqlPool,
    gateway: Option<&Client>,
    id: u64,
    device: &str,
    port: u8,
    start: OffsetDateTime,
) -> ResultView {
    read_batch(
        pool,
        gateway,
        &[TargetOrder {
            id,
            device,
            port,
            started_at: start,
        }],
    )
    .await
    .pop()
    .expect("单笔查询保留一个结果")
}

/// 每批最多取 20 笔订单的心跳，再按已取得计量的订单一次读取冻结方案和卡购买信息。
pub(crate) async fn read_batch(
    pool: &MySqlPool,
    gateway: Option<&Client>,
    orders: &[TargetOrder<'_>],
) -> Vec<ResultView> {
    let mut results: Vec<ResultView> = orders.iter().map(|_| (None, UNAVAILABLE)).collect();
    let Some(gateway) = gateway else {
        return results;
    };
    let now = OffsetDateTime::now_utc();
    let deadline = Instant::now() + Timeout::from_secs(4);
    let mut priced = Vec::new();
    for (batch, orders) in orders.chunks(MAX_BATCH).enumerate() {
        let targets: Vec<_> = orders
            .iter()
            .map(|order| Target {
                device_id: order.device,
                port_no: order.port,
                started_at: order.started_at,
                after_id: 0,
            })
            .collect();
        let pages = match timeout_at(deadline, evidence::read(gateway, &targets, now)).await {
            Ok(Ok(pages)) => pages,
            Ok(Err(cause)) => {
                tracing::warn!(%cause, "读取充电中计量证据失败");
                continue;
            }
            Err(_) => break,
        };
        for (index, (order, mut page)) in orders.iter().zip(pages).enumerate() {
            if !page.complete && !page.latest_only {
                let Ok(Ok(latest)) =
                    timeout_at(deadline, legacy_latest(gateway, targets[index], page, now)).await
                else {
                    continue;
                };
                page = latest;
            }
            let Some(Observation { meter, charged_mwh }) = observe(
                order.started_at,
                now,
                order.device,
                order.port,
                &page.samples,
            ) else {
                continue;
            };
            let index = batch * MAX_BATCH + index;
            results[index] = (
                Some(Live {
                    at: meter.ended_at,
                    stale: now - meter.ended_at > Duration::seconds(30),
                    kwh: f64::from(charged_mwh) / 1_000_000.0,
                    seconds: meter.charged_seconds,
                    fee: None,
                    fee_unavailable: if page.complete {
                        ""
                    } else {
                        "计量证据超过范围，费用待结算"
                    },
                }),
                "",
            );
            if page.complete {
                priced.push((index, order.id, meter));
            }
        }
    }
    if priced.is_empty() {
        return results;
    }
    let ids: Vec<_> = priced.iter().map(|(_, id, _)| *id).collect();
    match timeout_at(deadline, price_inputs(pool, &ids)).await {
        Ok(Ok((snapshots, cards))) => {
            for (index, id, meter) in priced {
                let view = results[index].0.as_mut().expect("只对已读取计量的订单估费");
                apply_price(view, &meter, snapshots.get(&id), cards.get(&id).copied());
            }
        }
        failed => {
            if let Ok(Err(cause)) = failed {
                tracing::warn!(%cause, "读取实时估算的冻结价格失败");
            }
            for (index, _, _) in priced {
                results[index].1 = UNAVAILABLE;
            }
        }
    }
    results
}

/// 旧版按事件 ID 升序返回历史页；只保留最新的本端口读数，未读完时不展示前页数据。
async fn legacy_latest(
    gateway: &Client,
    mut target: Target<'_>,
    mut page: evidence::Page,
    now: OffsetDateTime,
) -> anyhow::Result<evidence::Page> {
    let mut latest = None;
    loop {
        if let Some(sample) = page.samples.drain(..).rev().find(|e| {
            e.device_id == target.device_id
                && e.heartbeat_at()
                    .is_some_and(|at| (target.started_at..=now).contains(&at))
                && e.has_power(target.port_no).is_some()
        }) {
            latest = Some(sample);
        }
        if page.complete {
            page.samples = latest.into_iter().collect();
            page.complete = false;
            page.latest_only = true;
            return Ok(page);
        }
        target.after_id = page.next_after_id;
        page = evidence::read_pages(gateway, &[target], Some(4032))
            .await?
            .remove(0);
    }
}

fn apply_price(
    live: &mut Live,
    meter: &Meter,
    frozen: Option<&Frozen>,
    card: Option<CardPurchase>,
) {
    let Some(Frozen {
        rule,
        offer: Some(original_offer),
    }) = frozen
    else {
        live.fee_unavailable = "缺少订单计费快照";
        return;
    };
    let mut offer = original_offer.clone();
    if let Some((paid, minutes)) = card {
        let original = offer.price_cents;
        if original <= 0
            || paid <= 0
            || paid % original != 0
            || paid / original > i64::from(u16::MAX)
        {
            live.fee_unavailable = "刷卡购买记录待确认";
            return;
        }
        offer.purchase_count = (paid / original) as u16;
        offer.price_cents = paid;
        offer.duration_minutes = minutes;
    }
    match rule
        .spec
        .scheme
        .as_ref()
        .and_then(|scheme| pricing::price(scheme, &offer, meter).ok())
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
}

type CardPurchase = (i64, u16);

async fn price_inputs(
    pool: &MySqlPool,
    ids: &[u64],
) -> Result<(HashMap<u64, Frozen>, HashMap<u64, CardPurchase>), sqlx::Error> {
    let mut snapshots = QueryBuilder::<MySql>::new(
        "SELECT charge_order_id,pricing_snapshot FROM charge_order_pricing WHERE charge_order_id IN (",
    );
    let mut cards = QueryBuilder::<MySql>::new(
        "SELECT charge_order_id,paid_cents,purchased_minutes FROM card_charge WHERE charge_order_id IN (",
    );
    for query in [&mut snapshots, &mut cards] {
        let mut list = query.separated(",");
        for &id in ids {
            list.push_bind(id);
        }
        query.push(")");
    }
    let snapshots: Vec<(u64, Json<serde_json::Value>)> =
        snapshots.build_query_as().fetch_all(pool).await?;
    let cards: Vec<(u64, i64, u16)> = cards.build_query_as().fetch_all(pool).await?;
    Ok((
        snapshots
            .into_iter()
            .filter_map(|(id, Json(raw))| serde_json::from_value(raw).ok().map(|value| (id, value)))
            .collect(),
        cards
            .into_iter()
            .map(|(id, paid, minutes)| (id, (paid, minutes)))
            .collect(),
    ))
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::{Json as HttpJson, Router, routing::post};
    use serde_json::{Value, json};
    use time::format_description::well_known::Rfc3339;

    #[tokio::test]
    async fn incomplete_history_displays_current_port_reading_without_pricing_a_partial_page()
    -> anyhow::Result<()> {
        let now = OffsetDateTime::now_utc() - Duration::seconds(2);
        let start = now - Duration::hours(44);
        for legacy in [false, true] {
            let evidence = move |HttpJson(body): HttpJson<Value>| async move {
                let first = body["requests"][0]["after_id"] == 0;
                let old = legacy && first;
                let at = if old {
                    start + Duration::hours(42)
                } else {
                    now
                };
                let wh = if old { 1 } else { 15 };
                let sample = json!({"Type":"heartbeat","DeviceID":"board","ReceivedAt":at.format(&Rfc3339).unwrap(),
                    "ChargingPorts":[{"Port":1,"ChargedSeconds":(at-start).whole_seconds(),"ChargedMWh":wh*1000}]});
                HttpJson(
                    json!({"code":0,"data":{"evidence":[{"device_id":"board","port_no":1,"samples":[sample],
                    "complete":legacy && !first,"next_after_id":if old {10080} else {0},"latest_only":!legacy}]}}),
                )
            };
            let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await?;
            let gateway = Client::new(&format!("http://{}", listener.local_addr()?), "fixture")?;
            let server = tokio::spawn(async move {
                axum::serve(
                    listener,
                    Router::new().route("/api/v1/internal/charging-evidence", post(evidence)),
                )
                .await
            });
            let db =
                sqlx::mysql::MySqlPoolOptions::new().connect_lazy("mysql://localhost/unused")?;
            let (view, reason) = read(&db, Some(&gateway), 1, "board", 1, start).await;
            assert_eq!(reason, "");
            let view = view.unwrap();
            assert_eq!(view.at, now);
            assert_eq!(view.kwh, 0.015);
            assert_eq!(view.seconds, 44 * 3600);
            assert!(!view.stale);
            assert!(view.fee.is_none() && !view.fee_unavailable.is_empty());
            server.abort();
        }
        Ok(())
    }
}
