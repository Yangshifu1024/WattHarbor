//! 后台评价列表、回复及关闭入口。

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
use serde_json::{Value, json};

use super::{
    Service, bad_request, client_ip, failure, require_permission, resource, resource_input,
};
use crate::{
    audit::Actor,
    feedback::{self, Error, Reply},
    paging,
};

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/feedback", get(list))
        .route("/api/v1/admin/feedback/{id}/reply", post(reply))
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "feedback.read").await {
        return failure(&id, cause);
    }
    let raw = raw.as_deref().unwrap_or_default();
    let page = match paging::read_limit(raw, 20, 1_000_000) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    let status = paging::query(raw, "status");
    let status = status.as_deref().unwrap_or_default();
    let keyword = paging::query(raw, "keyword");
    if !matches!(status, "" | "pending" | "processed" | "closed")
        || keyword.is_some_and(|value| value.trim().chars().count() > 128)
    {
        return bad_request(&id, "关键词过长或状态无效");
    }
    match feedback::list(&service.db, &page, status).await {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"items":items,"total":total,"page":page.number,"page_size":page.size}),
        ),
        Err(cause) => resource_failure(&id, cause.into()),
    }
}

async fn reply(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let admin = match require_permission(&service, &headers, "feedback.reply").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(number) = resource::path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let input: Reply = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    if !input.validate() {
        return bad_request(&id, "请填写 1–2000 字回复或关闭反馈");
    }
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let actor = Actor {
        id: admin.id,
        username: &admin.username,
        client_ip: &ip,
    };
    match input.save(&service.db, &actor, number, id.as_str()).await {
        Ok(()) => respond(&id, StatusCode::OK, 0, "ok", json!({"saved":true})),
        Err(cause) => resource_failure(&id, cause),
    }
}

fn resource_failure(id: &RequestId, cause: Error) -> Response {
    let (status, code, message) = match &cause {
        Error::Conflict => (
            StatusCode::CONFLICT,
            2009,
            "当前记录状态不允许此操作，请刷新后重试",
        ),
        Error::Storage(sqlx::Error::RowNotFound) => {
            (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除")
        }
        _ => {
            tracing::warn!(%cause, "后台评价操作未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}
