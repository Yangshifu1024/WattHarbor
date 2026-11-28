//! 在线刷卡请求校验、设备条件及扣款结果重放。

mod delivery;
mod repo;
mod start;

use std::sync::Arc;

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{DefaultBodyLimit, State, rejection::BytesRejection},
    http::StatusCode,
    middleware,
    response::Response,
    routing::post,
};
use backend_infra::{
    diagnostics::Scanners,
    http::{RequestId, authenticate, bad_request, respond, token_digest},
    service_client::Client,
};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::MySqlPool;
use time::{Duration, OffsetDateTime};
use tokio_util::sync::CancellationToken;

use crate::{
    charging::pricing::{Catalogue, CheckoutError},
    discovery::{self, Discovery},
    snowflake, wallet,
};

#[derive(Clone)]
struct Service {
    db: MySqlPool,
    discovery: Discovery,
    catalogue: Catalogue,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Swipe {
    card_no: String,
    event_id: String,
    port_id: String,
    #[serde(with = "time::serde::rfc3339::option")]
    occurred_at: Option<OffsetDateTime>,
}

#[derive(Serialize)]
struct Operation {
    operation_id: String,
    device_id: String,
    event_id: String,
    charge_order_id: u64,
    card_id: u64,
    kind: String,
    price_cents: i64,
    minutes: u16,
    status: String,
}

#[derive(Debug, thiserror::Error)]
enum Error {
    #[error("刷卡事件已过期，不创建新扣款")]
    Expired,
    #[error("设备离线或端口无效")]
    Offline,
    #[error("设备已暂停服务，不接受新的刷卡启动或加时")]
    Paused,
    #[error("当前没有可用充电方案")]
    NoPricing,
    #[error("{0}")]
    Lookup(&'static str, #[source] anyhow::Error),
    #[error("刷卡不可用：卡状态、余额、端口、累计上限或设备确认状态不满足要求")]
    Declined(bool),
    #[error(transparent)]
    Storage(#[from] sqlx::Error),
    #[error(transparent)]
    Wallet(#[from] wallet::Error),
    #[error(transparent)]
    Number(#[from] snowflake::Error),
}

impl Error {
    fn declined(&self) -> Option<bool> {
        match self {
            Self::Declined(insufficient) => Some(*insufficient),
            Self::Expired
            | Self::Offline
            | Self::Paused
            | Self::NoPricing
            | Self::Storage(sqlx::Error::RowNotFound) => Some(false),
            _ => None,
        }
    }
}

pub(crate) async fn run(
    db: MySqlPool,
    discovery: Discovery,
    catalogue: Catalogue,
    gateway: Client,
    scanners: Arc<Scanners>,
    stop: CancellationToken,
) -> anyhow::Result<()> {
    delivery::run(
        Service {
            db,
            discovery,
            catalogue,
        },
        gateway,
        scanners,
        stop,
    )
    .await
}

pub(super) fn router(
    db: MySqlPool,
    discovery: Discovery,
    catalogue: Catalogue,
    token: &str,
) -> Router {
    Router::new()
        .route(
            "/api/v1/internal/cards/swipe",
            post(receive).layer(DefaultBodyLimit::max(16 << 10)),
        )
        .route_layer(middleware::from_fn_with_state(
            token_digest(token),
            authenticate,
        ))
        .with_state(Service {
            db,
            discovery,
            catalogue,
        })
}

async fn receive(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let request = body
        .ok()
        .and_then(|body| serde_json::from_slice::<Swipe>(&body).ok());
    let Some(input) = request.filter(|input| {
        discovery::code_valid(&input.port_id)
            && !input.card_no.trim().is_empty()
            && input.card_no.len() <= 64
            && !input.event_id.trim().is_empty()
            && input.event_id.len() <= 128
    }) else {
        return bad_request(&id, "刷卡事件、卡号、端口无效", &[]);
    };
    match service.apply(&input).await {
        Ok(operation) => respond(&id, StatusCode::OK, 0, "ok", operation),
        Err(cause) => failure(&id, cause),
    }
}

impl Service {
    async fn apply(&self, input: &Swipe) -> Result<Operation, Error> {
        if let Some(previous) = repo::replay(&self.db, input)
            .await
            .map_err(|error| Error::Lookup("刷卡事件暂不可读取", error.into()))?
        {
            return Ok(previous);
        }
        let now = OffsetDateTime::now_utc();
        if input
            .occurred_at
            .is_none_or(|at| now - at > Duration::seconds(30) || at > now + Duration::seconds(1))
        {
            return Err(Error::Expired);
        }
        let scan = self
            .discovery
            .lookup(&input.port_id)
            .await
            .map_err(|error| {
                tracing::debug!(%error, "刷卡端口暂不可读取");
                Error::Offline
            })?;
        let port = scan
            .port
            .filter(|port| {
                scan.kind == "port"
                    && port.online
                    && port.port_id == input.port_id
                    && port.device_id == scan.device_id
                    && port.port_no > 0
            })
            .ok_or(Error::Offline)?;
        if scan.device_status != "enabled" {
            return Err(Error::Paused);
        }
        let adapter = self
            .catalogue
            .adapter(scan.station_id, &port.device_id)
            .await
            .map_err(|error| Error::Lookup("设备协议能力暂不可读取", error.into()))?;
        if adapter != "dc589" {
            return Err(Error::Lookup(
                "设备协议能力暂不可读取",
                anyhow::anyhow!("未登记的设备协议"),
            ));
        }
        let active: bool =
            sqlx::query_scalar("SELECT EXISTS (SELECT 1 FROM card_charge WHERE active_port = ?)")
                .bind(&port.port_id)
                .fetch_one(&self.db)
                .await
                .map_err(|error| Error::Lookup("当前刷卡订单暂不可读取", error.into()))?;
        let quote = if active {
            None
        } else {
            Some(
                self.catalogue
                    .card(scan.station_id, &port.device_id)
                    .await
                    .map_err(|error| match error {
                        CheckoutError::Pricing => Error::NoPricing,
                        CheckoutError::Offer => Error::Declined(false),
                        other => Error::Lookup("方案暂不可读取", other.into()),
                    })?,
            )
        };
        repo::apply(&self.db, input, &port, scan.station_id, quote).await
    }
}

fn failure(id: &RequestId, cause: Error) -> Response {
    let message = cause.to_string();
    let (status, code, message, data) = match &cause {
        Error::Expired | Error::Offline | Error::Paused | Error::NoPricing => {
            (StatusCode::CONFLICT, 2009, message.as_str(), Value::Null)
        }
        Error::Declined(insufficient) => (
            StatusCode::CONFLICT,
            2009,
            message.as_str(),
            json!({"insufficient_balance": insufficient}),
        ),
        Error::Storage(sqlx::Error::RowNotFound) => (
            StatusCode::CONFLICT,
            2009,
            "刷卡不可用：卡状态、余额、端口、累计上限或设备确认状态不满足要求",
            json!({"insufficient_balance": false}),
        ),
        Error::Lookup(message, error) => {
            tracing::warn!(%error, "刷卡查询未完成");
            (StatusCode::SERVICE_UNAVAILABLE, 5001, *message, Value::Null)
        }
        _ => {
            tracing::warn!(%cause, "刷卡结果暂不可读取");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "刷卡操作结果暂不可读取，请按同一事件编号查询",
                Value::Null,
            )
        }
    };
    respond(id, status, code, message, data)
}
