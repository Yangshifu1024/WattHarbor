//! 小程序轮询快照保留确认费用，并补充最近观测和实时估费。

use axum::{
    Extension,
    extract::{RawQuery, State},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{RequestId, respond};
use serde::Serialize;
use serde_json::json;
use time::{Duration, OffsetDateTime, UtcOffset, format_description::well_known::Rfc3339};

use super::{
    Service, order_curve,
    order_detail::{View, base_view, owned, unavailable},
    orders::query_order_number,
    require,
};
use crate::charging::live::{self, Live};

#[derive(Serialize)]
struct Snapshot<'a> {
    #[serde(flatten)]
    order: View<'a>,
    poll_continue: bool,
    next_poll_after_ms: u16,
    telemetry_available: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    elapsed_seconds: Option<i64>,
    #[serde(
        with = "time::serde::rfc3339::option",
        skip_serializing_if = "Option::is_none"
    )]
    telemetry_at: Option<OffsetDateTime>,
    #[serde(skip_serializing_if = "Option::is_none")]
    current_power_w: Option<f64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    voltage_v: Option<f64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    temperature_c: Option<f64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    live: Option<Live>,
    #[serde(skip_serializing_if = "str::is_empty")]
    live_unavailable: &'static str,
}

pub(super) async fn get(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let number = query_order_number(raw.as_deref().unwrap_or_default());
    let order = match owned(&service.db, user, &number).await {
        Ok(row) => row,
        Err(cause) => return cause.response(&id),
    };
    let view = match base_view(&service.db, &order).await {
        Ok(view) => view,
        Err((message, cause)) => return unavailable(&id, message, cause),
    };
    let summary = &order.summary;
    let mut snapshot = Snapshot {
        order: view,
        poll_continue: matches!(
            summary.business_status.as_str(),
            "pending_start" | "charging"
        ),
        next_poll_after_ms: 5000,
        telemetry_available: false,
        elapsed_seconds: None,
        telemetry_at: None,
        current_power_w: None,
        voltage_v: None,
        temperature_c: None,
        live: None,
        live_unavailable: "",
    };
    if let Some(start) = summary
        .started_at
        .filter(|_| summary.business_status == "charging")
    {
        let gateway = service.gateway.as_ref();
        (snapshot.live, snapshot.live_unavailable) = live::read(
            &service.db,
            gateway,
            order.id,
            &summary.device_id,
            summary.port_no,
            start,
        )
        .await;
        let now = OffsetDateTime::now_utc();
        snapshot.elapsed_seconds = Some((now - start).whole_seconds().max(0));
        let from = start.max(now - Duration::minutes(2));
        if let Some(gateway) = gateway.filter(|_| from < now) {
            match order_curve::latest(gateway, &order, from, now).await {
                Ok(Some(point)) => {
                    snapshot.telemetry_at = OffsetDateTime::parse(&point.ts, &Rfc3339)
                        .ok()
                        .map(|at| at.to_offset(UtcOffset::UTC));
                    snapshot.current_power_w = point.power_w;
                    snapshot.voltage_v = point.voltage_v;
                    snapshot.temperature_c = point.temperature_c;
                    snapshot.telemetry_available =
                        point.power_w.is_some() || point.meter_kwh.is_some();
                    if let Some(value) = point.meter_kwh {
                        snapshot.order.charged_kwh = Some(json!(value));
                    }
                }
                Ok(None) => {}
                Err(cause) => tracing::warn!(%cause, "最新充电观测暂不可读取"),
            }
        }
    }
    respond(&id, StatusCode::OK, 0, "ok", snapshot)
}
