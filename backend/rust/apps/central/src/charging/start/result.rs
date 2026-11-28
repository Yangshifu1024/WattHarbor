//! 接收设备启动回执，区分请求格式错误、业务冲突与持久化失败。

mod repo;
pub(crate) use repo::{Error as ApplyError, apply};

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
use backend_infra::http::{RequestId, respond};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::MySqlPool;
use time::{OffsetDateTime, UtcOffset};
use uuid::Uuid;

#[derive(Deserialize, Serialize)]
pub(crate) struct StartResult {
    pub command_id: String,
    pub charge_order_id: u64,
    pub order_no: String,
    pub device_id: String,
    pub port_no: u8,
    pub port_id: u64,
    #[serde(default)]
    pub success: bool,
    #[serde(default)]
    pub result_code: u8,
    #[serde(with = "time::serde::rfc3339")]
    pub occurred_at: OffsetDateTime,
}

impl StartResult {
    pub(super) fn valid_request(&self, path: &str) -> bool {
        self.order_no == path
            && !self.order_no.is_empty()
            && self.order_no.chars().count() <= 64
            && !self.device_id.is_empty()
            && self.device_id.chars().count() <= 64
            && self.charge_order_id > 0
            && self.port_no > 0
            && self.port_id > 0
            // Go 的 time.Time 零值为 UTC 公元 1 年首日零点。
            && (self.occurred_at.unix_timestamp(), self.occurred_at.nanosecond()) != (-62_135_596_800, 0)
            && Uuid::parse_str(&self.command_id)
                .is_ok_and(|value| value.to_string() == self.command_id)
    }

    pub(super) fn convert_time(&mut self) {
        let instant = self.occurred_at.to_offset(UtcOffset::UTC);
        self.occurred_at = instant
            .replace_nanosecond(u32::from(instant.millisecond()) * 1_000_000)
            .expect("毫秒可转换为纳秒");
    }
}

pub(crate) async fn receive(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    path: Result<Path<String>, PathRejection>,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let path = path.ok().map(|Path(path)| path).unwrap_or_default();
    let Some(mut result) = input
        .ok()
        .and_then(|input| serde_json::from_slice::<StartResult>(&input).ok())
        .filter(|result| result.valid_request(&path))
    else {
        return respond(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "invalid start result",
            Value::Null,
        );
    };
    result.convert_time();
    if result.port_id > i64::MAX as u64
        || result.result_code > 3
        || result.success != (result.result_code == 0)
    {
        return respond(
            &id,
            StatusCode::CONFLICT,
            2000,
            "start result conflicts with order",
            Value::Null,
        );
    }
    match apply(&pool, &result).await {
        Ok(replayed) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"accepted":true,"replayed":replayed}),
        ),
        Err(ApplyError::Conflict) => respond(
            &id,
            StatusCode::CONFLICT,
            2000,
            "start result conflicts with order",
            Value::Null,
        ),
        Err(error) => {
            tracing::warn!(%error, "保存启动回执失败");
            respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "start result persistence failed",
                Value::Null,
            )
        }
    }
}
