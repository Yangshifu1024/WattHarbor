//! 从 Gateway 恢复待处理卡事件，先冻结回复，再通过所在连接回包。

use std::sync::Arc;

use anyhow::{Context, Result, ensure};
use backend_infra::{diagnostics::Scanners, service_client::Client};
use protocol_dc589::platform::card_balance_units;
use reqwest::{Method, StatusCode};
use serde::{Deserialize, Serialize};
use serde_json::json;
use time::OffsetDateTime;
use tokio::time::{Duration, MissedTickBehavior, interval};
use tokio_util::sync::CancellationToken;
use uuid::Uuid;

use super::{Service, Swipe};
use crate::card;

#[derive(Deserialize)]
struct Queue {
    items: Vec<Delivery>,
}

#[derive(Deserialize)]
struct Delivery {
    event_key: String,
    payload: String,
    response: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Event {
    #[serde(rename = "EventID")]
    event_id: String,
    #[serde(rename = "DeviceID")]
    device_id: String,
    #[serde(rename = "SessionID")]
    session_id: [u8; 6],
    protocol: String,
    #[serde(rename = "Type")]
    kind: EventKind,
    port: u8,
    card_number: u32,
    #[serde(with = "time::serde::rfc3339")]
    received_at: OffsetDateTime,
}

#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
enum EventKind {
    CardSwipe,
    CardBalanceQuery,
}

#[derive(Serialize, Deserialize)]
struct Reply {
    accepted: bool,
    device_id: String,
    session: String,
    kind: ReplyKind,
    card_number: u32,
    balance_units: u16,
    invalid: bool,
}

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
enum ReplyKind {
    #[serde(rename = "")]
    None,
    CardBalance,
    CardDenied,
}

#[derive(Deserialize)]
struct Port {
    found: bool,
    #[serde(default)]
    port_code: String,
}

#[derive(Deserialize)]
struct Frozen {
    response_json: String,
}

#[derive(Deserialize)]
struct DeliveryResult {
    accepted: bool,
}

pub(super) async fn run(
    service: Service,
    gateway: Client,
    scanners: Arc<Scanners>,
    stop: CancellationToken,
) -> Result<()> {
    let mut tick = interval(Duration::from_secs(1));
    tick.set_missed_tick_behavior(MissedTickBehavior::Skip);
    loop {
        tokio::select! {
            biased;
            _ = stop.cancelled() => return Ok(()),
            _ = tick.tick() => {}
        }
        tokio::select! {
            biased;
            _ = stop.cancelled() => return Ok(()),
            result = scanners.run("card events",round(&service, &gateway)) => {
                if let Err(error) = result {
                    tracing::warn!(%error, "刷卡事件扫描未完成");
                }
            }
        }
    }
}

async fn round(service: &Service, gateway: &Client) -> Result<()> {
    let request = gateway.request(Method::GET, &["api", "v1", "internal", "card-events"]);
    let response = Client::send(request).await?;
    let queue: Queue = Client::bounded_json(response, StatusCode::OK, 8 << 20).await?;
    ensure!(queue.items.len() <= 100, "单批刷卡事件超过数量上限");
    for item in queue.items {
        match deliver(service, gateway, &item).await {
            Ok(()) => advance(gateway, &item.event_key, "done", "").await?,
            Err(error) => {
                tracing::warn!(%error, "刷卡事件延后重试");
                advance(
                    gateway,
                    &item.event_key,
                    "retry",
                    "刷卡处理或设备回复暂未完成",
                )
                .await?;
            }
        }
    }
    Ok(())
}

async fn deliver(service: &Service, gateway: &Client, item: &Delivery) -> Result<()> {
    let reply: Reply = if item.response.is_empty() {
        let event: Event = serde_json::from_str(&item.payload).context("刷卡载荷无法读取")?;
        ensure!(
            event.event_id == item.event_key
                && Uuid::parse_str(&event.event_id).is_ok()
                && !event.device_id.is_empty()
                && event.protocol == "dc589",
            "刷卡事件标识或协议不一致"
        );
        let reply = decide(service, gateway, event).await?;
        let request = gateway
            .request(Method::POST, &["api", "v1", "internal", "card-events", "decide-finish"])
            .json(&json!({"event_key": item.event_key, "response_json": serde_json::to_string(&reply)?}));
        let persisted: Frozen = Client::json(request).await?;
        serde_json::from_str(&persisted.response_json).context("已保存刷卡回复无法读取")?
    } else {
        serde_json::from_str(&item.response).context("已冻结刷卡回复无法读取")?
    };
    if !reply.accepted {
        let request = gateway
            .request(Method::POST, &["api", "v1", "internal", "cards", "reply"])
            .json(&reply);
        let result: DeliveryResult = Client::json(request).await?;
        ensure!(result.accepted, "Gateway 未确认写入设备回复");
    }
    Ok(())
}

async fn decide(service: &Service, gateway: &Client, event: Event) -> Result<Reply> {
    let mut reply = Reply {
        accepted: false,
        device_id: event.device_id,
        session: hex::encode(event.session_id),
        kind: ReplyKind::None,
        card_number: event.card_number,
        balance_units: 0,
        invalid: false,
    };
    let number = event.card_number.to_string();
    match event.kind {
        EventKind::CardSwipe => {
            reply.kind = ReplyKind::CardDenied;
            if event.port == u8::MAX {
                reply.invalid = true;
                return Ok(reply);
            }
            let request = gateway
                .request(Method::GET, &["api", "v1", "internal", "ports", "resolve"])
                .query(&[
                    ("device_id", reply.device_id.as_str()),
                    ("port_no", &event.port.to_string()),
                ]);
            let port: Port = Client::json(request).await?;
            ensure!(port.found && !port.port_code.is_empty(), "刷卡端口尚未开通");
            let input = Swipe {
                card_no: number.clone(),
                event_id: event.event_id,
                port_id: port.port_code,
                occurred_at: Some(event.received_at),
            };
            match service.apply(&input).await {
                Ok(operation) => {
                    ensure!(
                        Uuid::parse_str(&operation.operation_id).is_ok(),
                        "已受理刷卡缺少操作编号"
                    );
                    reply.accepted = true;
                    reply.kind = ReplyKind::None;
                    return Ok(reply);
                }
                Err(error) => {
                    let Some(insufficient) = error.declined() else {
                        return Err(error.into());
                    };
                    reply.invalid = !insufficient;
                }
            }
        }
        EventKind::CardBalanceQuery => {
            reply.kind = ReplyKind::CardBalance;
            if event.card_number == 0 {
                reply.invalid = true;
                return Ok(reply);
            }
        }
    }
    let balance = card::balance(&service.db, &number).await?;
    reply.invalid |= !balance.valid;
    reply.balance_units = card_balance_units(balance.balance_cents);
    Ok(reply)
}

async fn advance(gateway: &Client, event: &str, outcome: &str, error: &str) -> Result<()> {
    let request = gateway
        .request(
            Method::POST,
            &["api", "v1", "internal", "card-events", "advance"],
        )
        .json(&json!({"event_key":event,"outcome":outcome,"error":error}));
    Client::json::<serde_json::Value>(request).await?;
    Ok(())
}
