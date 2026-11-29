//! 接收设备的结束计量并安排计费。

pub(super) mod delivery;
mod repo;
pub(super) mod segments;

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
use serde::{Deserialize, Deserializer, Serialize};
use serde_json::{Value, json};
use sqlx::MySqlPool;
use time::OffsetDateTime;

use super::go_zero_time;
use crate::database_time::utc_millis;

#[derive(Deserialize, Serialize)]
struct EndResult {
    order_no: String,
    #[serde(default)]
    charge_order_id: u64,
    #[serde(default)]
    start_command_id: String,
    #[serde(default)]
    stop_command_id: String,
    #[serde(default)]
    device_id: String,
    #[serde(default)]
    port_no: u8,
    #[serde(default)]
    port_id: u64,
    #[serde(default)]
    meter: EndMeter,
}

/// 以原 JSON 格式持久化设备计量。计费执行时负责核对分段是否足够。
#[derive(Deserialize, Serialize, PartialEq, Eq)]
pub(super) struct EndMeter {
    #[serde(
        default,
        deserialize_with = "optional_segments",
        skip_serializing_if = "Vec::is_empty"
    )]
    pub segments: Vec<MeterSegment>,
    #[serde(default)]
    pub charged_wh: u32,
    #[serde(default)]
    pub charged_seconds: u32,
    #[serde(
        default = "go_zero_time",
        deserialize_with = "meter_time",
        serialize_with = "time::serde::rfc3339::serialize"
    )]
    pub ended_at: OffsetDateTime,
    #[serde(default)]
    stop_reason: u8,
}

#[derive(Clone, Deserialize, Serialize, PartialEq, Eq)]
pub(crate) struct MeterSegment {
    #[serde(
        default = "go_zero_time",
        deserialize_with = "meter_time",
        serialize_with = "time::serde::rfc3339::serialize"
    )]
    pub started_at: OffsetDateTime,
    #[serde(
        default = "go_zero_time",
        deserialize_with = "meter_time",
        serialize_with = "time::serde::rfc3339::serialize"
    )]
    pub ended_at: OffsetDateTime,
    #[serde(default)]
    pub energy_wh: u32,
    #[serde(default, skip_serializing_if = "zero")]
    pub peak_w: u32,
    /// 空值表示没有读数，明确的 0 仍须保留。
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub power_w: Option<u32>,
}

fn zero(value: &u32) -> bool {
    *value == 0
}

pub(super) fn optional_segments<'de, D: Deserializer<'de>>(
    decoder: D,
) -> Result<Vec<MeterSegment>, D::Error> {
    Ok(Option::<Vec<MeterSegment>>::deserialize(decoder)?.unwrap_or_default())
}

fn meter_time<'de, D: Deserializer<'de>>(decoder: D) -> Result<OffsetDateTime, D::Error> {
    Ok(time::serde::rfc3339::option::deserialize(decoder)?.unwrap_or_else(go_zero_time))
}

impl Default for EndMeter {
    fn default() -> Self {
        Self {
            segments: Vec::new(),
            charged_wh: 0,
            charged_seconds: 0,
            ended_at: go_zero_time(),
            stop_reason: 0,
        }
    }
}

impl EndResult {
    fn normalize_meter(&mut self) -> Result<(), repo::Error> {
        if self.order_no.is_empty()
            || self.device_id.is_empty()
            || self.start_command_id.is_empty()
            || self.stop_command_id.is_empty()
            || self.charge_order_id == 0
            || self.port_no == 0
            || self.port_id == 0
            || self.port_id > i64::MAX as u64
            || self.meter.charged_seconds > i32::MAX as u32
            || self.meter.ended_at == go_zero_time()
        {
            return Err(repo::Error::Conflict);
        }
        self.meter.ended_at = utc_millis(self.meter.ended_at);
        Ok(())
    }
}

pub(super) async fn receive(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    path: Result<Path<String>, PathRejection>,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let path = path.ok().map(|Path(path)| path).unwrap_or_default();
    let Some(mut result) = input
        .ok()
        .and_then(|input| serde_json::from_slice::<EndResult>(&input).ok())
        .filter(|result| result.order_no == path)
    else {
        return respond(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "invalid end result",
            Value::Null,
        );
    };
    let stored = match result.normalize_meter() {
        Ok(()) => repo::apply(&pool, &result).await,
        Err(error) => Err(error),
    };
    match stored {
        Ok(replayed) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"accepted":true,"replayed":replayed}),
        ),
        Err(repo::Error::Conflict) => respond(
            &id,
            StatusCode::CONFLICT,
            2000,
            "end result conflicts with order",
            Value::Null,
        ),
        Err(error) => {
            tracing::warn!(%error, "保存结束回执失败");
            respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "end result persistence failed",
                Value::Null,
            )
        }
    }
}
