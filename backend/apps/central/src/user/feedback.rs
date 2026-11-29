//! 用户按充电订单提交评价。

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
use serde_json::json;

use super::{Service, error, require};
use crate::feedback::{self, Error, Submission};

pub(super) async fn submit(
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
    let number = path.ok().map(|Path(value)| value).unwrap_or_default();
    if number.trim().is_empty() || number.trim().len() > 64 {
        return bad_request(&id, "订单号无效", &[]);
    }
    let order = match feedback::resolve(&service.db, user, &number).await {
        Ok(order) => order,
        Err(sqlx::Error::RowNotFound) => {
            return error(&id, StatusCode::NOT_FOUND, 1004, "订单不存在");
        }
        Err(cause) => {
            tracing::warn!(%cause, "评价订单查询未完成");
            return error(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法保存，请稍后重试",
            );
        }
    };
    let Some(input) = body
        .ok()
        .and_then(|body| serde_json::from_slice::<Submission>(&body).ok())
    else {
        return bad_request(&id, "反馈请求无效", &[]);
    };
    if let Err(message) = input.validate() {
        return bad_request(&id, message, &[]);
    }
    match input.save(&service.db, user, order).await {
        Ok(feedback) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"submitted":true,"feedback_id":feedback}),
        ),
        Err(Error::Order) => error(&id, StatusCode::NOT_FOUND, 1004, "订单不存在或不可评价"),
        Err(Error::Exists) => error(&id, StatusCode::CONFLICT, 2009, "该订单已评价"),
        Err(cause) => {
            tracing::warn!(%cause, "用户评价未提交");
            error(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "反馈提交失败，请稍后重试",
            )
        }
    }
}
