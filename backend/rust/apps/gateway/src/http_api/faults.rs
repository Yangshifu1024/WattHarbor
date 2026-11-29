//! 设备故障的读取、处理标记和恢复用心跳查询。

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
use sqlx::{MySql, MySqlPool, QueryBuilder, Row};
use time::{
    Date, Month, OffsetDateTime, PrimitiveDateTime, format_description::well_known::Rfc3339,
};

use super::{Parameters, RequestId, respond, sql_time};

const MAX_FAULTS: u32 = 100;
const GO_ZERO_TIME: OffsetDateTime = match Date::from_calendar_date(1, Month::January, 1) {
    Ok(date) => date.midnight().assume_utc(),
    Err(_) => panic!("零值日期应有效"),
};

#[derive(Serialize)]
struct Fault {
    id: u64,
    event_key: String,
    device_id: String,
    #[serde(with = "time::serde::rfc3339")]
    received_at: OffsetDateTime,
    payload: String,
}

#[derive(Deserialize)]
struct FaultIds {
    ids: Vec<u64>,
}

/// 水印不存在时省略时间，水印存在但没有心跳时仍回传查询起点。
#[derive(Default, Serialize)]
struct HeartbeatReply {
    found: bool,
    #[serde(
        skip_serializing_if = "Option::is_none",
        with = "time::serde::rfc3339::option"
    )]
    after_received_at: Option<OffsetDateTime>,
    #[serde(
        skip_serializing_if = "Option::is_none",
        with = "time::serde::rfc3339::option"
    )]
    received_at: Option<OffsetDateTime>,
    #[serde(skip_serializing_if = "Option::is_none")]
    payload: Option<String>,
}

/// 读取未处理 DC589 告警，按事件 ID 递增并保留原始 JSON 载荷文本。
pub(super) async fn list(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    RawQuery(raw): RawQuery,
) -> Response {
    let params = Parameters::new(raw.as_deref());
    let limit = params
        .first("limit")
        .filter(|value| !value.is_empty())
        .map_or(Some(MAX_FAULTS), |value| {
            value
                .parse::<u32>()
                .ok()
                .filter(|limit| (1..=MAX_FAULTS).contains(limit))
        });
    let Some(limit) = limit else {
        return bad_request(&id, "limit 须为 1–100");
    };
    let rows = sqlx::query(
        "SELECT id, event_key, device_id, received_at, CAST(event_json AS CHAR) AS payload FROM device_event \
         WHERE event_type = 'fault' AND protocol_name = 'dc589' AND processed_at IS NULL ORDER BY id LIMIT ?",
    ).bind(limit).try_map(|row: sqlx::mysql::MySqlRow| Ok(Fault {
        id: row.try_get("id")?, event_key: row.try_get("event_key")?,
        device_id: row.try_get("device_id")?, received_at: row.try_get::<PrimitiveDateTime, _>("received_at")?.assume_utc(),
        payload: row.try_get("payload")?,
    })).fetch_all(&pool).await;
    match rows {
        Ok(reports) => respond(&id, StatusCode::OK, 0, "ok", json!({"reports":reports})),
        Err(error) => failure(&id, error, "故障事件暂不可读取"),
    }
}

/// 幂等标记事件，返回实际变更条数。MySQL 单条更新负责整批提交。
pub(super) async fn mark(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let values = body
        .ok()
        .and_then(|body| serde_json::from_slice::<FaultIds>(&body).ok())
        .filter(|value| (1..=MAX_FAULTS as usize).contains(&value.ids.len()));
    let Some(values) = values else {
        return bad_request(&id, "ids 须为 1–100 个事件主键");
    };
    let mut update = QueryBuilder::<MySql>::new(
        "UPDATE device_event SET processed_at = UTC_TIMESTAMP(3) WHERE processed_at IS NULL AND id IN (",
    );
    let mut binds = update.separated(", ");
    for value in values.ids {
        binds.push_bind(value);
    }
    update.push(")");
    match update.build().execute(&pool).await {
        Ok(result) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"marked":result.rows_affected()}),
        ),
        Err(error) => failure(&id, error, "处理标记暂不可写"),
    }
}

/// 起点优先取事件键对应的接收时间，再按时间和 ID 取严格晚于起点的最新心跳。
pub(super) async fn latest(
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
    let watermark =
        if let Some(key) = params.first("after_key").filter(|key| !key.is_empty()) {
            let result = sqlx::query_scalar::<_, PrimitiveDateTime>(
            "SELECT received_at FROM device_event WHERE device_id = ? AND event_key = ? LIMIT 1",
        ).bind(&device).bind(key).fetch_optional(&pool).await;
            match result {
                Ok(Some(at)) => at.assume_utc(),
                Ok(None) => {
                    return respond(&id, StatusCode::OK, 0, "ok", HeartbeatReply::default());
                }
                Err(error) => return failure(&id, error, "心跳证据暂不可读取"),
            }
        } else {
            let Some(at) = params
                .first("after")
                .and_then(|value| OffsetDateTime::parse(value, &Rfc3339).ok())
            else {
                return bad_request(&id, "after 须为 RFC 3339 时间");
            };
            at
        };
    if watermark == GO_ZERO_TIME {
        return respond(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5003,
            "故障水印暂不可读取",
            Value::Null,
        );
    }
    let point = sqlx::query_as::<_, (PrimitiveDateTime, String)>(
        "SELECT received_at, CAST(event_json AS CHAR) FROM device_event \
         WHERE device_id = ? AND protocol_name = 'dc589' AND event_type = 'heartbeat' AND received_at > ? \
         ORDER BY received_at DESC, id DESC LIMIT 1",
    ).bind(&device).bind(sql_time(watermark)).fetch_optional(&pool).await;
    let reply = match point {
        Ok(Some((at, payload))) => HeartbeatReply {
            found: true,
            after_received_at: Some(watermark),
            received_at: Some(at.assume_utc()),
            payload: Some(payload),
        },
        Ok(None) => HeartbeatReply {
            after_received_at: Some(watermark),
            ..HeartbeatReply::default()
        },
        Err(error) => return failure(&id, error, "心跳证据暂不可读取"),
    };
    respond(&id, StatusCode::OK, 0, "ok", reply)
}

fn bad_request(id: &RequestId, message: &str) -> Response {
    respond(id, StatusCode::BAD_REQUEST, 1005, message, Value::Null)
}

fn failure(id: &RequestId, error: sqlx::Error, message: &str) -> Response {
    tracing::warn!(%error, "设备故障接口数据库操作失败");
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        message,
        Value::Null,
    )
}
