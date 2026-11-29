//! 在线卡后台列表、人工核验绑定及状态管理。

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
use backend_infra::http::{RequestId, respond};
use serde::Deserialize;
use serde_json::{Value, json};

use super::{Service, bad_request, failure, require_permission, resource_input};
use crate::card::{management, valid_number};

const MANAGE: &str = "online_card.manage";

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Bind {
    card_no: Option<String>,
    #[serde(deserialize_with = "super::resource::decimal_id")]
    user_id: u64,
    reason: Option<String>,
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Change {
    #[serde(alias = "Status")]
    status: Option<String>,
    #[serde(alias = "Reason")]
    reason: Option<String>,
}

pub(super) async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    let actor = match require_permission(&service, &headers, "user.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    match management::list(&service.db).await {
        Ok(items) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"items": items, "permissions": actor.permissions}),
        ),
        Err(cause) => resource_failure(&id, cause.into()),
    }
}

pub(super) async fn bind(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let actor = match require_permission(&service, &headers, MANAGE).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let input: Bind = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let number = input.card_no.as_deref().unwrap_or_default().trim();
    let reason = input.reason.as_deref().unwrap_or_default();
    if !valid_number(number) || input.user_id == 0 || !valid_reason(reason.trim()) {
        return bad_request(&id, "请填写32位十进制卡号、用户及核验绑定依据");
    }
    match management::bind(&service.db, actor.id, number, input.user_id, reason).await {
        Ok(card) => respond(&id, StatusCode::OK, 0, "ok", json!({"id": card})),
        Err(cause) => resource_failure(&id, cause),
    }
}

pub(super) async fn change(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let actor = match require_permission(&service, &headers, MANAGE).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(card) = super::resource::path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let input: Change = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let status = input.status.as_deref().unwrap_or_default();
    let reason = input.reason.as_deref().unwrap_or_default();
    if !matches!(status, "active" | "lost" | "disabled" | "unbound") || !valid_reason(reason) {
        return bad_request(&id, "卡状态与依据无效");
    }
    match management::change(&service.db, actor.id, card, status, reason).await {
        Ok(()) => respond(&id, StatusCode::OK, 0, "ok", json!({"id": card})),
        Err(cause) => resource_failure(&id, cause),
    }
}

fn valid_reason(value: &str) -> bool {
    !value.trim().is_empty() && value.chars().count() <= 500
}

fn resource_failure(id: &RequestId, cause: management::Error) -> Response {
    use management::Error;
    let (status, code, message) = match &cause {
        Error::Bound | Error::Unbound => (StatusCode::CONFLICT, 2009, cause.to_string()),
        Error::Storage(sqlx::Error::RowNotFound) => {
            (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除".into())
        }
        Error::Storage(sqlx::Error::Database(error)) if error.is_unique_violation() => (
            StatusCode::CONFLICT,
            2009,
            "编码已存在，请使用其他编码".into(),
        ),
        _ => {
            tracing::warn!(%cause, "后台在线卡操作未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试".into(),
            )
        }
    };
    respond(id, status, code, &message, Value::Null)
}
