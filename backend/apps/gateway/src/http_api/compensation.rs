//! 中央显式请求撤回启动或发送停止补偿。

use std::sync::Arc;

use axum::{
    Extension,
    body::Bytes,
    extract::{
        Path, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::StatusCode,
    response::Response,
};
use serde::Deserialize;
use serde_json::{Value, json};
use sqlx::MySqlPool;
use uuid::Uuid;

use super::{RequestId, decode_json, respond};
use crate::{
    commands::{self, CommandError},
    device::Registry,
};

#[derive(Deserialize)]
struct Input {
    command_id: String,
}

pub(super) async fn request(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    Extension(registry): Extension<Arc<Registry>>,
    path: Result<Path<String>, PathRejection>,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let order = path
        .ok()
        .map(|Path(order)| order)
        .filter(|order| !order.is_empty() && order.len() <= 64);
    let command = decode_json::<Input>(input)
        .map(|input| input.command_id)
        .filter(|id| id.len() == 36 && Uuid::parse_str(id).is_ok());
    let (Some(order), Some(command)) = (order, command) else {
        return respond(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "invalid compensation request",
            Value::Null,
        );
    };
    let sessions = registry.clone();
    let operation = registry
        .tasks
        .spawn(async move { commands::compensate_start(&pool, &sessions, &order, &command).await });
    match operation.await {
        Ok(Ok(())) => respond(&id, StatusCode::OK, 0, "ok", json!({"accepted":true})),
        Ok(Err(CommandError::Conflict)) => respond(
            &id,
            StatusCode::CONFLICT,
            2000,
            "command does not match order",
            Value::Null,
        ),
        Ok(Err(error)) => {
            tracing::warn!(%error, "启动补偿失败");
            failed(&id)
        }
        Err(error) => {
            tracing::warn!(%error, "启动补偿任务意外终止");
            failed(&id)
        }
    }
}

fn failed(id: &RequestId) -> Response {
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5001,
        "compensation send failed",
        Value::Null,
    )
}
