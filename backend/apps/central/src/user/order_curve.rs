//! 实时曲线使用固定回看窗口，历史曲线使用已授权订单的起止时间。

use std::{collections::BTreeMap, time::Duration as Timeout};

use anyhow::ensure;
use axum::{
    Extension,
    extract::{Path, RawQuery, State, rejection::PathRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::{
    http::{RequestId, bad_request, respond},
    service_client::Client,
};
use reqwest::Method;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use time::{Duration, OffsetDateTime, UtcOffset, format_description::well_known::Rfc3339};

use super::{
    Service, error,
    order_detail::{Order, owned},
    orders::query_order_number,
    paging, require,
};

const MAX_POINTS: usize = 2000;
const MAX_WINDOW: Duration = Duration::days(3 * 366);

#[derive(Serialize)]
struct Query<'a> {
    charge_order_id: u64,
    device_id: &'a str,
    port_no: u8,
    #[serde(with = "time::serde::rfc3339")]
    from: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339")]
    to: OffsetDateTime,
    granularity: &'a str,
    #[serde(skip_serializing_if = "Option::is_none")]
    view: Option<&'a str>,
}

#[derive(Deserialize)]
struct Curve {
    series: Vec<Point>,
    summary: BTreeMap<String, Value>,
    sampling_interval_seconds: i64,
}

#[derive(Deserialize, Serialize)]
pub(super) struct Point {
    pub ts: String,
    pub power_w: Option<f64>,
    current_a: Option<f64>,
    pub voltage_v: Option<f64>,
    pub temperature_c: Option<f64>,
    battery_soc: Option<f64>,
    pub meter_kwh: Option<f64>,
}

#[derive(Serialize)]
struct Live<'a> {
    order_no: &'a str,
    window: &'static str,
    #[serde(with = "time::serde::rfc3339")]
    from: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339")]
    to: OffsetDateTime,
    series: Vec<Point>,
    count: usize,
    sampling_interval_seconds: i64,
}

pub(super) async fn live(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let raw = raw.as_deref().unwrap_or_default();
    let order = match owned(&service.db, user, &query_order_number(raw)).await {
        Ok(row) => row,
        Err(cause) => return cause.response(&id),
    };
    let window = paging::query(raw, "window");
    let (window, duration) = match window.as_deref().unwrap_or_default().trim() {
        "" | "last_30min" => ("last_30min", Duration::minutes(30)),
        "last_2h" => ("last_2h", Duration::hours(2)),
        "last_24h" => ("last_24h", Duration::hours(24)),
        _ => {
            return bad_request(
                &id,
                "window 须为允许的 last_30min、last_2h 或 last_24h",
                &[],
            );
        }
    };
    let Some(gateway) = service.gateway.as_ref() else {
        return failed(&id, false, anyhow::anyhow!("未配置 Gateway 曲线服务"));
    };
    let to = OffsetDateTime::now_utc();
    let from = to - duration;
    let mut result = Live {
        order_no: &order.summary.order_no,
        window,
        from,
        to,
        series: Vec::new(),
        count: 0,
        sampling_interval_seconds: 0,
    };
    if let Some(start) = order.summary.started_at {
        let begin = start.max(from);
        let end = order.summary.ended_at.unwrap_or(to).min(to);
        if begin < end {
            match read(gateway, &order, begin, end, "auto", None).await {
                Ok(curve) => {
                    result.count = curve.series.len();
                    result.series = curve.series;
                    result.sampling_interval_seconds = curve.sampling_interval_seconds;
                }
                Err(cause) => return failed(&id, false, cause),
            }
        }
    }
    respond(&id, StatusCode::OK, 0, "ok", result)
}

pub(super) async fn historical(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    RawQuery(raw): RawQuery,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let path = path.ok().map(|Path(value)| value).unwrap_or_default();
    let order = match owned(&service.db, user, &path).await {
        Ok(row) => row,
        Err(cause) => return cause.response(&id),
    };
    let Some(start) = order.summary.started_at else {
        return error(&id, StatusCode::CONFLICT, 2009, "订单尚未开始充电");
    };
    let raw = raw.as_deref().unwrap_or_default();
    let granularity = paging::query(raw, "granularity");
    let (granularity, bucket) = match granularity.as_deref().unwrap_or_default() {
        "" | "15min" => ("15min", Some(900)),
        "hourly" => ("hourly", Some(3600)),
        "auto" => ("auto", None),
        _ => return bad_request(&id, "granularity 须为 auto、15min 或 hourly", &[]),
    };
    let end = order
        .summary
        .ended_at
        .unwrap_or_else(OffsetDateTime::now_utc);
    if start >= end {
        return error(&id, StatusCode::CONFLICT, 2009, "订单时间窗无效");
    }
    if end - start > MAX_WINDOW {
        return bad_request(&id, "订单起止时间跨度超过查询上限", &[]);
    }
    if let Some(bucket) = bucket
        && end.unix_timestamp().div_euclid(bucket) - start.unix_timestamp().div_euclid(bucket) + 1
            > MAX_POINTS as i64
    {
        return bad_request(&id, "订单时间窗超过当前粒度的最大点数，请使用更粗粒度", &[]);
    }
    let Some(gateway) = service.gateway.as_ref() else {
        return failed(&id, true, anyhow::anyhow!("未配置 Gateway 曲线服务"));
    };
    let mut curve = match read(gateway, &order, start, end, granularity, Some("history")).await {
        Ok(curve) => curve,
        Err(cause) => return failed(&id, true, cause),
    };
    if let Some(charged) = order.charged_kwh {
        curve
            .summary
            .insert("total_kwh".into(), Value::String(charged));
    }
    respond(
        &id,
        StatusCode::OK,
        0,
        "ok",
        json!({
            "order_id": order.id, "order_no": order.summary.order_no,
            "granularity": granularity, "series": curve.series, "summary": curve.summary,
            "boundary_approximate": false, "sampling_interval_seconds": curve.sampling_interval_seconds,
        }),
    )
}

async fn read(
    gateway: &Client,
    order: &Order,
    from: OffsetDateTime,
    to: OffsetDateTime,
    granularity: &str,
    view: Option<&str>,
) -> anyhow::Result<Curve> {
    let summary = &order.summary;
    ensure!(
        order.id > 0
            && (1..=64).contains(&summary.device_id.len())
            && summary.device_id.trim() == summary.device_id
            && summary.port_no > 0
            && from < to
            && to - from <= MAX_WINDOW,
        "订单曲线请求身份或时间无效"
    );
    let target = gateway
        .request(
            Method::GET,
            &[
                "api",
                "v1",
                "internal",
                "charge-orders",
                &summary.order_no,
                "curve",
            ],
        )
        .query(&Query {
            charge_order_id: order.id,
            device_id: &summary.device_id,
            port_no: summary.port_no,
            from,
            to,
            granularity,
            view,
        })
        .timeout(Timeout::from_secs(5));
    let response = Client::send(target).await?;
    let mut curve: Curve = Client::bounded_json(response, StatusCode::OK, 4 << 20).await?;
    ensure!(
        curve.series.len() <= MAX_POINTS
            && (view != Some("latest") || curve.series.len() <= 1)
            && curve.sampling_interval_seconds >= 0,
        "曲线响应超出限制"
    );
    for point in &mut curve.series {
        let time = OffsetDateTime::parse(&point.ts, &Rfc3339)?;
        ensure!((from..=to).contains(&time), "曲线时间点超出请求范围");
        if view.is_none() {
            point.ts = time.to_offset(UtcOffset::UTC).format(&Rfc3339)?;
        }
    }
    Ok(curve)
}

pub(super) async fn latest(
    gateway: &Client,
    order: &Order,
    from: OffsetDateTime,
    to: OffsetDateTime,
) -> anyhow::Result<Option<Point>> {
    Ok(read(gateway, order, from, to, "auto", Some("latest"))
        .await?
        .series
        .pop())
}

fn failed(id: &RequestId, historical: bool, cause: anyhow::Error) -> Response {
    tracing::warn!(error = %cause, "读取用户充电曲线失败");
    let message = if historical {
        "历史充电曲线暂时无法读取"
    } else {
        "充电曲线暂时无法读取，请稍后重试"
    };
    error(id, StatusCode::SERVICE_UNAVAILABLE, 5003, message)
}
