//! 用户查看、挂失及解绑自己持有的在线卡。

use axum::{
    Extension,
    body::Bytes,
    extract::{
        Path, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{RequestId, bad_request, respond};
use serde::Deserialize;
use serde_json::json;

use super::{Service, error, require};
use crate::card::{self, UserStatus};

#[derive(Deserialize)]
struct Change {
    #[serde(alias = "Status")]
    status: UserStatus,
}

pub(super) async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    match card::list(&service.db, user).await {
        Ok(items) => respond(&id, StatusCode::OK, 0, "ok", json!({"items": items})),
        Err(cause) => {
            tracing::warn!(%cause, "读取用户在线卡失败");
            error(&id, StatusCode::SERVICE_UNAVAILABLE, 5001, "卡信息暂不可用")
        }
    }
}

pub(super) async fn change(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let Some(input) = body
        .ok()
        .and_then(|body| serde_json::from_slice::<Change>(&body).ok())
    else {
        return bad_request(&id, "仅可挂失或解绑自己的卡", &[]);
    };
    let number = path.ok().map(|Path(value)| value).unwrap_or_default();
    match card::change(&service.db, &number, user, input.status).await {
        Ok(()) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"status": input.status.as_str()}),
        ),
        Err(sqlx::Error::RowNotFound) => error(&id, StatusCode::NOT_FOUND, 1004, "卡不存在"),
        Err(cause) => {
            tracing::warn!(%cause, "保存用户在线卡状态失败");
            error(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "卡状态暂不可保存",
            )
        }
    }
}
