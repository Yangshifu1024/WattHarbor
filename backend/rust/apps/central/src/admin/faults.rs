//! 后台报修列表、处理历史、指派与流转。

use std::net::SocketAddr;

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{
        ConnectInfo, Path, RawQuery, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::{get, post},
};
use backend_infra::http::{RequestId, respond};
use serde::Serialize;
use serde_json::{Value, json};

use super::{
    Service, bad_request, client_ip, failure, require_permission, resource, resource_input,
};
use crate::{
    audit::Actor,
    faults::management::{self, Dispatch, Error, Resolution},
    paging,
};

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/device-fault-reports", get(list))
        .route(
            "/api/v1/admin/device-fault-reports/{id}/history",
            get(history),
        )
        .route(
            "/api/v1/admin/device-fault-reports/{id}/dispatch",
            post(dispatch),
        )
        .route(
            "/api/v1/admin/device-fault-reports/{id}/resolve",
            post(resolve),
        )
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    let actor = match require_permission(&service, &headers, "fault.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let raw = raw.as_deref().unwrap_or_default();
    let (page, status) = match parameters(raw, false) {
        Ok(value) => value,
        Err(message) => return bad_request(&id, message),
    };
    match management::list(&service.db, actor.id, &page, status.as_ref()).await {
        Ok((items, total)) => page_reply(&id, &page, items, total),
        Err(cause) => failed(&id, cause.into()),
    }
}

async fn history(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    RawQuery(raw): RawQuery,
) -> Response {
    let actor = match require_permission(&service, &headers, "fault.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(report) = resource::path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let (page, _) = match parameters(raw.as_deref().unwrap_or_default(), true) {
        Ok(value) => value,
        Err(message) => return bad_request(&id, message),
    };
    match management::history(&service.db, actor.id, report, &page).await {
        Ok((items, total)) => page_reply(&id, &page, items, total),
        Err(cause) => failed(&id, cause.into()),
    }
}

async fn dispatch(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let admin = match require_permission(&service, &headers, "fault.dispatch").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(report) = resource::path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let input: Dispatch = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let actor = Actor {
        id: admin.id,
        username: &admin.username,
        client_ip: &ip,
    };
    match input.apply(&service.db, &actor, report, id.as_str()).await {
        Ok(()) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"assigned_to":input.assigned_to,"status":"dispatched"}),
        ),
        Err(cause) => failed(&id, cause),
    }
}

async fn resolve(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let admin = match require_permission(&service, &headers, "fault.resolve").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(report) = resource::path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let input: Resolution = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let actor = Actor {
        id: admin.id,
        username: &admin.username,
        client_ip: &ip,
    };
    match input.apply(&service.db, &actor, report, id.as_str()).await {
        Ok(()) => respond(&id, StatusCode::OK, 0, "ok", json!({"status":input.status})),
        Err(cause) => failed(&id, cause),
    }
}

fn parameters(
    raw: &str,
    history: bool,
) -> Result<(paging::Page, std::borrow::Cow<'_, str>), &'static str> {
    let page = paging::read_limit(raw, 20, 1_000_000)?;
    let status = paging::query(raw, "status").unwrap_or_default();
    let allowed = status.is_empty()
        || (!history && matches!(status.as_ref(), "open" | "dispatched" | "fixed" | "closed"));
    if !allowed
        || paging::query(raw, "keyword").is_some_and(|value| value.trim().chars().count() > 128)
    {
        return Err("关键词过长或状态无效");
    }
    if page.number > 100_000 {
        return Err(if history {
            "分页或报修编号无效"
        } else {
            "分页或报修状态无效"
        });
    }
    Ok((page, status))
}

fn page_reply(id: &RequestId, page: &paging::Page, items: impl Serialize, total: i64) -> Response {
    respond(
        id,
        StatusCode::OK,
        0,
        "ok",
        json!({
            "items":items,"total":total,"page":page.number,"page_size":page.size,
        }),
    )
}

fn failed(id: &RequestId, cause: Error) -> Response {
    let (status, code, message) = match &cause {
        Error::Input(message) => return bad_request(id, message),
        Error::Conflict => (
            StatusCode::CONFLICT,
            2009,
            "当前记录状态不允许此操作，请刷新后重试",
        ),
        Error::Storage(sqlx::Error::RowNotFound) => {
            (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除")
        }
        _ => {
            tracing::warn!(%cause, "后台报修操作未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}
