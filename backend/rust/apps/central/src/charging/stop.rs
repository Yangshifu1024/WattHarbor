//! 设备停止使用用户归属和已确认的端口，授权前冻结计费截止。

mod auto;
mod client;
mod repo;

pub(crate) use auto::AutoStop;
pub(crate) use client::{RequestError, request};

use axum::{
    Extension,
    extract::{Path, RawQuery, State, rejection::PathRejection},
    http::StatusCode,
    response::Response,
};
use backend_infra::http::{RequestId, respond};
use serde_json::Value;
use sqlx::MySqlPool;

pub(super) async fn authorize(
    State(db): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    order_no: Result<Path<String>, PathRejection>,
    RawQuery(query): RawQuery,
) -> Response {
    let order_no = order_no.ok().map(|Path(value)| value).unwrap_or_default();
    let user_id = super::first_query(query.as_deref(), "user_id")
        .as_deref()
        .and_then(super::unsigned)
        .filter(|id| *id > 0);
    let Some(user_id) = user_id.filter(|_| !order_no.is_empty()) else {
        return respond(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "invalid stop authorization request",
            Value::Null,
        );
    };
    let (status, code, message) = match repo::freeze_for_user(&db, &order_no, user_id).await {
        Ok(reply) => return respond(&id, StatusCode::OK, 0, "ok", reply),
        Err(repo::Error::NotCharging) => (
            StatusCode::CONFLICT,
            2000,
            "order is not charging for this user",
        ),
        Err(repo::Error::PortIdentity) => (StatusCode::CONFLICT, 2000, "port identity unavailable"),
        Err(repo::Error::Lookup) => (
            StatusCode::SERVICE_UNAVAILABLE,
            5001,
            "order storage unavailable",
        ),
        Err(repo::Error::Cutoff) => (
            StatusCode::SERVICE_UNAVAILABLE,
            5001,
            "计费截止暂时无法保存",
        ),
    };
    respond(&id, status, code, message, Value::Null)
}
