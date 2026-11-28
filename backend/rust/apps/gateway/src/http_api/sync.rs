//! 启动回执的业务同步和设备投递退避。

use axum::{
    Extension,
    body::Bytes,
    extract::{
        Path, RawQuery, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::StatusCode,
    response::Response,
};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, Transaction};
use time::{Duration, OffsetDateTime, PrimitiveDateTime};

use super::{Parameters, RequestId, decode_json, respond, sql_time, unsigned};

const COMMAND_FIELDS: &str = "SELECT c.command_id, c.stop_command_id, c.charge_order_id, c.order_no, c.device_id, \
    c.port_no, c.port_id, CAST(c.status AS CHAR) AS status, c.result_code, c.ack_at FROM charge_command c";

/// 启动命令要保留协议结果和确认时刻的空值。
#[derive(Serialize)]
struct Command {
    command_id: String,
    stop_command_id: String,
    charge_order_id: u64,
    order_no: String,
    device_id: String,
    port_no: u8,
    port_id: Option<u64>,
    status: String,
    result_code: Option<u8>,
    #[serde(with = "time::serde::rfc3339::option")]
    ack_at: Option<OffsetDateTime>,
}

#[derive(Deserialize)]
struct MarkRequest {
    command_ids: Vec<String>,
}

#[derive(Deserialize)]
struct DeferRequest {
    kind: Kind,
    key: String,
    category: Category,
}

#[derive(Clone, Copy, Deserialize)]
#[serde(rename_all = "lowercase")]
enum Kind {
    Start,
    End,
}

#[derive(Clone, Copy, Deserialize)]
#[serde(rename_all = "lowercase")]
enum Category {
    Invalid,
    Unknown,
    Dependency,
    Retry,
}

/// 返回首投和到期重试的待同步启动回执。
pub(super) async fn list(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    RawQuery(raw): RawQuery,
) -> Response {
    let params = Parameters::new(raw.as_deref());
    let filter = params.first("command_id").unwrap_or_default();
    if filter.len() > 64 {
        return bad_request(&id, "command_id 无效");
    }
    let mut query = QueryBuilder::<MySql>::new(COMMAND_FIELDS);
    query.push(" LEFT JOIN sync_delivery_retry x ON x.kind = 'start' AND x.delivery_key = CONVERT(c.command_id USING ascii) COLLATE ascii_bin \
        WHERE c.status IN ('acked', 'rejected') AND c.result_reported = FALSE AND c.result_code IS NOT NULL AND c.ack_at IS NOT NULL \
        AND (x.next_attempt_at IS NULL OR x.next_attempt_at <= UTC_TIMESTAMP(3))");
    if !filter.is_empty() {
        query.push(" AND c.command_id = ").push_bind(filter);
    }
    query.push(" ORDER BY COALESCE(x.next_attempt_at, c.updated_at), c.command_id LIMIT 50");
    match query.build().try_map(command).fetch_all(&pool).await {
        Ok(items) => respond(&id, StatusCode::OK, 0, "ok", json!({"items":items})),
        Err(error) => fail(&id, error, "启动回执暂不可读取"),
    }
}

/// 通过业务订单主键查询保存的启动命令。
pub(super) async fn by_order(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let order_id = path
        .ok()
        .and_then(|Path(raw)| unsigned(&raw))
        .filter(|id| *id > 0);
    let Some(order_id) = order_id else {
        return bad_request(&id, "订单 ID 无效");
    };
    let mut query = QueryBuilder::<MySql>::new(COMMAND_FIELDS);
    query
        .push(" WHERE c.charge_order_id = ")
        .push_bind(order_id)
        .push(" LIMIT 1");
    match query.build().try_map(command).fetch_optional(&pool).await {
        Ok(Some(command)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"found":true,"command":command}),
        ),
        Ok(None) => respond(&id, StatusCode::OK, 0, "ok", json!({"found":false})),
        Err(error) => fail(&id, error, "启动命令暂不可读取"),
    }
}

fn command(row: sqlx::mysql::MySqlRow) -> Result<Command, sqlx::Error> {
    Ok(Command {
        command_id: row.try_get("command_id")?,
        stop_command_id: row.try_get("stop_command_id")?,
        charge_order_id: row.try_get("charge_order_id")?,
        order_no: row.try_get("order_no")?,
        device_id: row.try_get("device_id")?,
        port_no: row.try_get("port_no")?,
        port_id: row.try_get("port_id")?,
        status: row.try_get("status")?,
        result_code: row.try_get("result_code")?,
        ack_at: row
            .try_get::<Option<PrimitiveDateTime>, _>("ack_at")?
            .map(PrimitiveDateTime::assume_utc),
    })
}

/// 标记上报和清理退避同事务提交，重复请求返回实际变更数。
pub(super) async fn mark(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let input = decode_json::<MarkRequest>(input)
        .filter(|inbound| (1..=50).contains(&inbound.command_ids.len()));
    let Some(input) = input else {
        return bad_request(&id, "上报标记请求无效");
    };
    match mark_reported(&pool, input.command_ids).await {
        Ok(marked) => respond(&id, StatusCode::OK, 0, "ok", json!({"marked":marked})),
        Err(error) => fail(&id, error, "上报标记暂不可用"),
    }
}

async fn mark_reported(pool: &MySqlPool, mut commands: Vec<String>) -> Result<u64, sqlx::Error> {
    commands.sort_unstable();
    commands.dedup();
    let mut tx = pool.begin().await?;
    let mut marked = 0;
    for key in commands {
        marked += sqlx::query("UPDATE charge_command SET result_reported = TRUE WHERE command_id = ? AND status IN ('acked', 'rejected') AND result_reported = FALSE")
            .bind(&key).execute(&mut *tx).await?.rows_affected();
        if !pending_start(&mut tx, &key).await? {
            delete_retry(&mut tx, Kind::Start, &key).await?;
        }
    }
    tx.commit().await?;
    Ok(marked)
}

/// 登记投递失败。已完成或不存在的源记录只清理旧退避。
pub(super) async fn defer(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let request = decode_json::<DeferRequest>(input)
        .filter(|input| !input.key.is_empty() && input.key.chars().count() <= 64);
    let Some(request) = request else {
        return bad_request(&id, "投递退避请求无效");
    };
    let end_id = if matches!(request.kind, Kind::End) {
        unsigned(&request.key).filter(|id| *id > 0 && id.to_string() == request.key)
    } else {
        None
    };
    if request.key.len() > 64 || (matches!(request.kind, Kind::End) && end_id.is_none()) {
        return respond(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5003,
            "投递退避暂不可用",
            Value::Null,
        );
    }
    match defer_delivery(&pool, request, end_id).await {
        Ok(()) => respond(&id, StatusCode::OK, 0, "ok", json!({"deferred":true})),
        Err(error) => fail(&id, error, "投递退避暂不可用"),
    }
}

async fn defer_delivery(
    pool: &MySqlPool,
    request: DeferRequest,
    end_id: Option<u64>,
) -> Result<(), sqlx::Error> {
    let mut tx = pool.begin().await?;
    // 先锁源记录，再变更退避行。迟到的失败无法恢复已完成投递的退避。
    let pending = if let Some(end_id) = end_id {
        let processed = sqlx::query_scalar::<_, Option<PrimitiveDateTime>>(
            "SELECT processed_at FROM device_event WHERE id = ? LIMIT 1 FOR UPDATE",
        )
        .bind(end_id)
        .fetch_optional(&mut *tx)
        .await?;
        matches!(processed, Some(None))
    } else {
        pending_start(&mut tx, &request.key).await?
    };
    if !pending {
        delete_retry(&mut tx, request.kind, &request.key).await?;
        return tx.commit().await;
    }
    let kind = request.kind.as_str();
    sqlx::query("INSERT INTO sync_delivery_retry (kind, delivery_key) VALUES (?, ?) ON DUPLICATE KEY UPDATE kind = kind")
        .bind(kind).bind(&request.key).execute(&mut *tx).await?;
    let attempts = sqlx::query_scalar::<_, u32>(
        "SELECT attempts FROM sync_delivery_retry WHERE kind = ? AND delivery_key = ? FOR UPDATE",
    )
    .bind(kind)
    .bind(&request.key)
    .fetch_one(&mut *tx)
    .await?;
    let (state, delay) = if request.category.review() {
        ("review", Duration::hours(1))
    } else {
        (
            "retry",
            Duration::minutes((1_i64 << attempts.min(5)).min(30)),
        )
    };
    sqlx::query("UPDATE sync_delivery_retry SET state = ?, attempts = ?, last_reason = ?, next_attempt_at = ? WHERE kind = ? AND delivery_key = ?")
        .bind(state).bind(attempts.saturating_add(1)).bind(request.category.as_str())
        .bind(sql_time(OffsetDateTime::now_utc() + delay)).bind(kind).bind(request.key).execute(&mut *tx).await?;
    tx.commit().await
}

async fn pending_start(tx: &mut Transaction<'_, MySql>, key: &str) -> Result<bool, sqlx::Error> {
    let reported = sqlx::query_scalar::<_, bool>(
        "SELECT result_reported FROM charge_command WHERE command_id = ? LIMIT 1 FOR UPDATE",
    )
    .bind(key)
    .fetch_optional(&mut **tx)
    .await?;
    Ok(reported == Some(false))
}

async fn delete_retry(
    tx: &mut Transaction<'_, MySql>,
    kind: Kind,
    key: &str,
) -> Result<(), sqlx::Error> {
    sqlx::query("DELETE FROM sync_delivery_retry WHERE kind = ? AND delivery_key = ?")
        .bind(kind.as_str())
        .bind(key)
        .execute(&mut **tx)
        .await?;
    Ok(())
}

impl Kind {
    fn as_str(self) -> &'static str {
        match self {
            Self::Start => "start",
            Self::End => "end",
        }
    }
}

impl Category {
    fn as_str(self) -> &'static str {
        match self {
            Self::Invalid => "invalid",
            Self::Unknown => "unknown",
            Self::Dependency => "dependency",
            Self::Retry => "retry",
        }
    }

    fn review(self) -> bool {
        matches!(self, Self::Invalid | Self::Unknown)
    }
}

fn bad_request(id: &RequestId, message: &str) -> Response {
    respond(id, StatusCode::BAD_REQUEST, 1005, message, Value::Null)
}

fn fail(id: &RequestId, error: sqlx::Error, message: &str) -> Response {
    tracing::warn!(%error, "设备回执同步失败");
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        message,
        Value::Null,
    )
}
