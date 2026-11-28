//! 扫码报价读取当前生效的整套方案，设备规则优先于站点默认方案。

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{DefaultBodyLimit, State, rejection::BytesRejection},
    http::StatusCode,
    response::Response,
    routing::post,
};
use backend_infra::http::{RequestId, bad_request, respond};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sqlx::{MySqlPool, types::Json};

use super::{Display, Offer, Scheme};
use crate::discovery::{self, Discovery};

#[derive(Clone)]
pub(crate) struct Catalogue {
    pool: MySqlPool,
    discovery: Discovery,
}

#[derive(Deserialize)]
struct OffersRequest {
    port_id: String,
}

#[derive(Serialize)]
struct OffersReply {
    station_id: u64,
    port_id: String,
    items: Vec<Offer>,
    display: Display,
    stop_when_full: bool,
}

struct Rule {
    id: u64,
    device: String,
    scheme: Scheme,
}

#[derive(Debug, thiserror::Error)]
enum Error {
    #[error("计费规则未找到或无效")]
    Unavailable,
    #[error("当前计费规则读取失败")]
    Storage(#[from] sqlx::Error),
}

impl Catalogue {
    pub(crate) fn new(pool: MySqlPool, discovery: Discovery) -> Self {
        Self { pool, discovery }
    }

    pub(crate) fn router(&self) -> Router {
        Router::new()
            .route(
                "/api/v1/user/scan/offers",
                post(offers).layer(DefaultBodyLimit::max(8 << 10)),
            )
            .with_state(self.clone())
    }
}

async fn offers(
    State(service): State<Catalogue>,
    Extension(id): Extension<RequestId>,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let request = input
        .ok()
        .and_then(|input| serde_json::from_slice::<OffersRequest>(&input).ok())
        .filter(|request| discovery::code_valid(&request.port_id));
    let Some(request) = request else {
        return bad_request(&id, "端口编码无效", &[]);
    };
    let scan = match service.discovery.lookup(&request.port_id).await {
        Ok(scan) => scan,
        Err(discovery::Error::NotFound) => return missing_port(&id),
        Err(error) => {
            tracing::warn!(%error, "报价读取扫码端口失败");
            return failed(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "设备信息暂不可读取，请稍后重试",
            );
        }
    };
    if scan.kind != "port" || scan.port.is_none() {
        return missing_port(&id);
    }
    if scan.device_status != "enabled" {
        return failed(
            &id,
            StatusCode::CONFLICT,
            2001,
            "设备已暂停服务，请选择其他设备",
        );
    }
    let rule = match active(&service.pool, scan.station_id, &scan.device_id).await {
        Ok(rule) => rule,
        Err(error) => {
            tracing::warn!(%error, "扫码端口计费方案暂不可读");
            return pricing_unavailable(&id);
        }
    };
    if let Err(error) = check_adapter(&service.pool, scan.station_id, &scan.device_id).await {
        return failed(&id, StatusCode::CONFLICT, 2009, &error);
    }
    let Ok(items) = rule.scheme.offers(rule.id, scan.station_id, &rule.device) else {
        return pricing_unavailable(&id);
    };
    respond(
        &id,
        StatusCode::OK,
        0,
        "ok",
        OffersReply {
            station_id: scan.station_id,
            port_id: request.port_id,
            items,
            display: rule.scheme.display,
            stop_when_full: rule.scheme.stop.stop_when_full,
        },
    )
}

/// 与经营端的生效范围一致，设备覆盖取最新有效版本，缺覆盖时才取站点默认。
async fn active(pool: &MySqlPool, station: u64, device: &str) -> Result<Rule, Error> {
    if station == 0 || station > i64::MAX as u64 {
        return Err(Error::Unavailable);
    }
    let row: Option<(u64, Option<String>, Json<Value>)> = sqlx::query_as(
        "SELECT r.id, r.device_id, r.spec_json FROM pricing_rule r JOIN station s ON s.id = r.station_id \
         WHERE r.station_id = ? AND s.status = 'active' AND s.deleted_at IS NULL \
         AND r.status = 'active' AND r.deleted_at IS NULL AND (r.device_id = ? OR r.device_id IS NULL) \
         AND (r.effective_from IS NULL OR r.effective_from <= UTC_TIMESTAMP(3)) \
         AND (r.effective_to IS NULL OR r.effective_to > UTC_TIMESTAMP(3)) \
         ORDER BY r.device_id IS NULL, r.version DESC, r.id DESC LIMIT 1",
    ).bind(station).bind(device).fetch_optional(pool).await?;
    let (id, device, Json(mut spec)) = row.ok_or(Error::Unavailable)?;
    let scheme: Scheme =
        serde_json::from_value(spec["scheme"].take()).map_err(|_| Error::Unavailable)?;
    scheme.validate().map_err(|_| Error::Unavailable)?;
    Ok(Rule {
        id,
        device: device.unwrap_or_default(),
        scheme,
    })
}

/// 设备能力由保存的协议决定。DC589 支持已校验方案中的时长、电量、功率、在线卡和满充停止。
async fn check_adapter(pool: &MySqlPool, station: u64, device: &str) -> Result<(), String> {
    let protocol: Option<String> = sqlx::query_scalar(
        "SELECT protocol_adapter FROM device_meta WHERE live_device_id = ? AND station_id = ?",
    )
    .bind(device)
    .bind(station)
    .fetch_optional(pool)
    .await
    .map_err(|_| "设备协议暂不可读取".to_owned())?;
    match protocol.as_deref() {
        Some("dc589") => Ok(()),
        Some(other) => Err(format!("不支持的设备协议：{other}")),
        None => Err("record not found".into()),
    }
}

fn missing_port(id: &RequestId) -> Response {
    failed(id, StatusCode::NOT_FOUND, 1004, "端口不存在")
}

fn pricing_unavailable(id: &RequestId) -> Response {
    failed(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        "充电方案暂时无法读取",
    )
}

fn failed(id: &RequestId, status: StatusCode, code: u16, message: &str) -> Response {
    respond(id, status, code, message, Value::Null)
}
