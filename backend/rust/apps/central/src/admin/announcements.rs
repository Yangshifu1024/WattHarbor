//! 后台公告列表及发布权限，发布与审计同事务。

use std::net::SocketAddr;

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{ConnectInfo, State, rejection::BytesRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::get,
};
use backend_infra::{
    http::{RequestId, respond},
    mysql::begin_read_committed,
};
use serde_json::{Value, json};

use super::{
    Error, Service, bad_request, client_ip, failure, repo, require_permission, resource_input,
};
use crate::{
    announcements,
    audit::{self, Actor, Change},
};

const CREATE: &str = "announcement.create";

pub(super) fn routes() -> Router<Service> {
    Router::new().route("/api/v1/admin/announcements", get(list).post(create))
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "announcement.read").await {
        return failure(&id, cause);
    }
    match announcements::list(&service.db).await {
        Ok(items) => respond(&id, StatusCode::OK, 0, "ok", json!({"items": items})),
        Err(cause) => unavailable(&id, cause.into()),
    }
}

async fn create(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let actor = match require_permission(&service, &headers, CREATE).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let input: announcements::Publish = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let start = match input.validate() {
        Ok(at) => at,
        Err(message) => return bad_request(&id, message),
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let result = async {
        let mut tx = begin_read_committed(&service.db).await?;
        let current = repo::lock_management_profile(&mut tx, &actor, CREATE).await?;
        let announcement = input.insert(&mut tx, current.id, start).await?;
        let actor = Actor {
            id: current.id,
            username: &current.username,
            client_ip: &ip,
        };
        audit::append(
            &mut tx,
            &actor,
            Change {
                module: "announcement",
                action: "create",
                target_id: announcement,
                request_id: id.as_str(),
                before: Value::Null,
                after: input.audit(current.id)?,
            },
        )
        .await?;
        tx.commit().await?;
        Ok::<u64, Error>(announcement)
    }
    .await;
    match result {
        Ok(announcement) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"id": announcement, "status": "published"}),
        ),
        Err(cause) => unavailable(&id, cause),
    }
}

fn unavailable(id: &RequestId, cause: Error) -> Response {
    let (status, code, message) = match &cause {
        Error::Credentials | Error::Permission => return failure(id, cause),
        Error::Database(sqlx::Error::RowNotFound) => {
            (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除")
        }
        Error::Database(sqlx::Error::Database(error)) if error.is_unique_violation() => {
            (StatusCode::CONFLICT, 2009, "编码已存在，请使用其他编码")
        }
        _ => {
            tracing::warn!(%cause, "后台公告操作未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}
