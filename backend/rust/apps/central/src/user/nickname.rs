//! 允许用户更新自己的昵称。

use axum::{
    Extension,
    body::Bytes,
    extract::{State, rejection::BytesRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{RequestId, respond};
use serde::Deserialize;
use serde_json::json;

use super::{AuthError, Service, authenticate, bearer, error, repo};

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct NicknameRequest {
    nickname: Option<String>,
}

pub(super) async fn set(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let user = match authenticate(&service, bearer(&headers)).await {
        Ok(user) => user,
        Err(failure) => return failure.authenticated_response(&id),
    };
    let Some(request) = body
        .ok()
        .and_then(|data| serde_json::from_slice::<NicknameRequest>(&data).ok())
    else {
        return error(&id, StatusCode::BAD_REQUEST, 1005, "昵称请求无效");
    };
    let Some(nickname) = validate(request.nickname.as_deref().unwrap_or_default()) else {
        return error(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "昵称须为 1 至 64 个字符且不能包含控制字符或换行",
        );
    };
    match repo::set_nickname(&service.db, user, nickname).await {
        Ok(()) => respond(&id, StatusCode::OK, 0, "ok", json!({"nickname":nickname})),
        Err(repo::Error::Frozen) => AuthError::Frozen.authenticated_response(&id),
        Err(_) => error(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5001,
            "昵称暂时无法保存",
        ),
    }
}

fn validate(raw: &str) -> Option<&str> {
    let trimmed = raw.trim();
    if !(1..=64).contains(&trimmed.chars().count())
        || raw
            .chars()
            .any(|character| character.is_control() || matches!(character, '\u{2028}' | '\u{2029}'))
    {
        return None;
    }
    Some(trimmed)
}
