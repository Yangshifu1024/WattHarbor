//! 当前用户手机号的绑定和解绑。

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

use super::{AuthError, LoginChannel, Service, authenticate, bearer, error, repo};

#[derive(Deserialize)]
struct PhoneRequest {
    phone: Option<String>,
    code: Option<String>,
}

pub(super) async fn bind(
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
        .and_then(|data| serde_json::from_slice::<PhoneRequest>(&data).ok())
    else {
        return error(&id, StatusCode::BAD_REQUEST, 1005, "手机号请求无效");
    };
    let phone = request.phone.unwrap_or_default();
    let phone = match &service.login.0 {
        LoginChannel::Development => phone,
        LoginChannel::Wechat(client) => {
            let code = request
                .code
                .as_deref()
                .filter(|code| !code.is_empty() && phone.is_empty());
            let Some(code) = code else {
                return error(
                    &id,
                    StatusCode::BAD_REQUEST,
                    1005,
                    "请使用微信手机号授权凭证",
                );
            };
            let Ok(phone) = client.exchange_phone(code).await else {
                return error(
                    &id,
                    StatusCode::BAD_REQUEST,
                    1004,
                    "手机号授权失败，请重新授权",
                );
            };
            phone
        }
    };
    let value = phone.trim();
    if !valid(value) {
        return error(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "请输入有效的中国大陆手机号",
        );
    }
    match repo::bind_phone(&service.db, user, Some(value)).await {
        Ok(()) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"bound":true, "phone_masked":format!("{}****{}", &value[..3], &value[7..])}),
        ),
        Err(repo::Error::PhoneTaken) => {
            error(&id, StatusCode::CONFLICT, 2009, "该手机号已绑定其他账号")
        }
        Err(repo::Error::Frozen) => AuthError::Frozen.authenticated_response(&id),
        Err(_) => unavailable(&id),
    }
}

pub(super) async fn unbind(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    let user = match authenticate(&service, bearer(&headers)).await {
        Ok(user) => user,
        Err(failure) => return failure.authenticated_response(&id),
    };
    match repo::bind_phone(&service.db, user, None).await {
        Ok(()) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"bound": false, "unbound": true}),
        ),
        Err(repo::Error::Frozen) => AuthError::Frozen.authenticated_response(&id),
        Err(_) => unavailable(&id),
    }
}

pub(crate) fn valid(value: &str) -> bool {
    matches!(value.as_bytes(), [b'1', b'3'..=b'9', rest @ ..] if rest.len() == 9 && rest.iter().all(u8::is_ascii_digit))
}

fn unavailable(id: &RequestId) -> Response {
    error(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        "数据暂时无法保存，请稍后重试",
    )
}
