//! 冻结设备结束证据，提交中央事务后释放 Gateway 占用并确认事件。

use anyhow::{Context, Result, ensure};
use backend_infra::service_client::Client;
use reqwest::Method;
use serde::Deserialize;
use serde_json::{Value, json};
use sqlx::MySqlPool;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

use super::{
    EndMeter, EndResult, repo,
    segments::{Event, MAX_PAGE_SAMPLES, MAX_SESSION_SAMPLES, Measurements},
};
use crate::charging::{go_zero_time, sync::defer, unsigned};

#[derive(Deserialize)]
struct EventPage {
    items: Vec<QueuedEvent>,
    next_after_id: Option<u64>,
}

#[derive(Deserialize)]
struct QueuedEvent {
    id: u64,
    payload: String,
}

#[derive(Deserialize)]
struct Lookup {
    found: bool,
    command: Option<Command>,
}

#[derive(Deserialize)]
struct Command {
    command_id: String,
    stop_command_id: String,
    charge_order_id: u64,
    order_no: String,
    device_id: String,
    port_no: u8,
    port_id: Option<i64>,
    status: String,
    #[serde(default, with = "time::serde::rfc3339::option")]
    ack_at: Option<OffsetDateTime>,
}

#[derive(Deserialize)]
struct Frozen {
    payload: String,
}

#[derive(Deserialize)]
struct Release {
    released: bool,
    #[serde(default)]
    event_processed: bool,
}

pub(crate) async fn synchronize(pool: &MySqlPool, gateway: &Client) -> Result<()> {
    let page: EventPage =
        Client::json(gateway.request(Method::GET, &["api", "v1", "internal", "end-events"]))
            .await
            .context("读取待同步结束事件")?;
    ensure!(page.items.len() <= 50, "待同步结束事件超过原有批量");
    let mut processed = Vec::new();
    let mut failed = 0;
    for row in page.items {
        match apply(pool, gateway, &row).await {
            Ok(release) => {
                // 旧版 Gateway 仅归还端口，需要沿用独立的批量确认。
                if !release.event_processed {
                    processed.push(row.id);
                }
            }
            Err(error) => {
                failed += 1;
                let (category, cause) = match &error {
                    DeliveryError::Retry(error) => ("retry", Some(error)),
                    DeliveryError::Invalid => ("invalid", None),
                    DeliveryError::Dependency => ("dependency", None),
                    DeliveryError::Unknown => ("unknown", None),
                };
                tracing::debug!(
                    event_id = row.id,
                    category,
                    ?cause,
                    "结束事件等待重试或核实"
                );
                defer(gateway, "end", &row.id.to_string(), category).await;
            }
        }
    }
    if !processed.is_empty() {
        let mark = gateway
            .request(
                Method::POST,
                &["api", "v1", "internal", "device-events", "mark-processed"],
            )
            .json(&json!({"ids":processed}));
        let _: Value = Client::json(mark).await.context("Gateway 标记结束事件")?;
    }
    ensure!(failed == 0, "结束事件批次有 {failed} 条等待重试或核实");
    Ok(())
}

enum DeliveryError {
    Retry(anyhow::Error),
    Invalid,
    Dependency,
    Unknown,
}

impl From<anyhow::Error> for DeliveryError {
    fn from(error: anyhow::Error) -> Self {
        Self::Retry(error)
    }
}

async fn apply(
    pool: &MySqlPool,
    gateway: &Client,
    queued: &QueuedEvent,
) -> Result<Release, DeliveryError> {
    let end: Event = serde_json::from_str(&queued.payload).map_err(|_| DeliveryError::Invalid)?;
    let order_id = unsigned(&end.order_number)
        .filter(|id| *id > 0)
        .ok_or(DeliveryError::Invalid)?;
    if !matches!(end.consumer_type, 2 | 3) || end.ended_at == go_zero_time() {
        return Err(DeliveryError::Invalid);
    }
    let lookup = gateway.request(
        Method::GET,
        &[
            "api",
            "v1",
            "internal",
            "charge-commands",
            "by-order",
            &order_id.to_string(),
        ],
    );
    let lookup: Lookup = Client::json(lookup)
        .await
        .context("读取结束事件的启动命令")?;
    if !lookup.found {
        return Err(DeliveryError::Dependency);
    }
    let command = lookup.command.context("Gateway 未返回已找到的启动命令")?;
    let port_id = command
        .port_id
        .filter(|id| *id > 0)
        .ok_or(DeliveryError::Unknown)?;
    if command.charge_order_id != order_id
        || command.device_id != end.device_id
        || command.port_no != end.port
        || command.status != "acked"
    {
        return Err(DeliveryError::Unknown);
    }
    let (segments, paged) = read_segments(gateway, command.ack_at, queued.id, &end).await?;
    let candidate = EndResult {
        order_no: command.order_no,
        charge_order_id: order_id,
        start_command_id: command.command_id,
        stop_command_id: command.stop_command_id,
        device_id: end.device_id,
        port_no: end.port,
        port_id: port_id as u64,
        meter: EndMeter {
            segments,
            charged_wh: end.energy_wh,
            charged_seconds: end.charged_seconds,
            ended_at: end.ended_at,
            stop_reason: end.stop_reason,
        },
    };
    let mut result = freeze(gateway, queued.id, candidate, paged).await?;
    result.normalize_meter().context("核对冻结的结束回执")?;
    repo::apply(pool, &result)
        .await
        .context("Central 保存结束回执")?;
    let release = gateway
        .request(Method::POST, &["api", "v1", "internal", "ports", "release"])
        .json(&json!({"device_event_id":queued.id,"port_id":result.port_id,"order_no":result.order_no}));
    let release: Release = Client::json(release)
        .await
        .context("Gateway 释放结束端口")?;
    if !release.released {
        return Err(anyhow::anyhow!("Gateway 未确认端口释放").into());
    }
    Ok(release)
}

async fn read_segments(
    gateway: &Client,
    ack: Option<OffsetDateTime>,
    id: u64,
    end: &Event,
) -> Result<(Vec<super::MeterSegment>, bool)> {
    let Some(ack) = ack.filter(|_| end.started_at != go_zero_time()) else {
        return Ok((Vec::new(), false));
    };
    let mut meter = Measurements::for_end(ack, end);
    let mut after = 0;
    let mut count = 0;
    loop {
        let get = gateway
            .request(
                Method::GET,
                &[
                    "api",
                    "v1",
                    "internal",
                    "devices",
                    &end.device_id,
                    "meter-samples",
                ],
            )
            .query(&[
                ("ack_at", ack.format(&Rfc3339)?),
                ("end_at", end.received_at.format(&Rfc3339)?),
                ("end_id", id.to_string()),
                ("after_id", after.to_string()),
            ]);
        let page: EventPage = Client::json(get).await.context("读取设备会话的计量样本")?;
        count += page.items.len();
        let paged = page.next_after_id.is_some();
        ensure!(paged || after == 0, "计量分页能力在读取期间改变");
        if count > MAX_SESSION_SAMPLES || (!paged && count > MAX_PAGE_SAMPLES) {
            return Ok((Vec::new(), paged));
        }
        let mut last = after;
        for row in page.items {
            ensure!(row.id > last && row.id <= id, "计量页包含越界或乱序的事件");
            last = row.id;
            let sample: Event =
                serde_json::from_str(&row.payload).context("解码设备会话的计量样本")?;
            if let Some(builder) = &mut meter
                && builder.push(&sample).is_none()
            {
                meter = None;
            }
        }
        match page.next_after_id {
            Some(next) if next != 0 => {
                ensure!(next == last && next > after, "计量游标未前进");
                after = next;
            }
            _ => {
                return Ok((
                    meter
                        .as_mut()
                        .and_then(Measurements::finish)
                        .unwrap_or_default(),
                    paged,
                ));
            }
        }
    }
}

async fn freeze(
    gateway: &Client,
    id: u64,
    mut candidate: EndResult,
    paged: bool,
) -> Result<EndResult> {
    let mut payload = serde_json::to_string(&candidate)?;
    // 旧网关的冻结请求最多 65535 字符；支持完整会话分页的网关同时支持完整分段。
    if !paged && payload.chars().count() > 65_535 {
        candidate.meter.segments.clear();
        payload = serde_json::to_string(&candidate)?;
    }
    let freeze = gateway.request(
        Method::POST, &["api","v1","internal","charge-end-deliveries","freeze"]
    ).json(&json!({"device_event_id":id,"charge_order_id":candidate.charge_order_id,"payload":payload}));
    let frozen: Frozen = Client::json(freeze).await.context("Gateway 冻结结束证据")?;
    serde_json::from_str(&frozen.payload).context("读取冻结的结束证据")
}

#[cfg(test)]
mod tests;
