//! 导出任务的公开投影及资源白名单。

mod artifact;
mod download;
mod file_response;
mod generate;
mod repo;
mod source;

use axum::{
    Extension, Router,
    extract::{Path, RawQuery, State, rejection::PathRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::get,
};
use backend_infra::http::{RequestId, respond};
use serde::Serialize;
use serde_json::{Value, json};

use super::{Service, bad_request, failure, require_permission, resource::path_id};
use crate::{paging, scope::DataScope};

const MAX_ROWS: usize = 50_000;
pub(crate) use artifact::Directory;
pub(crate) use download::run_cleanup;

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/exports", get(list).post(generate::create))
        .route("/api/v1/admin/exports/{id}", get(detail))
        .route(
            "/api/v1/admin/exports/{id}/download",
            get(download::download),
        )
        .route("/api/v1/admin/exports/resources", get(resources))
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "finance.read").await {
        return failure(&id, cause);
    }
    let raw = raw.as_deref().unwrap_or_default();
    let page = match paging::read_limit(raw, 20, 1_000_000) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    let status = paging::query(raw, "status").unwrap_or_default();
    let keyword = paging::query(raw, "keyword").unwrap_or_default();
    if keyword.trim().chars().count() > 128
        || !matches!(
            status.as_ref(),
            "" | "pending" | "running" | "completed" | "failed" | "expired"
        )
    {
        return bad_request(&id, "关键词过长或状态无效");
    }
    let result = repo::list(&service.db, &page, &status).await.map(|(items,total)| {
        json!({"items":items,"total":total,"page":page.number,"page_size":page.size})
    });
    reply(&id, result)
}

async fn detail(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "finance.read").await {
        return failure(&id, cause);
    }
    let Some(target) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    reply(&id, repo::by_id(&service.db, target, false).await)
}

async fn resources(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    let profile = match require_permission(&service, &headers, "export.create").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let result = DataScope::read(&service.db, profile.id).await.map(|scope| {
        let items: Vec<_> = source::RESOURCES
            .iter()
            .filter(|r| profile.permits(r.permission) && (r.name != "bills" || scope.unrestricted))
            .map(|r| r.name)
            .collect();
        json!({"items":items,"formats":["csv","xlsx"],"max_rows":MAX_ROWS})
    });
    reply(&id, result)
}

fn reply<T: Serialize>(id: &RequestId, result: Result<T, sqlx::Error>) -> Response {
    match result {
        Ok(data) => respond(id, StatusCode::OK, 0, "ok", data),
        Err(sqlx::Error::RowNotFound) => respond(
            id,
            StatusCode::NOT_FOUND,
            1004,
            "记录不存在或已删除",
            Value::Null,
        ),
        Err(cause) => {
            tracing::warn!(%cause, "导出任务暂不可读");
            respond(
                id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
                Value::Null,
            )
        }
    }
}
