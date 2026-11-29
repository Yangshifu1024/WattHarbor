//! 后台充电用户、档案与所属充值分页。

mod repo;

use axum::{
    Extension, Router,
    extract::{Path, RawQuery, State, rejection::PathRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::get,
};
use backend_infra::http::{RequestId, respond};
use serde_json::{Value, json};

use super::{Service, bad_request, failure, require_permission, resource::path_id};
use crate::paging;

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/users", get(list))
        .route("/api/v1/admin/users/{id}", get(detail))
        .route("/api/v1/admin/users/{id}/recharges", get(recharges))
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    let profile = match require_permission(&service, &headers, "user.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let raw = raw.as_deref().unwrap_or_default();
    let page = match paging::read_limit(raw, 20, 1_000_000) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    let status = paging::query(raw, "status").unwrap_or_default();
    let keyword = paging::query(raw, "keyword").unwrap_or_default();
    let keyword = keyword.trim();
    if keyword.chars().count() > 128 || !matches!(status.as_ref(), "" | "active" | "frozen") {
        return bad_request(&id, "关键词过长或状态无效");
    }
    match repo::list(&service.db, &page, keyword, &status).await {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({
                "items": items, "total": total, "page": page.number, "page_size": page.size,
                "permissions": profile.permissions,
            }),
        ),
        Err(cause) => failed(&id, cause),
    }
}

async fn detail(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "user.read").await {
        return failure(&id, cause);
    }
    let Some(user) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    match repo::detail(&service.db, user).await {
        Ok(item) => respond(&id, StatusCode::OK, 0, "ok", item),
        Err(cause) => failed(&id, cause),
    }
}

async fn recharges(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    RawQuery(raw): RawQuery,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "user.read").await {
        return failure(&id, cause);
    }
    let Some(user) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let page = match recharge_page(raw.as_deref().unwrap_or_default()) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    match repo::recharges(&service.db, user, &page).await {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({
                "items": items, "total": total, "page": page.number, "page_size": page.size,
            }),
        ),
        Err(cause) => failed(&id, cause),
    }
}

fn recharge_page(raw: &str) -> Result<paging::Page, &'static str> {
    let valid_percent_escapes = raw.bytes().enumerate().all(|(pos, byte)| {
        byte != b'%'
            || raw
                .as_bytes()
                .get(pos + 1..pos + 3)
                .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit))
    });
    if raw.contains(';') || !valid_percent_escapes {
        return Err("查询参数格式无效");
    }
    let mut page = false;
    let mut size = false;
    for (key, value) in form_urlencoded::parse(raw.as_bytes()) {
        let present = match key.as_ref() {
            "page" => &mut page,
            "page_size" => &mut size,
            _ => return Err("仅支持单值 page 和 page_size 分页参数"),
        };
        if *present || value.is_empty() {
            return Err("仅支持单值 page 和 page_size 分页参数");
        }
        *present = true;
    }
    paging::read_limit(raw, 20, 1_000_000)
}

fn failed(id: &RequestId, cause: sqlx::Error) -> Response {
    let (status, code, message) = match cause {
        sqlx::Error::RowNotFound => (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除"),
        _ => {
            tracing::warn!(%cause, "后台用户查询未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}
