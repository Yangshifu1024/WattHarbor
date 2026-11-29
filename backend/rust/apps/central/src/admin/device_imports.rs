//! 批量导入分为可重放的受理和开通，使用已经登记的设备编号恢复未知结果。

mod repo;

use std::{
    collections::{HashMap, HashSet, hash_map::Entry},
    net::SocketAddr,
};

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{
        ConnectInfo, Path, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::{get, post},
};
use backend_infra::{
    http::{RequestId, respond},
    mysql::begin_read_committed,
    service_client::Client,
};
use reqwest::Method;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySql, Transaction};
use uuid::Uuid;

use super::{
    Service, bad_request, client_ip, failure,
    repo::Profile,
    require_permission,
    resource::resource_input,
    vendors::{RemoteError, get_vendor},
};
use crate::{
    audit::Actor,
    charging::pricing::{Mode, ProtocolCapabilities, protocol_capabilities},
    scope::DataScope,
};

const PERMISSION: &str = "device.import";
const GATEWAY_FAILURE: &str = "网关未确认导入，请核对厂商与设备参数后重试；dc589 最多 20 路";

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Input {
    import_id: String,
    devices: Vec<Device>,
}

#[derive(Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(default, deny_unknown_fields)]
struct Device {
    protocol_adapter: String,
    device_id: String,
    vendor_id: u64,
    station_id: u64,
    port_count: u8,
    model: Option<String>,
    charge_mode: String,
    reports_energy: bool,
    reports_segmented_power: bool,
}

impl Device {
    fn validate_ports(&self) -> Result<(), Error> {
        if self.protocol_adapter == "dc589" && self.port_count > protocol_dc589::MAX_PORT_COUNT {
            return Err(Error::Input("dc589 设备最多支持 20 路端口".into()));
        }
        Ok(())
    }
}

#[derive(Serialize)]
struct Job {
    import_id: String,
    status: String,
    last_error: Option<String>,
    actor_id: u64,
    attempts: u32,
}

enum Error {
    Input(String),
    Scope,
    Conflict,
    Metering(String),
    Remote(RemoteError),
    Auth(super::Error),
    Storage(sqlx::Error),
}

impl From<sqlx::Error> for Error {
    fn from(cause: sqlx::Error) -> Self {
        Self::Storage(cause)
    }
}

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/device-imports", get(list).post(create))
        .route(
            "/api/v1/admin/device-imports/{import_id}/retry",
            post(retry),
        )
}

impl Input {
    fn validate(&self) -> Result<(), Error> {
        if !valid_id(&self.import_id) || !(1..=100).contains(&self.devices.len()) {
            return Err(Error::Input("导入编号无效或设备数不在 1–100 范围".into()));
        }
        let mut seen = HashSet::new();
        for device in &self.devices {
            if !(8..=32).contains(&device.device_id.len())
                || !device
                    .device_id
                    .bytes()
                    .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'_' | b'-'))
                || device.port_count == 0
                || device.vendor_id == 0
                || device.station_id == 0
                || !seen.insert(device.device_id.to_ascii_lowercase())
                || device
                    .model
                    .as_ref()
                    .is_some_and(|model| model.chars().count() > 128)
            {
                return Err(Error::Input("设备编号、端口数、厂商或站点无效/重复".into()));
            }
            if !device.charge_mode.is_empty() && !Mode::known(device.charge_mode.trim()) {
                return Err(Error::Input(format!(
                    "设备 {} 的计费方式无效",
                    device.device_id
                )));
            }
        }
        Ok(())
    }
}

fn valid_id(id: &str) -> bool {
    matches!(id.len(), 32 | 36) && Uuid::parse_str(id).is_ok()
}

fn check_scope(scope: &DataScope, devices: &[Device]) -> Result<(), Error> {
    if devices
        .iter()
        .all(|d| scope.allows_device(Some(d.station_id), Some(d.vendor_id)))
    {
        Ok(())
    } else {
        Err(Error::Scope)
    }
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, PERMISSION).await {
        return failure(&id, cause);
    }
    match repo::list(&service.db).await {
        Ok(rows) => respond(&id, StatusCode::OK, 0, "ok", rows),
        Err(cause) => error_response(&id, cause.into()),
    }
}

async fn create(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let profile = match require_permission(&service, &headers, PERMISSION).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let input: Input = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let result = async {
        let mut input = input;
        input.validate()?;
        let scope = DataScope::read(&service.db, profile.id).await?;
        check_scope(&scope, &input.devices)?;
        fill_protocols(service.gateway.as_ref(), &id, &mut input.devices).await?;
        let mut tx = begin_read_committed(&service.db).await?;
        let created = repo::claim(&mut tx, profile.id, &input).await?;
        let current = current_profile(&mut tx, &profile).await?;
        check_scope(&DataScope::lock(&mut tx, current.id).await?, &input.devices)?;
        repo::accept(&mut tx, &actor(&current, &ip), &input, created).await?;
        tx.commit().await?;
        execute(&service, &profile, &ip, &input.import_id).await
    }
    .await;
    result_response(&id, result)
}

async fn retry(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let profile = match require_permission(&service, &headers, PERMISSION).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Ok(Path(import_id)) = path else {
        return bad_request(&id, "导入编号无效");
    };
    if !valid_id(&import_id) {
        return bad_request(&id, "导入编号无效");
    }
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    result_response(&id, execute(&service, &profile, &ip, &import_id).await)
}

async fn fill_protocols(
    gateway: Option<&Client>,
    id: &RequestId,
    devices: &mut [Device],
) -> Result<(), Error> {
    let gateway = gateway.ok_or(Error::Remote(RemoteError::Unavailable))?;
    let mut vendors = HashMap::<u64, (String, ProtocolCapabilities)>::new();
    for device in devices {
        let (adapter, caps) = match vendors.entry(device.vendor_id) {
            Entry::Occupied(entry) => entry.into_mut(),
            Entry::Vacant(entry) => {
                let vendor = get_vendor(gateway, id, device.vendor_id)
                    .await
                    .map_err(Error::Remote)?;
                if vendor.status != "enabled" || vendor.protocol != "tcp" {
                    return Err(Error::Input("请选择已启用且支持的通信协议厂商".into()));
                }
                let caps = protocol_capabilities(&vendor.adapter_class).map_err(Error::Input)?;
                entry.insert((vendor.adapter_class, caps))
            }
        };
        device.protocol_adapter.clone_from(adapter);
        device.validate_ports()?;
        device.reports_energy = caps.reports_energy;
        device.reports_segmented_power = caps.reports_segmented_power;
    }
    Ok(())
}

async fn current_profile(
    tx: &mut Transaction<'_, MySql>,
    original: &Profile,
) -> Result<Profile, Error> {
    let actor = super::repo::profile_in(&mut *tx, original.id)
        .await
        .map_err(Error::Auth)?;
    if actor.auth_version != original.auth_version {
        return Err(Error::Auth(super::Error::Credentials));
    }
    if !actor.permits(PERMISSION) {
        return Err(Error::Auth(super::Error::Permission));
    }
    Ok(actor)
}

fn actor<'a>(profile: &'a Profile, ip: &'a str) -> Actor<'a> {
    Actor {
        id: profile.id,
        username: &profile.username,
        client_ip: ip,
    }
}

async fn execute(
    service: &Service,
    original: &Profile,
    ip: &str,
    import_id: &str,
) -> Result<Job, Error> {
    let mut tx = begin_read_committed(&service.db).await?;
    let (mut job, devices) = repo::lock(&mut tx, import_id).await?;
    let current = current_profile(&mut tx, original).await?;
    let scope = DataScope::lock(&mut tx, current.id).await?;
    check_scope(&scope, &devices)?;
    if job.status == "completed" {
        return Ok(job);
    }
    let mut ordered: Vec<_> = devices.iter().collect();
    ordered.sort_by_cached_key(|device| device.device_id.to_ascii_lowercase());
    // 按设备编号锁定首次配置，避免不同任务重复创建中央资料。
    for device in &ordered {
        repo::identity(&mut tx, device).await?;
    }
    if provision(service.gateway.as_ref(), &ordered).await.is_ok() {
        repo::complete(&mut tx, &actor(&current, ip), &job, &ordered).await?;
        job.status = "completed".into();
        job.last_error = None;
    } else {
        repo::failed(&mut tx, &job.import_id).await?;
        job.status = "failed".into();
        job.last_error = Some(GATEWAY_FAILURE.into());
    }
    tx.commit().await?;
    Ok(job)
}

#[derive(Deserialize)]
struct ProvisionReply {
    provisioned: usize,
}

async fn provision(gateway: Option<&Client>, devices: &[&Device]) -> anyhow::Result<()> {
    let gateway = gateway.ok_or_else(|| anyhow::anyhow!("Gateway 未配置"))?;
    let batch: Vec<_> = devices.iter().map(|device| json!({
        "device_id":device.device_id, "station_id":device.station_id, "vendor_id":device.vendor_id,
        "port_count":device.port_count, "model":device.model,
    })).collect();
    let request = gateway
        .request(
            Method::POST,
            &["api", "v1", "internal", "devices", "provision"],
        )
        .json(&json!({"devices": batch}));
    let response = Client::send(request).await?;
    let result: ProvisionReply = Client::bounded_json(response, StatusCode::OK, 64 << 10).await?;
    anyhow::ensure!(
        result.provisioned == devices.len(),
        "Gateway 未确认完整批次"
    );
    Ok(())
}

fn result_response(id: &RequestId, result: Result<Job, Error>) -> Response {
    match result {
        Ok(job) if job.status == "failed" => respond(
            id,
            StatusCode::SERVICE_UNAVAILABLE,
            5003,
            GATEWAY_FAILURE,
            job,
        ),
        Ok(job) => respond(id, StatusCode::OK, 0, "ok", job),
        Err(cause) => error_response(id, cause),
    }
}

fn error_response(id: &RequestId, cause: Error) -> Response {
    let (status, code, message) = match cause {
        Error::Input(message) => return bad_request(id, &message),
        Error::Auth(cause) => return failure(id, cause),
        Error::Remote(cause) => return cause.response(id),
        Error::Scope => (
            StatusCode::FORBIDDEN,
            1003,
            "导入设备的站点或厂商不在您的数据范围内",
        ),
        Error::Conflict => (
            StatusCode::CONFLICT,
            2009,
            "当前记录状态不允许此操作，请刷新后重试",
        ),
        Error::Metering(message) => {
            return respond(id, StatusCode::CONFLICT, 1009, &message, Value::Null);
        }
        Error::Storage(sqlx::Error::RowNotFound) => {
            (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除")
        }
        Error::Storage(cause) => {
            tracing::warn!(%cause, "设备导入未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    #[ignore = "需要隔离 Central MySQL"]
    async fn legacy_identity_accepts_only_a_valid_port_count_correction() -> anyhow::Result<()> {
        let db = crate::test_db::single_connection().await?;
        sqlx::query(
            "CREATE TEMPORARY TABLE device_import_identity (device_id VARCHAR(64) PRIMARY KEY, request_json JSON NOT NULL)",
        )
        .execute(&db)
        .await?;
        let mut tx = db.begin().await?;
        let mut device = Device {
            device_id: "fixture01".into(),
            vendor_id: 1,
            station_id: 1,
            protocol_adapter: "dc589".into(),
            port_count: 21,
            ..Default::default()
        };
        assert!(matches!(
            repo::identity(&mut tx, &device).await,
            Err(Error::Input(_))
        ));
        sqlx::query("INSERT INTO device_import_identity VALUES (?,?)")
            .bind(&device.device_id)
            .bind(sqlx::types::Json(&device))
            .execute(&mut *tx)
            .await?;
        device.port_count = 20;
        device.station_id = 2;
        assert!(matches!(
            repo::identity(&mut tx, &device).await,
            Err(Error::Conflict)
        ));
        device.station_id = 1;
        assert!(repo::identity(&mut tx, &device).await.is_ok());
        device.port_count = 19;
        assert!(matches!(
            repo::identity(&mut tx, &device).await,
            Err(Error::Conflict)
        ));
        tx.rollback().await?;
        Ok(())
    }

    #[test]
    fn import_ids_and_resolved_port_limits() {
        let id = Uuid::new_v4();
        assert!(valid_id(&id.simple().to_string()));
        assert!(valid_id(&id.hyphenated().to_string()));
        assert!(!valid_id("invalid"));
        let mut device = Device {
            protocol_adapter: "dc589".into(),
            port_count: 20,
            ..Default::default()
        };
        assert!(device.validate_ports().is_ok());
        device.port_count = 21;
        assert!(matches!(device.validate_ports(), Err(Error::Input(_))));
    }
}
