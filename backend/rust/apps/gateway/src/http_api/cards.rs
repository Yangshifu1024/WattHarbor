//! 在线卡事件查询、首次回复冻结、投递推进与设备回包。

use std::sync::Arc;

use axum::{
    Extension,
    body::Bytes,
    extract::{RawQuery, State, rejection::BytesRejection},
    http::StatusCode,
    response::Response,
};
use protocol_dc589::platform;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::MySqlPool;
use uuid::Uuid;

use crate::device::Registry;

use super::{Parameters, RequestId, decode_json, respond, unsigned};

#[derive(Serialize)]
struct DeliveryItem {
    event_key: String,
    payload: String,
    response: String,
}

#[derive(Deserialize)]
struct Key {
    event_key: String,
}

#[derive(Deserialize)]
struct Freeze {
    event_key: String,
    response_json: String,
}

#[derive(Deserialize)]
struct Advance {
    event_key: String,
    outcome: Outcome,
    #[serde(default)]
    error: String,
}

/// 业务推进动作与库中持久状态分别解释。
#[derive(Deserialize)]
#[serde(rename_all = "lowercase")]
enum Outcome {
    Retry,
    Done,
}

#[derive(Deserialize)]
struct Reply {
    device_id: String,
    session: String,
    kind: ReplyKind,
    #[serde(default)]
    card_number: u32,
    #[serde(default)]
    balance_units: u16,
    #[serde(default)]
    invalid: bool,
}

#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
enum ReplyKind {
    CardBalance,
    CardDenied,
}

/// 查询待投递事件及其已经冻结的回复，按持久事件编号排序。
pub(super) async fn list(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
) -> Response {
    let rows = sqlx::query_as::<_, (String, String, Option<String>)>(
        "SELECT x.event_key, CAST(e.event_json AS CHAR), CAST(x.response_json AS CHAR) \
         FROM card_event_delivery x JOIN device_event e ON e.event_key = x.event_key \
         WHERE x.status = 'pending' AND x.next_attempt_at <= UTC_TIMESTAMP(3) ORDER BY e.id LIMIT 100",
    ).fetch_all(&pool).await;
    match rows {
        Ok(rows) => {
            let items: Vec<_> = rows
                .into_iter()
                .map(|(event_key, payload, response)| DeliveryItem {
                    event_key,
                    payload,
                    response: response.unwrap_or_default(),
                })
                .collect();
            respond(&id, StatusCode::OK, 0, "ok", json!({"items":items}))
        }
        Err(error) => fail(&id, error, "刷卡事件暂不可读取"),
    }
}

/// 优先返回冻结回复，只有未冻结时才读取及校验原事件 UUID。
pub(super) async fn begin(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let Some(input) = decode_json::<Key>(body).filter(|input| valid_key(&input.event_key)) else {
        return bad(&id, "event_key 无效");
    };
    match decision(&pool, &input.event_key).await {
        Ok(Some((event, response))) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"event_json":event,"response_json":response}),
        ),
        Ok(None) => respond(
            &id,
            StatusCode::CONFLICT,
            2009,
            "card event identity mismatch",
            Value::Null,
        ),
        Err(error) => fail(&id, error, "刷卡决策输入暂不可读取"),
    }
}

async fn decision(pool: &MySqlPool, key: &str) -> Result<Option<(String, String)>, sqlx::Error> {
    let mut tx = pool.begin().await?;
    let frozen: Option<String> = sqlx::query_scalar("SELECT CAST(response_json AS CHAR) FROM card_event_delivery WHERE event_key = ? FOR UPDATE")
        .bind(key).fetch_one(&mut *tx).await?;
    if let Some(response) = frozen.filter(|response| !response.is_empty()) {
        tx.commit().await?;
        return Ok(Some((String::new(), response)));
    }
    let event: String = sqlx::query_scalar(
        "SELECT CAST(event_json AS CHAR) FROM device_event WHERE event_key = ? LIMIT 1",
    )
    .bind(key)
    .fetch_one(&mut *tx)
    .await?;
    let matches = serde_json::from_str::<Value>(&event)
        .ok()
        .is_some_and(|value| value.get("EventID").and_then(Value::as_str) == Some(key));
    tx.commit().await?;
    Ok(matches.then_some((event, String::new())))
}

/// 保存首次响应，后续处理使用已存内容，不重新计算余额。
pub(super) async fn finish(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let input = decode_json::<Freeze>(body).filter(|input| {
        valid_key(&input.event_key)
            && !input.response_json.is_empty()
            && input.response_json.chars().count() <= 65535
    });
    let Some(input) = input else {
        return bad(&id, "冻结请求无效");
    };
    match sqlx::query("UPDATE card_event_delivery SET response_json = ? WHERE event_key = ? AND (response_json IS NULL OR CAST(response_json AS CHAR) = '')")
        .bind(&input.response_json).bind(&input.event_key).execute(&pool).await {
        Ok(result) if result.rows_affected() == 1 => {
            return respond(&id, StatusCode::OK, 0, "ok", json!({"stored":true,"response_json":input.response_json}));
        }
        Ok(_) => {}
        Err(error) => return fail(&id, error, "刷卡回复冻结暂不可用"),
    }
    let frozen: Result<Option<String>, sqlx::Error> = sqlx::query_scalar(
        "SELECT CAST(response_json AS CHAR) FROM card_event_delivery WHERE event_key = ? LIMIT 1",
    )
    .bind(&input.event_key)
    .fetch_one(&pool)
    .await;
    match frozen {
        Ok(frozen) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"stored":false,"response_json":frozen.unwrap_or_default()}),
        ),
        Err(error) => fail(&id, error, "刷卡回复暂不可读取"),
    }
}

/// 增加重试次数并延迟五秒，或标记已完成。
pub(super) async fn advance(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let input = decode_json::<Advance>(body)
        .filter(|input| valid_key(&input.event_key) && input.error.chars().count() <= 255);
    let Some(input) = input else {
        return bad(&id, "推进请求无效");
    };
    let result = match input.outcome {
        Outcome::Retry => sqlx::query("UPDATE card_event_delivery SET attempts = attempts + 1, \
            next_attempt_at = TIMESTAMPADD(SECOND, 5, UTC_TIMESTAMP(3)), last_error = ? WHERE event_key = ? AND status = 'pending'")
            .bind(input.error).bind(input.event_key).execute(&pool).await,
        Outcome::Done => sqlx::query("UPDATE card_event_delivery SET status = 'done', last_error = NULL WHERE event_key = ?")
            .bind(input.event_key).execute(&pool).await,
    };
    match result {
        Ok(result) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"advanced":result.rows_affected() == 1}),
        ),
        Err(error) => fail(&id, error, "刷卡投递状态暂不可用"),
    }
}

/// 解析已开通端口的二维码业务编码，查不到时返回 found=false。
pub(super) async fn port(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    RawQuery(raw): RawQuery,
) -> Response {
    let params = Parameters::new(raw.as_deref());
    let device = params
        .first("device_id")
        .filter(|device| !device.is_empty() && device.len() <= 64);
    let port = params
        .first("port_no")
        .and_then(unsigned)
        .and_then(|port| u8::try_from(port).ok())
        .filter(|port| *port > 0);
    let (Some(device), Some(port)) = (device, port) else {
        return bad(&id, "设备或端口无效");
    };
    let code = sqlx::query_scalar::<_, String>("SELECT port_code FROM device_port WHERE device_id = ? AND port_no = ? AND deleted_at IS NULL LIMIT 1")
        .bind(device).bind(port).fetch_optional(&pool).await;
    match code {
        Ok(Some(code)) if !code.is_empty() => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"found":true,"port_code":code}),
        ),
        Ok(_) => respond(&id, StatusCode::OK, 0, "ok", json!({"found":false})),
        Err(error) => fail(&id, error, "端口暂不可解析"),
    }
}

/// 向已登记设备发送余额或拒绝回复，发送失败由调用方重试原内容。
pub(super) async fn reply(
    Extension(registry): Extension<Arc<Registry>>,
    Extension(id): Extension<RequestId>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let input = decode_json::<Reply>(body).filter(|input| {
        !input.device_id.is_empty()
            && (input.card_number > 0
                || (matches!(input.kind, ReplyKind::CardBalance) && input.invalid))
    });
    let Some(input) = input else {
        return bad(&id, "invalid card reply");
    };
    let mut session = [0; 6];
    if hex::decode_to_slice(input.session, &mut session).is_err() {
        return bad(&id, "invalid reply session");
    }
    let frame = match input.kind {
        ReplyKind::CardBalance => platform::card_balance_reply(
            session,
            input.card_number,
            input.invalid,
            input.balance_units,
        ),
        ReplyKind::CardDenied => platform::card_denied_reply(
            session,
            input.card_number,
            input.invalid,
            input.balance_units,
        ),
    };
    if let Ok(frame) = frame
        && registry.send(&input.device_id, frame).await.is_ok()
    {
        return respond(&id, StatusCode::OK, 0, "ok", json!({"accepted":true}));
    }
    respond(
        &id,
        StatusCode::SERVICE_UNAVAILABLE,
        5001,
        "card reply not delivered",
        Value::Null,
    )
}

fn valid_key(key: &str) -> bool {
    key.len() <= 64 && Uuid::parse_str(key).is_ok()
}
fn bad(id: &RequestId, message: &str) -> Response {
    respond(id, StatusCode::BAD_REQUEST, 1005, message, Value::Null)
}
fn fail(id: &RequestId, error: sqlx::Error, message: &str) -> Response {
    tracing::warn!(%error, "刷卡投递数据库操作失败");
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        message,
        Value::Null,
    )
}
