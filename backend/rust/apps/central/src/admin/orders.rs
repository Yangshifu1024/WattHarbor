//! 后台充电订单列表、详情及在线估费。

mod repo;

use std::borrow::Cow;

use axum::{
    Extension, Router,
    extract::{Path, RawQuery, State, rejection::PathRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::get,
};
use backend_infra::http::{RequestId, respond};
use serde_json::json;

use super::{
    Service, bad_request, failure, order_events::storage_failure, require_permission,
    resource::path_id,
};
use crate::{charging::live, database_time, paging};

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/orders", get(list))
        .route("/api/v1/admin/orders/{id}", get(detail))
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "order.read").await {
        return failure(&id, cause);
    }
    let raw = raw.as_deref().unwrap_or_default();
    let page = match paging::read_limit(raw, 20, 1_000_000) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    let filters = match filters(|field| paging::query(raw, field).unwrap_or_default()) {
        Ok(filters) => filters,
        Err(message) => return bad_request(&id, message),
    };
    match repo::list(&service.db, &page, &filters).await {
        Ok((mut items, total)) => {
            fill_live(&service, &mut items).await;
            respond(
                &id,
                StatusCode::OK,
                0,
                "ok",
                json!({
                    "items": items, "total": total, "page": page.number, "page_size": page.size,
                }),
            )
        }
        Err(cause) => storage_failure(&id, cause),
    }
}

fn filters<'a>(get: impl Fn(&str) -> Cow<'a, str>) -> Result<repo::Filters<'a>, &'static str> {
    let status = get("status");
    if get("keyword").trim().chars().count() > 128
        || !matches!(
            status.as_ref(),
            "" | "pending_payment"
                | "paid"
                | "charging"
                | "completed"
                | "cancelled"
                | "failed"
                | "refunding"
                | "refunded"
        )
    {
        return Err("关键词过长或状态无效");
    }
    let business = get("business_status");
    let payment = get("payment_status");
    let source = get("start_source");
    if !matches!(
        business.as_ref(),
        "" | "pending_start" | "charging" | "completed"
    ) || !matches!(
        payment.as_ref(),
        "" | "pending" | "paid" | "refunded" | "partial_refunded"
    ) || !matches!(source.as_ref(), "" | "payment" | "balance" | "card")
    {
        return Err("业务状态、支付状态或启动来源无效");
    }
    let order = get("order_no");
    let device = get("device_id");
    if order.len() > 64 || device.len() > 64 {
        return Err("订单号或设备号过长");
    }
    let station = get("station_id");
    let station = if station.is_empty() {
        None
    } else {
        Some(
            station
                .bytes()
                .all(|byte| byte.is_ascii_digit())
                .then(|| station.parse::<u64>().ok())
                .flatten()
                .filter(|value| *value > 0)
                .ok_or("站点 ID 无效")?,
        )
    };
    let from = database_time::parse(&get("started_from")).map_err(|_| "时间格式须为 ISO 8601")?;
    let to = database_time::parse(&get("started_to")).map_err(|_| "时间格式须为 ISO 8601")?;
    if let (Some(from), Some(to)) = (from, to)
        && from > to
    {
        return Err("开始时间不能晚于结束时间");
    }
    Ok(repo::Filters {
        status,
        business,
        payment,
        source,
        order,
        device,
        station,
        from,
        to,
    })
}

async fn detail(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let profile = match require_permission(&service, &headers, "order.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(order) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let applicant = profile.permits("order.refund.create").then_some(profile.id);
    match repo::detail(&service.db, order, applicant).await {
        Ok(item) => {
            let mut items = [item];
            fill_live(&service, &mut items).await;
            let [item] = items;
            respond(&id, StatusCode::OK, 0, "ok", item)
        }
        Err(cause) => storage_failure(&id, cause),
    }
}

async fn fill_live(service: &Service, orders: &mut [repo::Order]) {
    let mut indices = Vec::new();
    let mut targets = Vec::new();
    for (index, order) in orders.iter().enumerate() {
        if order.status == "charging"
            && let Some(started_at) = order.started_at
        {
            indices.push(index);
            targets.push(live::TargetOrder {
                id: order.order_id,
                device: &order.device_id,
                port: order.port_no,
                started_at,
            });
        }
    }
    let estimates = live::read_batch(&service.db, service.gateway.as_ref(), &targets).await;
    for (index, (view, unavailable)) in indices.into_iter().zip(estimates) {
        orders[index].live = view;
        orders[index].live_unavailable = unavailable;
    }
}
