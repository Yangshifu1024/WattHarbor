//! 查询和关闭历史静默会话记录，保留设备会话的分区主键。

use axum::{Extension, extract::State, http::StatusCode, response::Response};
use serde::Serialize;
use serde_json::{Value, json};
use sqlx::{MySqlPool, Row};
use time::{Date, Duration, OffsetDateTime, PrimitiveDateTime};

use super::{RequestId, respond, sql_time};

const IDLE_THRESHOLD: Duration = Duration::minutes(15);
const MAX_ROWS: u32 = 500;

#[derive(Serialize)]
struct IdleSession {
    session_id: String,
    device_id: String,
    protocol: String,
    remote_addr: String,
    #[serde(with = "time::serde::rfc3339")]
    started_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339")]
    last_active_at: OffsetDateTime,
}

/// 返回此前已持久化的静默记录，按最后活动时间升序排列。
pub(super) async fn list(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
) -> Response {
    let cutoff = sql_time(OffsetDateTime::now_utc() - IDLE_THRESHOLD);
    let rows = sqlx::query(
        "SELECT session_id, device_id, CAST(protocol AS CHAR) AS protocol, remote_addr, started_at, last_active_at \
         FROM device_session WHERE ended_at IS NULL AND last_active_at < ? ORDER BY last_active_at LIMIT ?",
    ).bind(cutoff).bind(MAX_ROWS).try_map(|row: sqlx::mysql::MySqlRow| Ok(IdleSession {
        session_id: row.try_get("session_id")?, device_id: row.try_get("device_id")?,
        protocol: row.try_get("protocol")?, remote_addr: row.try_get::<Option<String>, _>("remote_addr")?.unwrap_or_default(),
        started_at: row.try_get::<PrimitiveDateTime, _>("started_at")?.assume_utc(),
        last_active_at: row.try_get::<PrimitiveDateTime, _>("last_active_at")?.assume_utc(),
    })).fetch_all(&pool).await;
    match rows {
        Ok(rows) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({
                "items": rows, "count": rows.len(), "idle_threshold_sec": IDLE_THRESHOLD.whole_seconds(),
            }),
        ),
        Err(error) => fail(&id, error, "设备会话查询失败"),
    }
}

/// 清理历史记录时使用同一个提交时间，返回实际关闭条数。
pub(super) async fn cleanup(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
) -> Response {
    match close_idle(&pool, OffsetDateTime::now_utc()).await {
        Ok(closed) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({
                "closed": closed, "idle_threshold_sec": IDLE_THRESHOLD.whole_seconds(),
            }),
        ),
        Err(error) => fail(&id, error, "设备会话清理失败"),
    }
}

/// 以完整复合主键更新候选。再检查结束时间，避免覆盖并发正常关闭。
/// 清理数据库记录不影响实际设备 TCP 连接。
async fn close_idle(pool: &MySqlPool, now: OffsetDateTime) -> Result<u64, sqlx::Error> {
    let mut tx = pool.begin().await?;
    let candidates = sqlx::query_as::<_, (u64, Date)>(
        "SELECT id, created_month FROM device_session WHERE ended_at IS NULL AND last_active_at < ? LIMIT ?",
    ).bind(sql_time(now - IDLE_THRESHOLD)).bind(MAX_ROWS).fetch_all(&mut *tx).await?;
    let at = sql_time(now);
    let mut closed = 0;
    for (id, month) in candidates {
        closed += sqlx::query(
            "UPDATE device_session SET ended_at = ?, close_reason = 'abandoned' \
             WHERE id = ? AND created_month = ? AND ended_at IS NULL",
        )
        .bind(at)
        .bind(id)
        .bind(month)
        .execute(&mut *tx)
        .await?
        .rows_affected();
    }
    tx.commit().await?;
    Ok(closed)
}

fn fail(id: &RequestId, error: sqlx::Error, message: &str) -> Response {
    tracing::warn!(%error, "设备会话操作失败");
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        message,
        Value::Null,
    )
}
