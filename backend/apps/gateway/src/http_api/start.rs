//! 接收 Central 派发的启动请求，复查授权后交设备命令服务。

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
    commands::{self, AuthorizedStart, CommandError},
    device::Registry,
};

use super::{RequestId, decode_json, respond};

#[derive(Deserialize)]
struct StartRequest {
    order_no: String,
}

pub(super) async fn request(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    Extension(central): Extension<Client>,
    Extension(registry): Extension<Arc<Registry>>,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let order = decode_json::<StartRequest>(input)
        .map(|request| request.order_no)
        .filter(|order| !order.is_empty() && order.chars().count() <= 64 && order.trim() == order);
    let Some(order) = order else {
        return respond(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "invalid order number",
            Value::Null,
        );
    };
    let paid = match central
        .authorization::<AuthorizedStart>(&order, "start-authorization", None)
        .await
    {
        Ok(Some(candidate)) if candidate.order_no == order => candidate,
        Ok(_) => return unavailable(&id, StatusCode::CONFLICT),
        Err(error) => {
            tracing::warn!(%error, "读取启动授权失败");
            return unavailable(&id, StatusCode::SERVICE_UNAVAILABLE);
        }
    };
    // 客户端断开后也完成已受理的持久化与发送核实，退出时由 Gateway 收敛任务。
    let sessions = registry.clone();
    let result = registry
        .tasks
        .spawn(async move { commands::start(&pool, &sessions, paid).await })
        .await;
    match result {
        Ok(Ok(reply)) => respond(&id, StatusCode::ACCEPTED, 0, "accepted", reply),
        Ok(Err(CommandError::Conflict)) => unavailable(&id, StatusCode::CONFLICT),
        Ok(Err(error)) => {
            tracing::warn!(error = %format_args!("{error:#}"), "启动请求执行失败");
            unavailable(&id, StatusCode::SERVICE_UNAVAILABLE)
        }
        Err(error) => {
            tracing::warn!(%error, "启动任务意外终止");
            unavailable(&id, StatusCode::SERVICE_UNAVAILABLE)
        }
    }
}

fn unavailable(id: &RequestId, status: StatusCode) -> Response {
    respond(id, status, 2000, "charge start unavailable", Value::Null)
}
