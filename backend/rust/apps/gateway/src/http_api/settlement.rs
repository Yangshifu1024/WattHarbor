//! 结算投递冻结、确认与端口归还。

use std::sync::Arc;

use axum::{
    Extension,
    body::Bytes,
    extract::{State, rejection::BytesRejection},
    http::StatusCode,
    response::Response,
};
use serde::Deserialize;
use serde_json::{Value, json};
use sqlx::{MySqlPool, mysql::MySqlDatabaseError};

use crate::device::Registry;

use super::{RequestId, decode_json, respond};

#[derive(Deserialize)]
struct FreezeRequest {
    device_event_id: u64,
    charge_order_id: u64,
    payload: String,
}

#[derive(Deserialize)]
struct ReleaseRequest {
    port_id: u64,
    order_no: String,
}

#[derive(Deserialize)]
struct MarkRequest {
    ids: Vec<u64>,
}

/// 保存首次生成的完整结算请求，重试只能使用已经冻结的内容。
pub(super) async fn freeze(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let input = decode_json::<FreezeRequest>(input).filter(|request| {
        request.device_event_id > 0
            && request.charge_order_id > 0
            && !request.payload.is_empty()
            && request.payload.chars().count() <= 65535
    });
    let Some(request) = input else {
        return bad_request(&id, "冻结请求无效");
    };
    let stored = match existing_payload(&pool, request.device_event_id).await {
        Ok(stored) => stored,
        Err(error) => return failure(&id, error, "结束回执暂不可读取"),
    };
    let stored = match stored {
        Some(stored) => stored,
        None => {
            let insert = sqlx::query("INSERT INTO charge_end_delivery (device_event_id, charge_order_id, payload_json) VALUES (?, ?, ?)")
                .bind(request.device_event_id).bind(request.charge_order_id).bind(&request.payload).execute(&pool).await;
            match insert {
                Ok(_) => {
                    return respond(
                        &id,
                        StatusCode::OK,
                        0,
                        "ok",
                        json!({"payload":request.payload, "frozen":false}),
                    );
                }
                Err(error)
                    if error
                        .as_database_error()
                        .and_then(|error| error.try_downcast_ref::<MySqlDatabaseError>())
                        .is_some_and(|error| error.number() == 1062) =>
                {
                    // 并发首投撞主键时只重读一次胜出的请求。
                    match existing_payload(&pool, request.device_event_id).await {
                        Ok(Some(stored)) => stored,
                        Ok(None) => {
                            return respond(
                                &id,
                                StatusCode::SERVICE_UNAVAILABLE,
                                5003,
                                "结束回执冻结失败",
                                Value::Null,
                            );
                        }
                        Err(error) => return failure(&id, error, "结束回执冻结失败"),
                    }
                }
                Err(error) => return failure(&id, error, "结束回执冻结失败"),
            }
        }
    };
    if !same_identity(&stored, &request.payload) {
        return respond(
            &id,
            StatusCode::CONFLICT,
            2009,
            "frozen end result identity conflict",
            Value::Null,
        );
    }
    respond(
        &id,
        StatusCode::OK,
        0,
        "ok",
        json!({"payload":stored, "frozen":true}),
    )
}

async fn existing_payload(pool: &MySqlPool, id: u64) -> Result<Option<String>, sqlx::Error> {
    sqlx::query_scalar("SELECT CAST(payload_json AS CHAR) FROM charge_end_delivery WHERE device_event_id = ? LIMIT 1")
        .bind(id).fetch_optional(pool).await
}

/// 比较除 meter.segments 外的全部字段，保留大整数和 JSON 数字精度。
fn same_identity(stored: &str, candidate: &str) -> bool {
    fn without_segments(raw: &str) -> Option<Value> {
        let mut document = serde_json::from_str::<Value>(raw).ok()?;
        match &mut document {
            Value::Null => {}
            Value::Object(fields) => {
                if let Some(Value::Object(meter)) = fields.get_mut("meter") {
                    meter.remove("segments");
                }
            }
            _ => return None,
        }
        Some(document)
    }
    match (without_segments(stored), without_segments(candidate)) {
        (Some(stored), Some(candidate)) => stored == candidate,
        _ => stored == candidate,
    }
}

/// 仅归还已结算订单占用的端口，重复释放空闲无占用的端口返回成功。
pub(super) async fn release(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    Extension(registry): Extension<Arc<Registry>>,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let input = decode_json::<ReleaseRequest>(input).filter(|input| {
        input.port_id > 0 && !input.order_no.is_empty() && input.order_no.chars().count() <= 64
    });
    let Some(input) = input else {
        return bad_request(&id, "端口释放请求无效");
    };
    match release_port(&pool, &registry, input).await {
        Ok(Some(already)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"released":true, "already":already}),
        ),
        Ok(None) => respond(
            &id,
            StatusCode::CONFLICT,
            2009,
            "端口在结算后无法释放",
            Value::Null,
        ),
        Err(sqlx::Error::RowNotFound) => respond(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5003,
            "端口状态暂不可读取",
            Value::Null,
        ),
        Err(error) => failure(&id, error, "端口释放暂不可用"),
    }
}

async fn release_port(
    pool: &MySqlPool,
    registry: &Registry,
    input: ReleaseRequest,
) -> Result<Option<bool>, sqlx::Error> {
    let device = sqlx::query_scalar::<_, String>("SELECT device_id FROM device_port WHERE id = ?")
        .bind(input.port_id)
        .fetch_one(pool)
        .await?;
    let _operation = registry.operation(&device).await;
    let mut tx = pool.begin().await?;
    let (status, order): (String, Option<String>) = sqlx::query_as(
        "SELECT CAST(status AS CHAR), current_order_id FROM device_port WHERE id = ? FOR UPDATE",
    )
    .bind(input.port_id)
    .fetch_one(&mut *tx)
    .await?;
    let result = match (status.as_str(), order) {
        ("idle", None) => Some(true),
        ("charging", Some(_)) => {
            // 使用列的现有比较规则和完整订单条件，释放操作与换单串行。
            let changed = sqlx::query("UPDATE device_port SET status = 'idle', current_order_id = NULL WHERE id = ? AND status = 'charging' AND current_order_id = ?")
                .bind(input.port_id).bind(input.order_no).execute(&mut *tx).await?;
            (changed.rows_affected() == 1).then_some(false)
        }
        _ => None,
    };
    tx.commit().await?;
    Ok(result)
}

/// 终态标记与已完成投递退避的清理在同一事务提交。
pub(super) async fn mark(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let input =
        decode_json::<MarkRequest>(input).filter(|input| (1..=100).contains(&input.ids.len()));
    let Some(input) = input else {
        return bad_request(&id, "处理标记请求无效");
    };
    if input.ids.contains(&0) {
        return respond(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5003,
            "处理标记暂不可用",
            Value::Null,
        );
    }
    match mark_events(&pool, input.ids).await {
        Ok(marked) => respond(&id, StatusCode::OK, 0, "ok", json!({"marked":marked})),
        Err(error) => failure(&id, error, "处理标记暂不可用"),
    }
}

async fn mark_events(pool: &MySqlPool, mut ids: Vec<u64>) -> Result<u64, sqlx::Error> {
    ids.sort_unstable();
    ids.dedup();
    let mut tx = pool.begin().await?;
    let mut marked = 0;
    for id in ids {
        marked += sqlx::query("UPDATE device_event SET processed_at = UTC_TIMESTAMP(3) WHERE id = ? AND processed_at IS NULL")
            .bind(id).execute(&mut *tx).await?.rows_affected();
        // 源记录已处理或不存在，按源行到退避记录的相同顺序加锁。
        sqlx::query("DELETE FROM sync_delivery_retry WHERE kind = 'end' AND delivery_key = ?")
            .bind(id.to_string())
            .execute(&mut *tx)
            .await?;
    }
    tx.commit().await?;
    Ok(marked)
}

fn bad_request(id: &RequestId, message: &str) -> Response {
    respond(id, StatusCode::BAD_REQUEST, 1005, message, Value::Null)
}

fn failure(id: &RequestId, error: sqlx::Error, message: &str) -> Response {
    tracing::warn!(%error, "结算投递调用失败");
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        message,
        Value::Null,
    )
}

#[cfg(test)]
mod tests {
    use super::same_identity;

    #[test]
    fn frozen_identity_ignores_segments_and_preserves_numbers() {
        let first = r#"{"charge_order_id":18446744073709551615,"meter":{"energy":0.9812345678901234567,"segments":[1]}}"#;
        let retry = r#"{"meter":{"segments":[2],"energy":0.9812345678901234567},"charge_order_id":18446744073709551615}"#;
        assert!(same_identity(first, retry));
        assert!(!same_identity(
            first,
            &retry.replace("18446744073709551615", "18446744073709551614")
        ));
        assert!(!same_identity(
            first,
            &retry.replace("0.9812345678901234567", "0.9812345678901234568")
        ));
        assert!(same_identity("null", " null "));
    }
}
