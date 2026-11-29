//! 预览请求沿用模板字段，只通过领域计价计算响应。

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{State, rejection::BytesRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::post,
};
use backend_infra::http::{RequestId, respond};
use serde::{Deserialize, Deserializer};
use serde_json::Value;
use time::OffsetDateTime;

use super::{SchemeInput, defaults, elements, fields};
use crate::{
    admin::{Service, bad_request, failure, require_permission, resource::resource_input},
    charging::{
        MeterSegment, go_zero_time,
        pricing::{Meter, preview},
    },
};

pub(super) fn routes() -> Router<Service> {
    Router::new().route(
        "/api/v1/admin/settings/charging-schemes/preview",
        post(calculate),
    )
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Input {
    scheme: SchemeInput,
    package_id: u64,
    meter: PreviewMeter,
    scenario: String,
    wallet_cents: i64,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Reading {
    review_required: bool,
    #[serde(with = "time::serde::rfc3339::option")]
    started_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339::option")]
    ended_at: Option<OffsetDateTime>,
    charged_wh: u32,
    charged_seconds: u32,
    segments: Vec<MeterSegment>,
}

#[derive(Default)]
struct PreviewMeter(Reading);

impl<'de> Deserialize<'de> for PreviewMeter {
    fn deserialize<D: Deserializer<'de>>(decoder: D) -> Result<Self, D::Error> {
        let mut wire = Value::deserialize(decoder)?;
        if wire.is_null() {
            return Ok(Self::default());
        }
        if !fields(
            &wire,
            &[
                "review_required",
                "started_at",
                "ended_at",
                "charged_wh",
                "charged_seconds",
                "segments",
            ],
        ) || !elements(&wire["segments"], |segment| {
            fields(
                segment,
                &["started_at", "ended_at", "energy_wh", "peak_w", "power_w"],
            )
        }) {
            return Err(serde::de::Error::custom("预览计量包含未知字段"));
        }
        let object = wire
            .as_object_mut()
            .ok_or_else(|| serde::de::Error::custom("计量须为对象"))?;
        defaults(object);
        serde_json::from_value(wire)
            .map(Self)
            .map_err(serde::de::Error::custom)
    }
}

impl From<PreviewMeter> for Meter {
    fn from(PreviewMeter(reading): PreviewMeter) -> Self {
        Self {
            review_required: reading.review_required,
            started_at: reading.started_at.unwrap_or_else(go_zero_time),
            ended_at: reading.ended_at.unwrap_or_else(go_zero_time),
            charged_wh: reading.charged_wh,
            charged_seconds: reading.charged_seconds,
            segments: reading.segments,
        }
    }
}

async fn calculate(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "pricing.read").await {
        return failure(&id, cause);
    }
    let mut input: Input = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    match preview(
        &mut input.scheme.0,
        input.package_id,
        input.meter.into(),
        &input.scenario,
        input.wallet_cents,
    ) {
        Ok(result) => respond(&id, StatusCode::OK, 0, "ok", result),
        Err(message) => bad_request(&id, message),
    }
}
