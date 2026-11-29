//! 后台订单时间线与完整计量过程分页。

use std::time::Duration;

use anyhow::ensure;
use axum::{
    Extension, Router,
    extract::{Path, RawQuery, State, rejection::PathRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::get,
};
use backend_infra::{
    http::{RequestId, respond},
    service_client::Client,
};
use reqwest::Method;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySqlPool, Row};
use time::{Date, Month, OffsetDateTime, PrimitiveDateTime};

use super::{Service, bad_request, failure, require_permission, resource::path_id};

const PROCESS_UNAVAILABLE: &str = "充电过程暂时无法读取，请稍后重试";
const MAX_POINTS: u16 = 2000;

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/orders/{id}/timeline", get(timeline))
        .route("/api/v1/admin/orders/{id}/process", get(process))
}

#[derive(Serialize)]
struct Event {
    event_id: String,
    #[serde(with = "time::serde::rfc3339")]
    at: OffsetDateTime,
    event: String,
    actor: String,
    detail: String,
}

type Identity = (String, String, u8);

async fn identity(db: &MySqlPool, order: u64) -> Result<Identity, sqlx::Error> {
    sqlx::query_as(
        "SELECT order_no,device_id,port_no FROM charge_order WHERE id=? AND deleted_at IS NULL",
    )
    .bind(order)
    .fetch_one(db)
    .await
}

async fn timeline(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "order.read").await {
        return failure(&id, cause);
    }
    let Some(order) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    if let Err(cause) = identity(&service.db, order).await {
        return storage_failure(&id, cause);
    }
    let events = sqlx::query(
        "SELECT event_id,occurred_at,event,actor,detail FROM charge_event_log
         WHERE charge_order_id=? ORDER BY occurred_at,id",
    )
    .bind(order)
    .try_map(|row| {
        Ok(Event {
            event_id: row.try_get("event_id")?,
            at: row
                .try_get::<PrimitiveDateTime, _>("occurred_at")?
                .assume_utc(),
            event: row.try_get("event")?,
            actor: row.try_get("actor")?,
            detail: row.try_get("detail")?,
        })
    })
    .fetch_all(&service.db)
    .await;
    match events {
        Ok(events) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"order_id":order,"timeline":events}),
        ),
        Err(cause) => storage_failure(&id, cause),
    }
}

#[derive(Deserialize, Serialize)]
struct Point {
    id: u64,
    #[serde(with = "time::serde::rfc3339")]
    ts: OffsetDateTime,
    power_w: f64,
    charged_kwh: f64,
    remaining_kwh: f64,
    charged_seconds: u32,
    remaining_seconds: u32,
    signal_strength: u8,
    port_status: Option<u8>,
    voltage_v: Option<u16>,
    temperature_c: Option<i16>,
    device_status: Option<u8>,
}

#[derive(Deserialize, Serialize)]
struct Process {
    items: Vec<Point>,
    #[serde(deserialize_with = "Option::deserialize")]
    next_after_id: Option<u64>,
}

async fn process(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    RawQuery(raw): RawQuery,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "order.read").await {
        return failure(&id, cause);
    }
    let Some(order) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let (after, limit) = match parse_process(raw.as_deref().unwrap_or_default()) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    let Some(gateway) = service.gateway.as_ref() else {
        return process_unavailable(&id);
    };
    let identity = match identity(&service.db, order).await {
        Ok(identity) => identity,
        Err(cause) => return storage_failure(&id, cause),
    };
    match read_process(gateway, order, identity, after, limit).await {
        Ok(value) => respond(&id, StatusCode::OK, 0, "ok", value),
        Err(cause) => {
            tracing::warn!(%cause, "读取 Gateway 订单过程失败");
            process_unavailable(&id)
        }
    }
}

fn parse_process(raw: &str) -> Result<(u64, u16), &'static str> {
    let numeric = "过程游标必须非负，limit 为 1–2000";
    let mut after = 0;
    let mut limit = 1000;
    for name in ["after_id", "limit"] {
        let mut values = form_urlencoded::parse(raw.as_bytes())
            .filter_map(|(key, value)| (key == name).then_some(value));
        let Some(value) = values.next() else {
            continue;
        };
        if value.is_empty() || values.next().is_some() {
            return Err("过程游标或分页参数无效");
        }
        let number = value
            .bytes()
            .all(|byte| byte.is_ascii_digit())
            .then(|| value.parse::<u64>().ok())
            .flatten()
            .ok_or(numeric)?;
        if name == "after_id" {
            after = number;
        } else {
            limit = u16::try_from(number)
                .ok()
                .filter(|size| (1..=MAX_POINTS).contains(size))
                .ok_or(numeric)?;
        }
    }
    Ok((after, limit))
}

async fn read_process(
    gateway: &Client,
    order: u64,
    (number, device, port): Identity,
    after: u64,
    limit: u16,
) -> anyhow::Result<Process> {
    ensure!(
        (1..=64).contains(&number.len())
            && number.trim() == number
            && (1..=64).contains(&device.len())
            && device.trim() == device
            && port > 0,
        "订单过程身份无效"
    );
    let request = gateway
        .request(
            Method::GET,
            &["api", "v1", "internal", "charge-orders", &number, "process"],
        )
        .query(&[
            ("charge_order_id", order.to_string()),
            ("device_id", device),
            ("port_no", port.to_string()),
            ("after_id", after.to_string()),
            ("limit", limit.to_string()),
        ])
        .timeout(Duration::from_secs(5));
    let reply: Process =
        Client::bounded_json(Client::send(request).await?, StatusCode::OK, 4 << 20).await?;
    ensure!(reply.items.len() <= usize::from(limit), "过程采样超过页长");
    let zero = Date::from_calendar_date(1, Month::January, 1)
        .expect("合法日期")
        .midnight()
        .assume_utc();
    let mut last = after;
    for point in &reply.items {
        ensure!(
            point.id > last && point.ts != zero,
            "过程采样顺序或时间无效"
        );
        last = point.id;
    }
    ensure!(
        reply
            .next_after_id
            .is_none_or(|next| !reply.items.is_empty() && next == last),
        "过程采样游标无效"
    );
    Ok(reply)
}

fn process_unavailable(id: &RequestId) -> Response {
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        PROCESS_UNAVAILABLE,
        Value::Null,
    )
}

pub(super) fn storage_failure(id: &RequestId, cause: sqlx::Error) -> Response {
    let (status, code, message) = match cause {
        sqlx::Error::RowNotFound => (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除"),
        _ => {
            tracing::warn!(%cause, "后台订单查询未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}
