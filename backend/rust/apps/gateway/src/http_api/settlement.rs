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
use sqlx::{MySql, MySqlPool, Transaction, mysql::MySqlDatabaseError};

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
    device_event_id: Option<u64>,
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
            && request.payload.len() <= 16 << 20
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
        input.device_event_id != Some(0)
            && input.port_id > 0
            && !input.order_no.is_empty()
            && input.order_no.chars().count() <= 64
    });
    let Some(input) = input else {
        return bad_request(&id, "端口释放请求无效");
    };
    let confirm_event = input.device_event_id.is_some();
    match release_port(&pool, &registry, input).await {
        Ok(Some(already)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            if confirm_event {
                json!({"released":true, "already":already, "event_processed":true})
            } else {
                json!({"released":true, "already":already})
            },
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
    if let Some(event) = input.device_event_id {
        // 只承认与此次端口、订单匹配的冻结回执。重复投递不再依赖端口当前的占用者。
        let processed: Option<bool> = sqlx::query_scalar(
            "SELECT e.processed_at IS NOT NULL FROM device_event e
             JOIN charge_end_delivery d ON d.device_event_id = e.id
             WHERE e.id = ? AND e.event_type = 'charge_end'
               AND d.payload_json->>'$.order_no' = ? AND d.payload_json->'$.port_id' = CAST(? AS UNSIGNED)
             FOR UPDATE",
        ).bind(event).bind(&input.order_no).bind(input.port_id).fetch_optional(&mut *tx).await?;
        match processed {
            Some(true) => return Ok(Some(true)),
            None => return Ok(None),
            Some(false) => {}
        }
    }
    let (status, order): (String, Option<String>) = sqlx::query_as(
        "SELECT CAST(status AS CHAR), current_order_id FROM device_port WHERE id = ? FOR UPDATE",
    )
    .bind(input.port_id)
    .fetch_one(&mut *tx)
    .await?;
    let transferred = if let (Some(event), Some(owner)) = (input.device_event_id, order.as_deref())
        && owner != input.order_no
    {
        // 旧版可能在释放后中断。用数据库时钟比较 A 冻结与 B 建单，避免网关主机时钟偏移。
        sqlx::query_scalar::<_, bool>(
            "SELECT EXISTS (SELECT 1 FROM charge_command c
             JOIN charge_end_delivery d ON d.device_event_id = ?
             WHERE c.port_id = ? AND c.device_id = ? AND c.order_no = ? AND c.order_no <> ?
               AND c.created_at >= d.created_at)",
        )
        .bind(event)
        .bind(input.port_id)
        .bind(&device)
        .bind(owner)
        .bind(&input.order_no)
        .fetch_one(&mut *tx)
        .await?
    } else {
        false
    };
    let result = match (status.as_str(), order) {
        _ if transferred => Some(true),
        ("idle", None) => Some(true),
        ("charging", Some(_)) => {
            // 使用列的现有比较规则和完整订单条件，释放操作与换单串行。
            let changed = sqlx::query("UPDATE device_port SET status = 'idle', current_order_id = NULL WHERE id = ? AND status = 'charging' AND current_order_id = ?")
                .bind(input.port_id).bind(input.order_no).execute(&mut *tx).await?;
            (changed.rows_affected() == 1).then_some(false)
        }
        _ => None,
    };
    if result.is_some()
        && let Some(event) = input.device_event_id
    {
        mark_event(&mut tx, event).await?;
    }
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
        marked += mark_event(&mut tx, id).await?;
    }
    tx.commit().await?;
    Ok(marked)
}

/// 源事件和退避记录在调用方事务内依次更新。
async fn mark_event(tx: &mut Transaction<'_, MySql>, id: u64) -> Result<u64, sqlx::Error> {
    let marked = sqlx::query("UPDATE device_event SET processed_at = UTC_TIMESTAMP(3) WHERE id = ? AND processed_at IS NULL")
            .bind(id).execute(&mut **tx).await?.rows_affected();
    // 源记录已处理或不存在，按源行到退避记录的相同顺序加锁。
    sqlx::query("DELETE FROM sync_delivery_retry WHERE kind = 'end' AND delivery_key = ?")
        .bind(id.to_string())
        .execute(&mut **tx)
        .await?;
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

    #[tokio::test]
    #[ignore = "需要隔离 Gateway MySQL"]
    async fn end_confirmation_rolls_back_and_replays_after_port_reuse() -> anyhow::Result<()> {
        use super::{Registry, ReleaseRequest, release_port};
        use backend_infra::mysql::{self, Isolation, PoolLimits};
        let db = mysql::connect(
            &std::env::var("TEST_MYSQL_URL")?,
            std::path::Path::new(&std::env::var("TEST_MYSQL_CA")?),
            PoolLimits {
                max_connections: 1,
                ..Default::default()
            },
            Isolation::ReadCommitted,
        )
        .await?;
        for setup in [
            "CREATE TEMPORARY TABLE device_port (id BIGINT UNSIGNED PRIMARY KEY, device_id VARCHAR(32), status VARCHAR(16), current_order_id VARCHAR(32))",
            "CREATE TEMPORARY TABLE device_event (id BIGINT UNSIGNED PRIMARY KEY, event_type VARCHAR(16), processed_at DATETIME(3), received_at DATETIME(3))",
            "CREATE TEMPORARY TABLE charge_command (port_id BIGINT UNSIGNED, device_id VARCHAR(32), order_no VARCHAR(32), created_at DATETIME(3))",
            "CREATE TEMPORARY TABLE charge_end_delivery (device_event_id BIGINT UNSIGNED PRIMARY KEY, payload_json JSON, created_at DATETIME(3))",
            "CREATE TEMPORARY TABLE sync_delivery_retry (kind VARCHAR(16))",
            "INSERT INTO device_port VALUES (1, 'fixture', 'charging', 'A')",
            "INSERT INTO device_event VALUES (9, 'charge_end', NULL, '2026-10-01 00:00:30')",
            "INSERT INTO charge_end_delivery VALUES (9, JSON_OBJECT('port_id', 1, 'order_no', 'A'), '2026-10-01 00:00:00')",
        ] {
            sqlx::query(setup).execute(&db).await?;
        }
        let registry = Registry::default();
        let release = |order: &str| ReleaseRequest {
            device_event_id: Some(9),
            port_id: 1,
            order_no: order.to_owned(),
        };
        assert_eq!(release_port(&db, &registry, release("B")).await?, None);
        // 退避清理故障时，端口和源事件必须随事务一起回滚。
        assert!(release_port(&db, &registry, release("A")).await.is_err());
        let state = "SELECT current_order_id, processed_at IS NOT NULL FROM device_port CROSS JOIN device_event";
        let current: (Option<String>, bool) = sqlx::query_as(state).fetch_one(&db).await?;
        assert_eq!(current, (Some("A".into()), false));
        sqlx::query("ALTER TABLE sync_delivery_retry ADD delivery_key VARCHAR(32)")
            .execute(&db)
            .await?;
        sqlx::query("INSERT INTO sync_delivery_retry VALUES ('end', '9')")
            .execute(&db)
            .await?;
        assert_eq!(
            release_port(&db, &registry, release("A")).await?,
            Some(false)
        );
        let current: (Option<String>, bool) = sqlx::query_as(state).fetch_one(&db).await?;
        assert_eq!(current, (None, true));
        let retries: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM sync_delivery_retry")
            .fetch_one(&db)
            .await?;
        assert_eq!(retries, 0);

        sqlx::query("UPDATE device_port SET status = 'charging', current_order_id = 'B'")
            .execute(&db)
            .await?;
        assert_eq!(
            release_port(&db, &registry, release("A")).await?,
            Some(true)
        );
        let owner: String = sqlx::query_scalar(
            "SELECT current_order_id FROM device_port WHERE status = 'charging'",
        )
        .fetch_one(&db)
        .await?;
        assert_eq!(owner, "B");

        // 模拟旧版本已释放 A，尚未确认该事件，B 已取得端口。
        sqlx::query("UPDATE device_event SET processed_at = NULL")
            .execute(&db)
            .await?;
        sqlx::query("INSERT INTO sync_delivery_retry VALUES ('end', '9')")
            .execute(&db)
            .await?;
        sqlx::query("INSERT INTO charge_command VALUES (1,'fixture','B','2026-09-30'),(2,'fixture','B','2026-10-02')").execute(&db).await?;
        assert_eq!(release_port(&db, &registry, release("A")).await?, None);
        // 网关慢 30 秒时，实际在冻结之前创建的 B 命令同样不能授权确认。
        sqlx::query("UPDATE device_event SET received_at = '2026-09-30 23:59:30'")
            .execute(&db)
            .await?;
        sqlx::query("INSERT INTO charge_command VALUES (1,'fixture','B','2026-09-30 23:59:50')")
            .execute(&db)
            .await?;
        assert_eq!(release_port(&db, &registry, release("A")).await?, None);
        sqlx::query("UPDATE device_event SET received_at = '2026-10-01 00:00:30'")
            .execute(&db)
            .await?;
        // A 的主机快 30 秒。B 在实际冻结十秒后建单，仍应完成 A 并保留 B。
        sqlx::query("INSERT INTO charge_command VALUES (1,'fixture','B','2026-10-01 00:00:10')")
            .execute(&db)
            .await?;
        assert_eq!(
            release_port(&db, &registry, release("A")).await?,
            Some(true)
        );
        let current: (Option<String>, bool) = sqlx::query_as(state).fetch_one(&db).await?;
        assert_eq!(current, (Some("B".into()), true));
        let retries: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM sync_delivery_retry")
            .fetch_one(&db)
            .await?;
        assert_eq!(retries, 0);
        Ok(())
    }
}
