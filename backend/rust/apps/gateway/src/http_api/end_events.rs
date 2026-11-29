//! 内部结束事件与结算计量证据只读取已持久设备事件。

use axum::{
    Extension,
    extract::{Path, RawQuery, State, rejection::PathRejection},
    http::StatusCode,
    response::Response,
};
use serde::Serialize;
use serde_json::{Value, json};
use sqlx::MySqlPool;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

use super::{Parameters, RequestId, respond, sql_time, unsigned};

#[derive(Serialize)]
struct EventPayload {
    id: u64,
    payload: String,
}

/// 首投和已到期的重试一起按时间排序。只向结算服务提供平台和在线卡结束事件。
pub(super) async fn list(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
) -> Response {
    let rows = sqlx::query_as::<_, (u64, String)>(
        "SELECT e.id, CAST(e.event_json AS CHAR) FROM device_event e \
         LEFT JOIN sync_delivery_retry x ON x.kind = 'end' AND x.delivery_key = CAST(e.id AS CHAR CHARACTER SET ascii) COLLATE ascii_bin \
         WHERE e.event_type = 'charge_end' AND e.processed_at IS NULL AND JSON_EXTRACT(e.event_json, '$.ConsumerType') IN (2, 3) \
         AND (x.next_attempt_at IS NULL OR x.next_attempt_at <= UTC_TIMESTAMP(3)) \
         ORDER BY COALESCE(x.next_attempt_at, e.received_at), e.id LIMIT 50",
    ).fetch_all(&pool).await;
    read_events(&id, rows, "结束事件暂不可读取")
}

/// 计量窗口含首尾并限制结束事件 ID，排除之后收到的心跳。
pub(super) async fn meter(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    path: Result<Path<String>, PathRejection>,
    RawQuery(raw): RawQuery,
) -> Response {
    let Ok(Path(device)) = path else {
        return bad_request(&id, "设备无效");
    };
    if device.is_empty() || device.len() > 64 {
        return bad_request(&id, "设备无效");
    }
    let params = Parameters::new(raw.as_deref());
    let instant = |name| {
        params
            .first(name)
            .and_then(|value| OffsetDateTime::parse(value, &Rfc3339).ok())
    };
    let end_id = params
        .first("end_id")
        .and_then(unsigned)
        .filter(|id| *id > 0);
    let (Some(ack), Some(end), Some(end_id)) = (instant("ack_at"), instant("end_at"), end_id)
    else {
        return bad_request(&id, "计量窗口无效");
    };
    if ack > end {
        return bad_request(&id, "计量窗口无效");
    }
    let after = match params.first("after_id") {
        Some(raw) => match unsigned(raw) {
            Some(id) => Some(id),
            None => return bad_request(&id, "计量游标无效"),
        },
        None => None,
    };
    // 旧调用方继续取得单页和一条溢出哨兵。新调用方从冻结 END 的同一窗口续读。
    let size = if after.is_some() { 256 } else { 10_080 };
    let rows = sqlx::query_as::<_, (u64, String)>(
        "SELECT id, CAST(event_json AS CHAR) FROM device_event \
         WHERE device_id = ? AND event_type = 'heartbeat' AND id > ? AND id <= ? AND received_at >= ? AND received_at <= ? \
         ORDER BY id LIMIT ?",
    ).bind(device).bind(after.unwrap_or(0)).bind(end_id).bind(sql_time(ack)).bind(sql_time(end)).bind(size + 1).fetch_all(&pool).await;
    if after.is_some()
        && let Ok(mut rows) = rows
    {
        let more = rows.len() > size as usize;
        rows.truncate(size as usize);
        let next = if more {
            rows.last().map_or(0, |(id, _)| *id)
        } else {
            0
        };
        let items: Vec<_> = rows
            .into_iter()
            .map(|(id, payload)| EventPayload { id, payload })
            .collect();
        return respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"items":items, "next_after_id":next}),
        );
    }
    read_events(&id, rows, "计量证据暂不可读取")
}

fn read_events(
    id: &RequestId,
    rows: Result<Vec<(u64, String)>, sqlx::Error>,
    error_message: &str,
) -> Response {
    match rows {
        Ok(rows) => {
            let items: Vec<_> = rows
                .into_iter()
                .map(|(id, payload)| EventPayload { id, payload })
                .collect();
            respond(id, StatusCode::OK, 0, "ok", json!({"items":items}))
        }
        Err(error) => {
            tracing::warn!(%error, "读取结束事件或计量样本失败");
            respond(
                id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                error_message,
                Value::Null,
            )
        }
    }
}

fn bad_request(id: &RequestId, message: &str) -> Response {
    respond(id, StatusCode::BAD_REQUEST, 1005, message, Value::Null)
}
