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
use serde_json::{Value, json};
use sqlx::{Executor, MySql, MySqlPool, types::Json};
use time::OffsetDateTime;

use super::{
    Display, Mode, Offer, Package, Scheme, TimeCharge, default_value, go_json,
    protocol_capabilities,
};
use crate::discovery::{self, Discovery, Port};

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

pub(crate) struct ActiveRule {
    pub id: u64,
    pub device: String,
    version: u32,
    channel: String,
    pub scheme: Scheme,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default)]
pub(crate) struct Estimate {
    estimated_kwh: String,
    pub estimated_minutes: u16,
    mode: Mode,
    pub electric_cents: i64,
    pub service_cents: i64,
    pub total_cents: i64,
    prepaid_cents: i64,
    pub charge_mode: u8,
    pub charge_quantity: u16,
}

#[derive(Serialize)]
struct FrozenRule<'a> {
    rule_id: u64,
    station_id: u64,
    #[serde(skip_serializing_if = "str::is_empty")]
    device_id: &'a str,
    version: u32,
    spec: FrozenSpec<'a>,
    #[serde(skip_serializing_if = "str::is_empty")]
    channel: &'a str,
}

#[derive(Serialize)]
struct FrozenSpec<'a> {
    scheme: &'a Scheme,
    mode: Mode,
    #[serde(skip_serializing_if = "Option::is_none")]
    electric: Option<Electric<'a>>,
    #[serde(skip_serializing_if = "default_value")]
    free_minutes: i32,
    #[serde(skip_serializing_if = "default_value")]
    min_electric_cents: i64,
    time_charge: TimeCharge,
    card_max_minutes: u16,
    display: &'a Display,
}

#[derive(Serialize)]
struct Electric<'a> {
    basis: &'static str,
    periods: &'a [super::tariff::Period],
}

pub(crate) struct CheckoutQuote {
    pub port: Port,
    pub station: u64,
    pub rule_id: u64,
    pub version: u32,
    pub estimate: Estimate,
    pub snapshot: Value,
}

pub(crate) struct CardQuote {
    pub rule_id: u64,
    pub version: u32,
    pub package: Package,
    pub max_minutes: u16,
    pub snapshot: Value,
}

#[derive(Debug, thiserror::Error)]
pub(crate) enum CheckoutError {
    #[error("端口不存在")]
    NotFound,
    #[error("扫码服务不可用")]
    Gateway(#[source] discovery::Error),
    #[error("设备已暂停服务，请选择其他设备")]
    Paused,
    #[error("端口不可用")]
    Port,
    #[error("当前无有效计价方案")]
    Pricing,
    #[error("读取计价方案失败")]
    Storage(#[source] sqlx::Error),
    #[error("充电方案已下架")]
    Offer,
    #[error("{0}")]
    Protocol(String),
    #[error("计价快照无效")]
    Estimate,
}

#[derive(Debug, thiserror::Error)]
pub(crate) enum ActiveRuleError {
    #[error("计费规则未找到")]
    Missing,
    #[error("计费规则无效")]
    Invalid,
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

    pub(crate) async fn checkout(
        &self,
        code: &str,
        id: u64,
        at: OffsetDateTime,
    ) -> Result<CheckoutQuote, CheckoutError> {
        let scan = self.discovery.lookup(code).await.map_err(|e| match e {
            discovery::Error::NotFound => CheckoutError::NotFound,
            other => CheckoutError::Gateway(other),
        })?;
        if scan.device_status != "enabled" {
            return Err(CheckoutError::Paused);
        }
        let port = scan
            .port
            .filter(|p| {
                scan.kind == "port"
                    && p.available
                    && scan.station_id != 0
                    && !p.port_id.is_empty()
                    && p.device_id == scan.device_id
                    && p.port_no > 0
            })
            .ok_or(CheckoutError::Port)?;
        let rule = active_rule(&self.pool, scan.station_id, &scan.device_id)
            .await
            .map_err(|error| match error {
                ActiveRuleError::Missing | ActiveRuleError::Invalid => CheckoutError::Pricing,
                ActiveRuleError::Storage(error) => CheckoutError::Storage(error),
            })?;
        let offer = rule
            .scheme
            .offers(rule.id, scan.station_id, &rule.device)
            .map_err(|_| CheckoutError::Estimate)?
            .into_iter()
            .find(|offer| offer.id == id)
            .ok_or(CheckoutError::Offer)?;
        check_adapter(&self.pool, scan.station_id, &scan.device_id)
            .await
            .map_err(CheckoutError::Protocol)?;
        let (frozen, estimate) = rule.freeze(&offer)?;
        let computed_at = at
            .format(&time::format_description::well_known::Rfc3339)
            .map_err(|_| CheckoutError::Estimate)?;
        let snapshot = json!({
            "rule": frozen, "estimate": estimate, "offer": offer, "computed_at": computed_at,
        });
        Ok(CheckoutQuote {
            port,
            station: scan.station_id,
            rule_id: rule.id,
            version: rule.version,
            estimate,
            snapshot,
        })
    }

    pub(crate) async fn adapter(&self, station: u64, device: &str) -> Result<String, sqlx::Error> {
        adapter(&self.pool, station, device).await
    }

    pub(crate) async fn card(
        &self,
        station: u64,
        device: &str,
    ) -> Result<CardQuote, CheckoutError> {
        let mut rule =
            active_rule(&self.pool, station, device)
                .await
                .map_err(|error| match error {
                    ActiveRuleError::Missing | ActiveRuleError::Invalid => CheckoutError::Pricing,
                    ActiveRuleError::Storage(error) => CheckoutError::Storage(error),
                })?;
        let package_id = rule.scheme.card.package_id;
        let mut offer = rule
            .scheme
            .offers(rule.id, station, &rule.device)
            .map_err(|_| CheckoutError::Estimate)?
            .into_iter()
            .find(|offer| offer.package_id == package_id && offer.mode == "duration")
            .ok_or(CheckoutError::Offer)?;
        offer.server_duration = true;
        let max_minutes = rule.scheme.card.max_minutes;
        let (frozen, mut estimate) = rule.freeze(&offer)?;
        estimate.charge_mode = 4;
        estimate.charge_quantity = max_minutes;
        let snapshot = json!({"rule": frozen, "offer": offer, "estimate": estimate});
        let index = rule
            .scheme
            .packages
            .iter()
            .position(|package| package.id == package_id)
            .ok_or(CheckoutError::Offer)?;
        Ok(CardQuote {
            rule_id: rule.id,
            version: rule.version,
            package: rule.scheme.packages.remove(index),
            max_minutes,
            snapshot,
        })
    }
}

impl<'a> FrozenSpec<'a> {
    fn for_package(scheme: &'a Scheme, mode: &str) -> Result<Self, CheckoutError> {
        let mut spec = Self {
            mode: Mode::Invalid,
            scheme,
            display: &scheme.display,
            card_max_minutes: scheme.card.max_minutes,
            time_charge: scheme.stop.clone(),
            electric: None,
            free_minutes: 0,
            min_electric_cents: 0,
        };
        match mode {
            "duration" => spec.mode = Mode::DeviceDuration,
            "energy" => spec.mode = Mode::DeviceEnergy,
            "amount" => {
                let amount = scheme.amount.as_ref().ok_or(CheckoutError::Estimate)?;
                let basis = amount
                    .algorithm
                    .server_basis()
                    .ok_or(CheckoutError::Estimate)?;
                spec.mode = amount.algorithm;
                spec.electric = Some(Electric {
                    basis,
                    periods: &amount.periods,
                });
                spec.free_minutes = scheme.policy.free_minutes;
                spec.min_electric_cents = scheme.policy.min_electric_cents;
                spec.time_charge = TimeCharge {
                    stop_when_full: scheme.stop.stop_when_full,
                    max_minutes: scheme.policy.max_minutes,
                    ..TimeCharge::default()
                };
            }
            _ => return Err(CheckoutError::Estimate),
        };
        Ok(spec)
    }
}

/// 模板和发布规则保存完整方案及首个套餐的计价视图。
pub(crate) fn first_package_spec(scheme: &Scheme) -> Result<String, CheckoutError> {
    let first = scheme.packages.first().ok_or(CheckoutError::Estimate)?;
    let spec = FrozenSpec::for_package(scheme, &first.mode)?;
    go_json(&spec).map_err(|_| CheckoutError::Estimate)
}

impl ActiveRule {
    fn freeze(&self, offer: &Offer) -> Result<(FrozenRule<'_>, Estimate), CheckoutError> {
        if !offer.valid() {
            return Err(CheckoutError::Estimate);
        }
        let spec = FrozenSpec::for_package(&self.scheme, &offer.mode)?;
        let (minutes, mode, quantity) = match offer.mode.as_str() {
            "duration" => (offer.duration_minutes, 0, offer.duration_minutes),
            "energy" => (0, 1, offer.energy_wh as u16),
            "amount" => (
                self.scheme.policy.max_minutes,
                4,
                self.scheme.policy.max_minutes,
            ),
            _ => return Err(CheckoutError::Estimate),
        };
        let estimate = Estimate {
            mode: spec.mode,
            estimated_kwh: "0.000".into(),
            estimated_minutes: minutes,
            electric_cents: 0,
            service_cents: 0,
            total_cents: offer.price_cents,
            prepaid_cents: offer.price_cents,
            charge_mode: mode,
            charge_quantity: quantity,
        };
        Ok((
            FrozenRule {
                rule_id: self.id,
                station_id: offer.station_id,
                device_id: &self.device,
                version: self.version,
                spec,
                channel: &self.channel,
            },
            estimate,
        ))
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
    let rule = match active_rule(&service.pool, scan.station_id, &scan.device_id).await {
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
pub(crate) async fn active_rule<'a>(
    db: impl Executor<'a, Database = MySql>,
    station: u64,
    device: &str,
) -> Result<ActiveRule, ActiveRuleError> {
    if station == 0 || station > i64::MAX as u64 {
        return Err(ActiveRuleError::Missing);
    }
    let row = sqlx::query_as::<_, (u64, Option<String>, u32, String, Json<Value>)>(
        "SELECT r.id, r.device_id, r.version, CAST(r.channel AS CHAR), r.spec_json FROM pricing_rule r JOIN station s ON s.id = r.station_id \
         WHERE r.station_id = ? AND s.status = 'active' AND s.deleted_at IS NULL \
         AND r.status = 'active' AND r.deleted_at IS NULL AND (r.device_id = NULLIF(?, '') OR r.device_id IS NULL) \
         AND (r.effective_from IS NULL OR r.effective_from <= UTC_TIMESTAMP(3)) \
         AND (r.effective_to IS NULL OR r.effective_to > UTC_TIMESTAMP(3)) \
         ORDER BY r.device_id IS NULL, r.version DESC, r.id DESC LIMIT 1",
    ).bind(station).bind(device).fetch_optional(db).await?;
    let (id, device, version, channel, Json(mut spec)) = row.ok_or(ActiveRuleError::Missing)?;
    let mut scheme: Scheme =
        serde_json::from_value(spec["scheme"].take()).map_err(|_| ActiveRuleError::Invalid)?;
    scheme.validate().map_err(|_| ActiveRuleError::Invalid)?;
    scheme.normalize();
    Ok(ActiveRule {
        id,
        device: device.unwrap_or_default(),
        version,
        channel,
        scheme,
    })
}

/// 设备能力由保存的协议决定。DC589 支持已校验方案中的时长、电量、功率、在线卡和满充停止。
async fn check_adapter(pool: &MySqlPool, station: u64, device: &str) -> Result<(), String> {
    let protocol = adapter(pool, station, device)
        .await
        .map_err(|error| match error {
            sqlx::Error::RowNotFound => "record not found".to_owned(),
            _ => "设备协议暂不可读取".to_owned(),
        })?;
    protocol_capabilities(&protocol).map(|_| ())
}

async fn adapter(pool: &MySqlPool, station: u64, device: &str) -> Result<String, sqlx::Error> {
    sqlx::query_scalar(
        "SELECT protocol_adapter FROM device_meta WHERE live_device_id = ? AND station_id = ?",
    )
    .bind(device)
    .bind(station)
    .fetch_one(pool)
    .await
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
