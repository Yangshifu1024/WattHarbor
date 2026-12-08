//! 扫描已购时长、金额预算及连续零功率，首写计费截止点后交给 Gateway 停机。

use std::{sync::Arc, time::Duration as Timeout};

use anyhow::{Context, Result, bail, ensure};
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
    end::segments::{Event, MAX_SESSION_SAMPLES, budget_meter},
    evidence::{self, Target},
    go_zero_time,
    pricing::{Offer, Rule, budget},
};

const GAP: Duration = Duration::seconds(30);
const STOP_INTERVAL: Timeout = Timeout::from_secs(10);
const SWEEP_TIMEOUT: Timeout = Timeout::from_secs(25);
// 每次只读一个端口。即使设备号需 JSON 转义，4,032 条单端口心跳也低于 4 MiB。
// 总扫描上限与原来的 8 × 10,080 行一致。
const PAGE_SIZE: usize = 4032;
const MAX_PAGES: usize = MAX_SESSION_SAMPLES / PAGE_SIZE;

#[derive(Clone)]
pub(crate) struct AutoStop {
    pool: MySqlPool,
    gateway: Option<Client>,
    clock: Arc<dyn Fn() -> OffsetDateTime + Send + Sync>,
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
    pub(crate) fn new(
        pool: MySqlPool,
        gateway: Option<Client>,
        clock: impl Fn() -> OffsetDateTime + Send + Sync + 'static,
    ) -> Self {
        Self {
            pool,
            gateway,
            clock: Arc::new(clock),
        }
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
        let mut cursor = 0;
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
                result = scanners.run("charge auto stop", async { self.sweep(&mut cursor).await.1 }) => {
                    if let Err(cause) = result {
                        tracing::warn!(%cause, "自动停机扫描等待重试");
                    }
                }
            }
        }
    }

    async fn sweep(&self, cursor: &mut u64) -> (usize, Result<()>) {
        let mut accepted = 0;
        let result = match timeout(SWEEP_TIMEOUT, self.scan(&mut accepted, cursor)).await {
            Ok(result) => result,
            Err(cause) => Err(cause).context("自动停机扫描超时"),
        };
        (accepted, result)
    }

    async fn scan(&self, accepted: &mut usize, cursor: &mut u64) -> Result<()> {
        let gateway = self.gateway.as_ref().context("未配置 Gateway 停机服务")?;
        let mut first_failure = None;

        loop {
            let orders = page(&self.pool, *cursor).await?;
            if orders.is_empty() {
                *cursor = 0;
                break;
            }
            for order in orders {
                // 超时取消时，下轮先处理后面的订单，走到末尾后再重试本单。
                *cursor = order.id;
                let result = if order.has_cutoff {
                    send_if_eligible(gateway, &order, true).await
                } else {
                    stop_order(&self.pool, gateway, order, self.clock.as_ref()).await
                };
                match result {
                    Ok(did_accept) => *accepted += usize::from(did_accept),
                    Err(cause) => {
                        first_failure
                            .get_or_insert(cause.context(format!("自动停机订单 {}", *cursor)));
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
    let mut cursor = 0;
    let (stopped, result) = service.sweep(&mut cursor).await;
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
         WHERE c.business_status='charging' AND c.started_at IS NOT NULL AND c.deleted_at IS NULL AND c.id>?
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

/// 按单个订单的事件游标读完计量证据；不使用失败或截断的序列做停机判断。
async fn complete_evidence(gateway: &Client, order: &Order) -> Result<Vec<Event>> {
    let mut samples = Vec::new();
    let mut target = Target {
        device_id: &order.device,
        port_no: order.port,
        started_at: order.start,
        after_id: 0,
    };
    for _ in 0..MAX_PAGES {
        let mut pages = evidence::read_pages(gateway, &[target], Some(PAGE_SIZE)).await?;
        let page = pages.pop().context("缺少自动停机心跳页")?;
        ensure!(
            samples.len() + page.samples.len() <= MAX_PAGES * PAGE_SIZE,
            "自动停机证据超过最大行数"
        );
        samples.extend(page.samples);
        if page.complete {
            return Ok(samples);
        }
        target.after_id = page.next_after_id;
    }
    bail!("自动停机证据超过最大页数")
}

async fn stop_order(
    pool: &MySqlPool,
    gateway: &Client,
    mut order: Order,
    clock: impl Fn() -> OffsetDateTime,
) -> Result<bool> {
    let now = clock();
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
    let deadline = deadline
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
        .filter(|cutoff| now >= cutoff.at);
    let cutoff = if let Some(cutoff) = deadline {
        cutoff
    } else {
        let samples = complete_evidence(gateway, &order).await?;
        let now = clock();
        if no_power(&samples, &order.device, order.port, now) {
            Cutoff {
                at: now,
                reason: "automatic_stop",
                fee: None,
            }
        } else if let Some(cutoff) = budget_cutoff(&order, &frozen, &samples, now) {
            cutoff
        } else {
            return Ok(false);
        }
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

#[cfg(test)]
mod integration;
