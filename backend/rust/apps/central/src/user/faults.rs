//! 当前用户的报修提交与处理进度。

use axum::{
    Extension,
    body::Bytes,
    extract::{
        Path, RawQuery, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{RequestId, bad_request, respond};
use serde_json::json;

use super::{Service, error, require};
use crate::{
    faults::{self, Submission},
    paging,
};

pub(super) async fn report(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let Some(input) = body
        .ok()
        .and_then(|body| serde_json::from_slice::<Submission>(&body).ok())
    else {
        return bad_request(&id, "报修请求无效", &[]);
    };
    if let Err(message) = input.validate() {
        return bad_request(&id, message, &[]);
    }
    match input.save(&service.db, user).await {
        Ok(report) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"id":report.to_string(),"status":"open"}),
        ),
        Err(cause) => failed(&id, cause, "数据暂时无法保存，请稍后重试"),
    }
}

pub(super) async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let page = match paging::read(raw.as_deref().unwrap_or_default(), 20) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message, &[]),
    };
    match faults::list(&service.db, user, &page).await {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"items":items,"total":total,"page":page.number,"page_size":page.size}),
        ),
        Err(cause) => failed(&id, cause, "报修记录暂时无法读取"),
    }
}

pub(super) async fn history(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let number = path.ok().map(|Path(value)| value);
    let Some(report) = number
        .as_deref()
        .filter(|value| value.bytes().all(|byte| byte.is_ascii_digit()))
        .and_then(|value| value.parse::<u64>().ok())
        .filter(|id| *id != 0)
    else {
        return bad_request(&id, "报修编号无效", &[]);
    };
    match faults::history(&service.db, user, report).await {
        Ok(items) => respond(&id, StatusCode::OK, 0, "ok", json!({"items":items})),
        Err(sqlx::Error::RowNotFound) => error(&id, StatusCode::NOT_FOUND, 1004, "报修记录不存在"),
        Err(cause) => failed(&id, cause, "处理进度暂时无法读取"),
    }
}

fn failed(id: &RequestId, cause: sqlx::Error, message: &str) -> Response {
    tracing::warn!(%cause, "用户报修操作未完成");
    error(id, StatusCode::SERVICE_UNAVAILABLE, 5003, message)
}
