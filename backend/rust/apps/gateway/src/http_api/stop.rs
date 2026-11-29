//! 内部停机请求。受理仅表明已登记命令，实际设备停止由异步回执确认。

use std::sync::Arc;

use axum::{
    Extension,
    body::Bytes,
    extract::{State, rejection::BytesRejection},
    http::StatusCode,
    response::Response,
};
use serde::Deserialize;
use serde_json::Value;
use sqlx::MySqlPool;

use crate::{
    central::Client,
    commands::{self, CommandError},
    device::Registry,
};

use super::{RequestId, decode_json, respond};

#[derive(Deserialize)]
struct StopRequest {
    order_no: String,
    user_id: u64,
    source: String,
}

pub(super) async fn request(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    Extension(central): Extension<Client>,
    Extension(registry): Extension<Arc<Registry>>,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let input = decode_json::<StopRequest>(input).filter(|request| {
        !request.order_no.is_empty()
            && request.order_no.chars().count() <= 64
            && request.user_id > 0
            && matches!(request.source.as_str(), "user_app" | "admin" | "auto")
    });
    let Some(input) = input else {
        return respond(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "invalid stop request",
            Value::Null,
        );
    };
    // 来源仅作诊断。命令归属由中央授权和已持久化的订单及用户核验。
    let sessions = registry.clone();
    let task = registry.tasks.spawn(async move {
        commands::request_stop(&pool, &sessions, &central, &input.order_no, input.user_id).await
    });
    match task.await {
        Ok(Ok(reply)) => respond(&id, StatusCode::ACCEPTED, 0, "accepted", reply),
        Ok(Err(CommandError::Conflict)) => respond(
            &id,
            StatusCode::CONFLICT,
            2000,
            "charge order is not stoppable",
            Value::Null,
        ),
        Ok(Err(error)) => {
            tracing::warn!(error = %format_args!("{error:#}"), "停机请求失败");
            unavailable(&id)
        }
        Err(error) => {
            tracing::warn!(%error, "停机任务意外终止");
            unavailable(&id)
        }
    }
}

fn unavailable(id: &RequestId) -> Response {
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5001,
        "stop command unavailable",
        Value::Null,
    )
}
