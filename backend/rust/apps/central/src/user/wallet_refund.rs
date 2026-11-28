//! 当前用户按原充值来源申请退款，结果表示申请和预占状态。

use axum::{
    Extension,
    body::Bytes,
    extract::{State, rejection::BytesRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{FieldError, RequestId, bad_request, respond};
use uuid::Uuid;

use super::{Service, error, require};
use crate::wallet::refund::{self, Error, Request};

pub(super) async fn apply(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let Some(request) = input
        .ok()
        .and_then(|body| serde_json::from_slice::<Request>(&body).ok())
    else {
        return bad_request(&id, "请求体无效", &[]);
    };
    let mut fields = Vec::new();
    if request.request_id.len() > 36 || Uuid::parse_str(&request.request_id).is_err() {
        fields.push(FieldError {
            field: "request_id",
            rule: "uuid",
        });
    }
    if !(1..=5_000_000).contains(&request.amount_cents) {
        fields.push(FieldError {
            field: "amount_cents",
            rule: "1..5000000",
        });
    }
    if request.reason.chars().count() > 255 {
        fields.push(FieldError {
            field: "reason",
            rule: "max_255_runes",
        });
    }
    if !fields.is_empty() {
        return bad_request(&id, "退款参数不合法", &fields);
    }
    let (status, code, message) = match refund::request(&service.db, user, &request).await {
        Ok(reply) => return respond(&id, StatusCode::OK, 0, "ok", reply),
        Err(Error::Insufficient) => (StatusCode::CONFLICT, 2009, "可用余额不足"),
        Err(Error::Conflict) => (StatusCode::CONFLICT, 2009, "申请冲突或原充值可退额度不足"),
        Err(Error::Frozen) => (StatusCode::CONFLICT, 2009, "钱包已冻结，请等待审核"),
        Err(Error::Storage(sqlx::Error::RowNotFound)) => {
            (StatusCode::NOT_FOUND, 1004, "记录不存在")
        }
        Err(cause) => {
            tracing::warn!(%cause, "保存钱包退款申请失败");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法保存，请稍后重试",
            )
        }
    };
    error(&id, status, code, message)
}
