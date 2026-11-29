//! 用户停机请求由 Gateway 持久化，Central 保留用户会话和订单授权策略。

use axum::{
    Extension,
    body::Bytes,
    extract::{State, rejection::BytesRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{RequestId, bad_request, respond};
use serde::Deserialize;

use super::{AuthError, Service, error, require};
use crate::charging::{StopRequestError, request_stop};

#[derive(Deserialize)]
struct Request {
    order_no: String,
}

pub(super) async fn submit(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => {
            let (status, code, message) = match cause {
                AuthError::InvalidToken => (StatusCode::UNAUTHORIZED, 1001, "access token invalid"),
                AuthError::Expired => (StatusCode::UNAUTHORIZED, 1001, "session expired"),
                AuthError::Frozen => (StatusCode::FORBIDDEN, 1003, "account frozen"),
                AuthError::SessionUnavailable => {
                    (StatusCode::SERVICE_UNAVAILABLE, 5001, "session unavailable")
                }
                AuthError::UserUnavailable => {
                    (StatusCode::SERVICE_UNAVAILABLE, 5001, "user unavailable")
                }
            };
            return error(&id, status, code, message);
        }
    };
    let Some(input) = input
        .ok()
        .and_then(|body| serde_json::from_slice::<Request>(&body).ok())
        .filter(|request| (1..=64).contains(&request.order_no.chars().count()))
    else {
        return bad_request(&id, "invalid order number", &[]);
    };
    let Some(gateway) = &service.gateway else {
        return error(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5001,
            "gateway configuration invalid",
        );
    };
    let (status, code, message) = match request_stop(gateway, &input.order_no, user, "user_app")
        .await
    {
        Ok(acceptance) => return respond(&id, StatusCode::OK, 0, "ok", acceptance),
        Err(StopRequestError::Conflict) => (StatusCode::CONFLICT, 2000, "order is not stoppable"),
        Err(StopRequestError::Invalid) => {
            (StatusCode::BAD_GATEWAY, 5003, "invalid gateway response")
        }
        Err(StopRequestError::Rejected) => {
            (StatusCode::BAD_GATEWAY, 5003, "gateway stop not accepted")
        }
        Err(StopRequestError::Transport(cause)) => {
            tracing::warn!(error = %cause, "用户停机无法连接 Gateway");
            (StatusCode::SERVICE_UNAVAILABLE, 5001, "gateway unavailable")
        }
    };
    error(&id, status, code, message)
}
