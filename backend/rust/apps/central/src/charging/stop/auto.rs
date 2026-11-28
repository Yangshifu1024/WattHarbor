//! 扫描已购时长、金额预算及连续零功率，首写计费截止点后交给 Gateway 停机。

use std::{collections::HashMap, sync::Arc, time::Duration as Timeout};

use anyhow::{Context, Result, ensure};
use axum::{
    Extension, Router, extract::State, http::StatusCode, middleware, response::Response,
    routing::post,
};
use backend_infra::{
    diagnostics::Scanners,
    http::{RequestId, authenticate, respond, token_digest},
    service_client::Client,
};
use serde::Deserialize;
use serde_json::{Value, json};
use sqlx::{MySqlPool, Row, mysql::MySqlRow, types::Json};
use time::{Duration, OffsetDateTime, PrimitiveDateTime};
use tokio::time::{Instant, MissedTickBehavior, interval_at, timeout};
use tokio_util::sync::CancellationToken;

use super::{repo, request};
use crate::charging::{
    end::segments::{Event, budget_meter},
    evidence::{self, MAX_BATCH, Target},
    go_zero_time,
    pricing::{Offer, Rule, budget},
};

const GAP: Duration = Duration::seconds(30);
const STOP_INTERVAL: Timeout = Timeout::from_secs(10);
const SWEEP_TIMEOUT: Timeout = Timeout::from_secs(25);
const MAX_PAGES: usize = 8;

#[derive(Clone)]
pub(crate) struct AutoStop {
    pool: MySqlPool,
    gateway: Option<Client>,
}

struct Order {
    id: u64,
    number: String,
    user: u64,
    device: String,
    port: u8,
    start: OffsetDateTime,
    snapshot: Option<Json<Value>>,
    has_cutoff: bool,
}

#[derive(Deserialize)]
struct Frozen {
    rule: Option<Rule>,
    offer: Offer,
}

struct Cutoff {
    at: OffsetDateTime,
    reason: &'static str,
    fee: Option<(i64, i64)>,
}

impl AutoStop {
    pub(crate) fn new(pool: MySqlPool, gateway: Option<Client>) -> Self {
        Self { pool, gateway }
    }

    pub(crate) fn router(&self, token: &str) -> Router {
        Router::new()
            .route("/api/v1/internal/charge-orders/auto-stop", post(dispatch))
            .route_layer(middleware::from_fn_with_state(
                token_digest(token),
                authenticate,
            ))
            .with_state(self.clone())
    }

    pub(crate) async fn run(self, scanners: Arc<Scanners>, stop: CancellationToken) -> Result<()> {
        let mut timer = interval_at(Instant::now() + STOP_INTERVAL, STOP_INTERVAL);
        timer.set_missed_tick_behavior(MissedTickBehavior::Skip);
        loop {
            tokio::select! {
                biased;
                _ = stop.cancelled() => return Ok(()),
                _ = timer.tick() => {}
            }
            tokio::select! {
                biased;
                _ = stop.cancelled() => return Ok(()),
                result = scanners.run("charge auto stop", async { self.sweep().await.1 }) => {
                    if let Err(cause) = result {
                        tracing::warn!(%cause, "自动停机扫描等待重试");
                    }
                }
            }
        }
    }

    async fn sweep(&self) -> (usize, Result<()>) {
        let mut accepted = 0;
        let result = match timeout(SWEEP_TIMEOUT, self.scan(&mut accepted)).await {
            Ok(result) => result,
            Err(cause) => Err(cause).context("自动停机扫描超时"),
        };
        (accepted, result)
    }

    async fn scan(&self, accepted: &mut usize) -> Result<()> {
        let gateway = self.gateway.as_ref().context("未配置 Gateway 停机服务")?;
        let mut first_failure = None;
        let mut cursor = 0;
        let now = OffsetDateTime::now_utc();
        loop {
            let orders = page(&self.pool, cursor).await?;
            let Some(last) = orders.last() else { break };
            cursor = last.id;
            let mut pending = Vec::new();
            for order in orders {
                if order.has_cutoff {
                    match request(gateway, &order.number, order.user, "auto").await {
                        Ok(_) => *accepted += 1,
                        Err(cause) => {
                            first_failure.get_or_insert_with(|| {
                                anyhow::Error::new(cause).context("从截止点恢复停机")
                            });
                        }
                    }
                } else {
                    pending.push(order);
                }
            }
            let evidence = complete_evidence(gateway, &pending).await?;
            for order in pending {
                let samples = evidence
                    .get(&order.id)
                    .map(Vec::as_slice)
                    .unwrap_or_default();
                match stop_order(&self.pool, gateway, order, samples, now).await {
                    Ok(did_accept) => *accepted += usize::from(did_accept),
                    Err(cause) => {
                        first_failure.get_or_insert(cause);
                    }
                }
            }
        }
        first_failure.map_or(Ok(()), Err)
    }
}

async fn dispatch(
    State(service): State<AutoStop>,
    Extension(id): Extension<RequestId>,
) -> Response {
    let (stopped, result) = service.sweep().await;
    let data = json!({"stopped":stopped});
    match result {
        Ok(()) => respond(&id, StatusCode::OK, 0, "ok", data),
        Err(cause) => {
            tracing::warn!(%cause, "内网自动停机扫描等待重试");
            respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "auto stop sweep incomplete; retry scheduled",
                data,
            )
        }
    }
}

async fn page(pool: &MySqlPool, cursor: u64) -> Result<Vec<Order>, sqlx::Error> {
    sqlx::query(
        "SELECT c.id,c.order_no,c.user_id,c.device_id,c.port_no,c.started_at,p.pricing_snapshot,
                b.cutoff_at IS NOT NULL AS has_cutoff
         FROM charge_order c LEFT JOIN charge_order_pricing p ON p.charge_order_id=c.id
         LEFT JOIN charge_billing_cutoff b ON b.charge_order_id=c.id
         WHERE c.status='charging' AND c.started_at IS NOT NULL AND c.deleted_at IS NULL AND c.id>?
         ORDER BY c.id LIMIT 100",
    )
    .bind(cursor)
    .try_map(|row: MySqlRow| {
        Ok(Order {
            id: row.try_get("id")?,
            number: row.try_get("order_no")?,
            user: row.try_get("user_id")?,
            device: row.try_get("device_id")?,
            port: row.try_get("port_no")?,
            start: row
                .try_get::<PrimitiveDateTime, _>("started_at")?
                .assume_utc(),
            snapshot: row.try_get("pricing_snapshot")?,
            has_cutoff: row.try_get("has_cutoff")?,
        })
    })
    .fetch_all(pool)
    .await
}

/// 收齐本页全部心跳后才判定新增停机，游标必须严格前进。
async fn complete_evidence(gateway: &Client, orders: &[Order]) -> Result<HashMap<u64, Vec<Event>>> {
    let mut output: HashMap<u64, Vec<Event>> = HashMap::new();
    for group in orders.chunks(MAX_BATCH) {
        let mut targets: Vec<_> = group
            .iter()
            .map(|order| {
                (
                    order.id,
                    Target {
                        device_id: &order.device,
                        port_no: order.port,
                        started_at: order.start,
                        after_id: 0,
                    },
                )
            })
            .collect();
        for _ in 0..MAX_PAGES {
            if targets.is_empty() {
                break;
            }
            let queries: Vec<_> = targets.iter().map(|(_, query)| *query).collect();
            let pages = evidence::read(gateway, &queries)
                .await
                .context("读取自动停机心跳")?;
            targets = targets
                .into_iter()
                .zip(pages)
                .filter_map(|((id, mut target), page)| {
                    output.entry(id).or_default().extend(page.samples);
                    target.after_id = page.next_after_id;
                    (!page.complete).then_some((id, target))
                })
                .collect();
        }
        ensure!(targets.is_empty(), "自动停机证据超过最大页数");
    }
    Ok(output)
}

async fn stop_order(
    pool: &MySqlPool,
    gateway: &Client,
    mut order: Order,
    samples: &[Event],
    now: OffsetDateTime,
) -> Result<bool> {
    let Some(Json(raw)) = order.snapshot.take() else {
        return Ok(false);
    };
    let Ok(mut frozen) = serde_json::from_value::<Frozen>(raw) else {
        return Ok(false);
    };
    if !frozen.offer.valid() {
        return Ok(false);
    }
    if frozen.offer.mode == "duration" {
        let purchased: Option<u16> = sqlx::query_scalar(
            "SELECT purchased_minutes FROM card_charge WHERE charge_order_id = ?",
        )
        .bind(order.id)
        .fetch_optional(pool)
        .await?;
        if let Some(minutes) = purchased.filter(|minutes| *minutes > 0) {
            frozen.offer.duration_minutes = minutes;
            if now >= order.start + Duration::minutes(i64::from(minutes)) {
                let eligible = repo::freeze_card_deadline(pool, order.id, now).await?;
                return send_if_eligible(gateway, &order, eligible).await;
            }
        }
    }
    let deadline = match frozen.offer.mode.as_str() {
        "duration" => Some((frozen.offer.duration_minutes, "duration_exhausted")),
        "amount" => frozen
            .rule
            .as_ref()
            .and_then(|rule| rule.spec.time_charge.as_ref())
            .filter(|time| time.max_minutes > 0)
            .map(|time| (time.max_minutes, "duration_limit")),
        _ => None,
    };
    let cutoff = deadline
        .and_then(|(minutes, reason)| {
            order
                .start
                .checked_add(Duration::minutes(i64::from(minutes)))
                .map(|at| Cutoff {
                    at,
                    reason,
                    fee: None,
                })
        })
        .filter(|cutoff| now >= cutoff.at)
        .or_else(|| {
            no_power(samples, &order.device, order.port, now).then_some(Cutoff {
                at: now,
                reason: "automatic_stop",
                fee: None,
            })
        })
        .or_else(|| budget_cutoff(&order, &frozen, samples, now));
    let Some(cutoff) = cutoff else {
        return Ok(false);
    };
    let eligible = repo::freeze_auto(pool, order.id, cutoff.at, cutoff.reason, cutoff.fee).await?;
    send_if_eligible(gateway, &order, eligible).await
}

fn budget_cutoff(
    order: &Order,
    frozen: &Frozen,
    samples: &[Event],
    now: OffsetDateTime,
) -> Option<Cutoff> {
    if frozen.offer.mode != "amount" {
        return None;
    }
    let rule = frozen.rule.as_ref()?;
    let meter = budget_meter(order.start, now, &order.device, order.port, samples, GAP)?;
    match budget::reached(rule, &frozen.offer, &meter) {
        Ok(Some(plan)) => {
            let fee = plan
                .exact_fee
                .map(|fee| (fee.electric_cents, fee.service_cents));
            tracing::info!(
                order_id = order.id,
                lower_cents = plan.accrued_cents,
                exact = fee.is_some(),
                "达到充电金额预算"
            );
            Some(Cutoff {
                at: meter.ended_at,
                reason: "budget_exhausted",
                fee,
            })
        }
        Ok(None) => None,
        Err(cause) => {
            tracing::warn!(order_id = order.id, %cause, "充电计量不足以判定预算");
            None
        }
    }
}

async fn send_if_eligible(gateway: &Client, order: &Order, eligible: bool) -> Result<bool> {
    if eligible {
        request(gateway, &order.number, order.user, "auto").await?;
    }
    Ok(eligible)
}

/// 零功率窗口只覆盖有效心跳，无读数、超时和时间回退均使当前累计失效。
fn no_power(samples: &[Event], device: &str, port: u8, now: OffsetDateTime) -> bool {
    let mut last: Option<OffsetDateTime> = None;
    let mut since = None;
    for sample in samples {
        let Some(at) = sample.heartbeat_at() else {
            continue;
        };
        if at == go_zero_time() || at > now {
            return false;
        }
        if last.is_some_and(|last| at <= last) {
            since = None;
            continue;
        }
        if last.is_some_and(|last| at - last > GAP) {
            since = None;
        }
        last = Some(at);
        if sample.device_id != device || sample.has_power(port) != Some(false) {
            since = None;
        } else if since.is_none() {
            since = Some(at);
        }
    }
    last.zip(since)
        .is_some_and(|(last, start)| now - last <= GAP && last - start >= Duration::minutes(1))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn event(base: OffsetDateTime, secs: i64, power: Option<u32>) -> Event {
        let at = base + Duration::seconds(secs);
        let meter = power.map(|watts| json!({"Port":1,"PowerDeciWatts":watts}));
        serde_json::from_value(json!({
            "Type":"heartbeat", "ReceivedAt":at.format(&time::format_description::well_known::Rfc3339).unwrap(),
            "DeviceID":"fixture", "ChargingPorts":meter.into_iter().collect::<Vec<_>>(),
        })).unwrap()
    }

    #[test]
    fn requires_sixty_seconds_of_fresh_zero_power_on_the_same_port() {
        let base = OffsetDateTime::from_unix_timestamp(1_792_000_000).unwrap();
        let at = |seconds| base + Duration::seconds(seconds);
        let read = |seconds, power| event(base, seconds, power);
        let baseline = [read(0, Some(0)), read(30, Some(0)), read(60, Some(0))];
        assert!(no_power(&baseline, "fixture", 1, at(90)));
        assert!(!no_power(&baseline, "fixture", 1, at(91)));
        assert!(!no_power(&baseline, "fixture", 2, at(60)));
        assert!(!no_power(&baseline, "other", 1, at(60)));
        assert!(!no_power(&baseline, "fixture", 1, at(59)));
        for invalid in [None, Some(1)] {
            let samples = [read(0, Some(0)), read(30, invalid), read(60, Some(0))];
            assert!(!no_power(&samples, "fixture", 1, at(60)));
        }
        let skipped = [read(0, Some(0)), read(31, Some(0)), read(61, Some(0))];
        assert!(!no_power(&skipped, "fixture", 1, at(61)));
        let reordered = [
            read(0, Some(0)),
            read(30, Some(0)),
            read(5, Some(0)),
            read(60, Some(0)),
        ];
        assert!(!no_power(&reordered, "fixture", 1, at(60)));
    }
}
