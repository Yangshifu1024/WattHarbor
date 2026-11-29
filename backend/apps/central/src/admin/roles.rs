//! 后台角色管理、角色列表和权限字典。

mod repo;

use std::net::SocketAddr;

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{
        ConnectInfo, Path, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::{get, put},
};
use backend_infra::http::{RequestId, respond};
use serde_json::{Value, json};

use self::repo::{AuditRequest, Error, Input};
use super::{
    Service, bad_request, client_ip, failure, require_permission, resource, resource_input,
};

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/roles", get(list).post(create))
        .route("/api/v1/admin/roles/{id}", put(update).delete(remove))
        .route("/api/v1/admin/permissions", get(permissions))
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "admin_user.read").await {
        return failure(&id, cause);
    }
    match repo::read_roles(&service.db).await {
        Ok(items) => respond(&id, StatusCode::OK, 0, "ok", json!({"items":items})),
        Err(cause) => failed(&id, cause.into()),
    }
}

async fn permissions(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "admin_user.read").await {
        return failure(&id, cause);
    }
    match repo::read_permissions(&service.db).await {
        Ok(items) => respond(&id, StatusCode::OK, 0, "ok", json!({"items":items})),
        Err(cause) => failed(&id, cause.into()),
    }
}

async fn create(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let actor = match require_permission(&service, &headers, "role.create").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let input: Input = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let audit = AuditRequest {
        ip: &ip,
        id: id.as_str(),
    };
    match input.create(&service.db, &actor, &audit).await {
        Ok(role) => respond(&id, StatusCode::OK, 0, "ok", json!({"id":role})),
        Err(cause) => failed(&id, cause),
    }
}

async fn update(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let actor = match require_permission(&service, &headers, "role.update").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(role) = resource::path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let input: Input = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let audit = AuditRequest {
        ip: &ip,
        id: id.as_str(),
    };
    match input.update(&service.db, &actor, &audit, role).await {
        Ok(locked) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"id":role,"permissions_locked":locked}),
        ),
        Err(cause) => failed(&id, cause),
    }
}

async fn remove(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let actor = match require_permission(&service, &headers, "role.delete").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(role) = resource::path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let audit = AuditRequest {
        ip: &ip,
        id: id.as_str(),
    };
    match repo::remove(&service.db, &actor, &audit, role).await {
        Ok(()) => respond(&id, StatusCode::OK, 0, "ok", json!({"id":role})),
        Err(cause) => failed(&id, cause),
    }
}

fn failed(id: &RequestId, cause: Error) -> Response {
    let (status, code, message) = match &cause {
        Error::Input(message) => return bad_request(id, message),
        Error::Conflict(message) => (StatusCode::CONFLICT, 2009, *message),
        Error::Missing => (StatusCode::NOT_FOUND, 1004, "角色不存在"),
        Error::Auth(super::Error::Credentials) => return failure(id, super::Error::Credentials),
        Error::Auth(super::Error::Permission) => return failure(id, super::Error::Permission),
        Error::Storage(sqlx::Error::Database(error)) if error.is_unique_violation() => {
            (StatusCode::CONFLICT, 2009, "编码已存在，请使用其他编码")
        }
        _ => {
            tracing::warn!(%cause, "后台角色操作未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}
