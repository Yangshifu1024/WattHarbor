//! 运营账号查询和管理。

mod repo;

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
    routing::{MethodFilter, get, on},
};
use backend_infra::http::{RequestId, respond};
use serde::Deserialize;
use serde_json::{Value, json};

use self::repo::{Error, Mutation};
use super::{
    Service, bad_request, client_ip, failure, require_permission, resource, resource_input,
};
use crate::paging;

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/admin-users", get(list).post(create))
        .route(
            "/api/v1/admin/admin-users/{id}",
            operation(MethodFilter::PUT, Operation::Update)
                .merge(operation(MethodFilter::DELETE, Operation::Delete)),
        )
        .route(
            "/api/v1/admin/admin-users/{id}/unlock",
            operation(MethodFilter::POST, Operation::Unlock),
        )
        .route(
            "/api/v1/admin/admin-users/{id}/reset-password",
            operation(MethodFilter::POST, Operation::Reset),
        )
        .route(
            "/api/v1/admin/admin-users/{id}/mfa",
            operation(MethodFilter::POST, Operation::Mfa),
        )
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "admin_user.read").await {
        return failure(&id, cause);
    }
    let raw = raw.as_deref().unwrap_or_default();
    let page = match paging::read_limit(raw, 20, 1_000_000) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    let keyword = paging::query(raw, "keyword").unwrap_or_default();
    let keyword = keyword.trim();
    let status = paging::query(raw, "status").unwrap_or_default();
    if keyword.chars().count() > 128
        || !matches!(status.as_ref(), "" | "active" | "disabled" | "locked")
    {
        return bad_request(&id, "关键词过长或状态无效");
    }
    match repo::list(&service.db, &page, keyword, &status).await {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({
                "items": items, "total": total, "page": page.number, "page_size": page.size
            }),
        ),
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
    let profile = match require_permission(&service, &headers, "admin_user.create").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let input: repo::Create = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    match input.create(&service, &profile, &ip, id.as_str()).await {
        Ok(account) => respond(&id, StatusCode::OK, 0, "ok", json!({"id":account})),
        Err(cause) => failed(&id, cause),
    }
}

#[derive(Clone, Copy)]
enum Operation {
    Update,
    Delete,
    Unlock,
    Reset,
    Mfa,
}

fn operation(method: MethodFilter, operation: Operation) -> axum::routing::MethodRouter<Service> {
    on(
        method,
        move |State(service): State<Service>,
              Extension(id): Extension<RequestId>,
              ConnectInfo(peer): ConnectInfo<SocketAddr>,
              headers: HeaderMap,
              path: Result<Path<String>, PathRejection>,
              body: Result<Bytes, BytesRejection>| async move {
            let permission = match operation {
                Operation::Delete => "admin_user.delete",
                Operation::Reset => "admin_user.reset_password",
                _ => "admin_user.update",
            };
            let profile = match require_permission(&service, &headers, permission).await {
                Ok(profile) => profile,
                Err(cause) => return failure(&id, cause),
            };
            let Some(account) = resource::path_id(path) else {
                return bad_request(&id, "ID 必须为正整数");
            };
            let mutation = match operation.parse(body) {
                Ok(mutation) => mutation,
                Err(cause) => return failed(&id, cause),
            };
            let ip = client_ip(peer, &headers, &service.trusted).to_string();
            match mutation
                .apply(&service, &profile, account, &ip, id.as_str())
                .await
            {
                Ok(reply) => respond(&id, StatusCode::OK, 0, "ok", reply),
                Err(cause) => failed(&id, cause),
            }
        },
    )
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Password {
    new_password: Option<String>,
}

impl Operation {
    fn parse(self, body: Result<Bytes, BytesRejection>) -> Result<Mutation, Error> {
        Ok(match self {
            Self::Update => Mutation::Update(resource_input(body).map_err(Error::Input)?),
            Self::Delete => Mutation::Delete,
            Self::Unlock => Mutation::Unlock,
            Self::Reset => {
                let input: Password = resource_input(body).map_err(Error::Input)?;
                Mutation::Reset(input.new_password.unwrap_or_default())
            }
            Self::Mfa => Mutation::Mfa(resource_input(body).map_err(Error::Input)?),
        })
    }
}

fn failed(id: &RequestId, cause: Error) -> Response {
    let (status, code, message) = match &cause {
        Error::Input(message) => return bad_request(id, message),
        Error::Conflict(message) => (StatusCode::CONFLICT, 2009, *message),
        Error::Missing => (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除"),
        Error::Insufficient => (StatusCode::FORBIDDEN, 1003, "不能授予自己未拥有的权限"),
        Error::Auth(super::Error::Credentials) => return failure(id, super::Error::Credentials),
        Error::Auth(super::Error::Permission) => return failure(id, super::Error::Permission),
        Error::Storage(sqlx::Error::Database(error)) if error.is_unique_violation() => {
            (StatusCode::CONFLICT, 2009, "编码已存在，请使用其他编码")
        }
        _ => {
            tracing::warn!(%cause, "后台账号操作未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}
