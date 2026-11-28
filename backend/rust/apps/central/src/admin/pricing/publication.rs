//! 站点计费发布按站点锁串行，历史价格和全局请求收据随规则保存。

use std::net::SocketAddr;

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{
        ConnectInfo, Path, RawQuery, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::{get, post},
};
use backend_infra::{
    http::{RequestId, respond},
    mysql::begin_read_committed,
};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use sqlx::{Executor, MySql, Transaction};
use uuid::Uuid;

use super::{Error, SchemeInput, error_response, templates};
use crate::{
    admin::{
        Service, bad_request, client_ip, failure,
        repo::lock_management_profile,
        require_permission,
        resource::{path_id, resource_input},
    },
    audit::{self, Actor, Change},
    charging::pricing::{
        ActiveRuleError, active_rule, first_package_spec, go_json, protocol_capabilities,
    },
    paging,
    scope::DataScope,
};

const CAPABILITIES: &str = "/api/v1/admin/settings/device-capabilities";
const APPLY: &str = "/api/v1/admin/settings/charging-schemes/apply";
const EFFECTIVE: &str = "/api/v1/admin/stations/{id}/charging-scheme";
const INHERIT: &str = "/api/v1/admin/stations/{id}/charging-scheme/inherit";
const ACTIVE: &str = "status='active' AND deleted_at IS NULL
    AND (effective_from IS NULL OR effective_from<=UTC_TIMESTAMP(3))
    AND (effective_to IS NULL OR effective_to>UTC_TIMESTAMP(3))";

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route(CAPABILITIES, get(capabilities))
        .route(APPLY, post(publish))
        .route(EFFECTIVE, get(effective))
        .route(INHERIT, post(inherit))
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Publication {
    request_id: String,
    station_id: u64,
    device_id: String,
    template_id: u64,
    template_version: u32,
    expected_version: u32,
    #[serde(skip_serializing_if = "Option::is_none")]
    scheme: Option<SchemeInput>,
}

#[derive(Serialize)]
struct PublicationReply {
    id: u64,
    version: u32,
    replayed: bool,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Inheritance {
    device_id: String,
    expected_version: u32,
}

fn valid_device(device: &str) -> bool {
    (8..=32).contains(&device.len())
        && device
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'_'))
}

fn valid_publication(input: &Publication) -> bool {
    matches!(input.request_id.len(), 32 | 36)
        && Uuid::parse_str(&input.request_id).is_ok()
        && input.station_id > 0
        && (input.device_id.is_empty() || valid_device(&input.device_id))
        && ((input.template_id == 0) != input.scheme.is_none())
}

/// Go 哈希直接使用结构体定序后的 JSON，并转义 HTML 字符及 U+2028/2029。
fn fingerprint(input: &Publication) -> Result<String, Error> {
    let canonical = go_json(input).map_err(|_| Error::Unavailable)?;
    Ok(hex::encode(Sha256::digest(canonical.as_bytes())))
}

async fn publish(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    const PERMISSION: &str = "pricing.rule.create";
    let profile = match require_permission(&service, &headers, PERMISSION).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let input: Publication = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    if !valid_publication(&input) {
        return bad_request(&id, "请选择模板或完整方案，并提供请求编号与站点");
    }
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let result = async {
        let mut tx = begin_read_committed(&service.db).await?;
        let current = lock_management_profile(&mut tx, &profile, PERMISSION).await?;
        let station = input.station_id;
        let scope = DataScope::read(&mut *tx, current.id).await?;
        require_target(&mut *tx, &scope, station, &input.device_id).await?;
        lock_station(&mut tx, station).await?;
        let scope = DataScope::lock(&mut tx, current.id).await?;
        require_target(&mut *tx, &scope, station, &input.device_id).await?;
        let actor = Actor {
            id: current.id,
            username: &current.username,
            client_ip: &ip,
        };
        let out = save(&mut tx, &actor, &id, input).await?;
        tx.commit().await?;
        Ok(out)
    }
    .await;
    reply(&id, result)
}

async fn save(
    tx: &mut Transaction<'_, MySql>,
    actor: &Actor<'_>,
    id: &RequestId,
    input: Publication,
) -> Result<PublicationReply, Error> {
    let hash = fingerprint(&input)?;
    let prior: Option<(u64, String, u64, u32)> = sqlx::query_as(
        "SELECT actor_id,payload_hash,rule_id,version FROM pricing_publication WHERE request_id=?",
    )
    .bind(&input.request_id)
    .fetch_optional(&mut **tx)
    .await?;
    if let Some((owner, recorded, rule_id, version)) = prior {
        if owner != actor.id || recorded != hash {
            return Err(Error::Conflict);
        }
        return Ok(PublicationReply {
            id: rule_id,
            version,
            replayed: true,
        });
    }
    let mut scheme = if let Some(scheme) = input.scheme {
        scheme.0
    } else {
        let (version, scheme) = templates::active(tx, input.template_id).await?;
        if version != input.template_version {
            return Err(Error::Conflict);
        }
        scheme.ok_or(Error::Unavailable)?
    };
    scheme.normalize();
    scheme
        .validate_input()
        .map_err(|reason| Error::Rejected(reason.into()))?;
    let station = input.station_id;
    let device = &input.device_id;
    check_adapters(tx, station, device).await?;
    let version = version(&mut **tx, station, device).await?;
    if version != input.expected_version {
        return Err(Error::Conflict);
    }
    let version = version.checked_add(1).ok_or(Error::Conflict)?;
    let snapshot = first_package_spec(&scheme).map_err(|_| Error::Unavailable)?;
    disable(tx, station, device).await?;
    let rule_id = sqlx::query(
        "INSERT INTO pricing_rule(name,station_id,device_id,template_id,spec_json,channel,version,status)
         VALUES (?,?,NULLIF(?,''),NULLIF(?,0),?,'default',?,'active')",
    )
    .bind(&scheme.name).bind(station).bind(device).bind(input.template_id)
    .bind(&snapshot).bind(version).execute(&mut **tx).await?.last_insert_id();
    let saved = sqlx::query(
        "INSERT INTO pricing_publication(request_id,actor_id,payload_hash,rule_id,version)
         VALUES (?,?,?,?,?)",
    )
    .bind(&input.request_id)
    .bind(actor.id)
    .bind(hash)
    .bind(rule_id)
    .bind(version)
    .execute(&mut **tx)
    .await;
    if let Err(sqlx::Error::Database(cause)) = &saved
        && cause.is_unique_violation()
    {
        return Err(Error::Conflict);
    }
    saved?;
    audit::append(tx, actor, Change {
        module: "pricing_rule", action: "charging_scheme.apply", target_id: rule_id,
        request_id: id.as_str(), before: Value::Null, after: json!({
            "name":scheme.name,"station_id":station,"device_id":device,"template_id":input.template_id,
            "spec_json":snapshot,"channel":"default","version":version,"status":"active",
        }),
    }).await?;
    Ok(PublicationReply {
        id: rule_id,
        version,
        replayed: false,
    })
}

async fn inherit(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    const PERMISSION: &str = "pricing.rule.update";
    let profile = match require_permission(&service, &headers, PERMISSION).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(station) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let input: Inheritance = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    if !valid_device(&input.device_id) {
        return bad_request(&id, "请选择设备");
    }
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let result = async {
        let mut tx = begin_read_committed(&service.db).await?;
        let current = lock_management_profile(&mut tx, &profile, PERMISSION).await?;
        let scope = DataScope::read(&mut *tx, current.id).await?;
        require_target(&mut *tx, &scope, station, &input.device_id).await?;
        lock_station(&mut tx, station).await?;
        let scope = DataScope::lock(&mut tx, current.id).await?;
        require_target(&mut *tx, &scope, station, &input.device_id).await?;
        let rule = active_rule(&mut *tx, station, "")
            .await
            .map_err(rule_failure)?;
        let device = &input.device_id;
        debug_assert!(rule.device.is_empty());
        check_adapters(&mut tx, station, device).await?;
        if version(&mut *tx, station, device).await? != input.expected_version {
            return Err(Error::Conflict);
        }
        disable(&mut tx, station, device).await?;
        audit::append(
            &mut tx,
            &Actor {
                id: current.id,
                username: &current.username,
                client_ip: &ip,
            },
            Change {
                module: "station",
                action: "charging_scheme.inherit",
                target_id: station,
                request_id: id.as_str(),
                before: Value::Null,
                after: json!(input),
            },
        )
        .await?;
        tx.commit().await?;
        Ok(json!({"inherited":true}))
    }
    .await;
    reply(&id, result)
}

async fn effective(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    RawQuery(raw): RawQuery,
) -> Response {
    let profile = match require_permission(&service, &headers, "pricing.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(station) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let device = paging::query(raw.as_deref().unwrap_or_default(), "device_id").unwrap_or_default();
    let result = async {
        let scope = DataScope::read(&service.db, profile.id).await?;
        let record = require_target(&service.db, &scope, station, &device).await?;
        if !device.is_empty() && record.is_none() {
            return Err(sqlx::Error::RowNotFound.into());
        }
        let version = version(&service.db, station, &device).await?;
        match active_rule(&service.db, station, &device).await {
            Ok(rule) => Ok(json!({
                "scheme":rule.scheme,"version":version,"rule_id":rule.id,
                "inherited":!device.is_empty() && rule.device.is_empty(),
                "permissions":profile.permissions,
            })),
            Err(ActiveRuleError::Missing) => {
                Ok(json!({"scheme":null,"version":version,"inherited":false}))
            }
            Err(cause) => Err(rule_failure(cause)),
        }
    }
    .await;
    reply(&id, result)
}

async fn capabilities(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    let profile = match require_permission(&service, &headers, "pricing.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let raw = raw.as_deref().unwrap_or_default();
    let mut fields = form_urlencoded::parse(raw.as_bytes()).filter(|(key, _)| key == "station_id");
    let station = fields
        .next()
        .and_then(|(_, value)| {
            value
                .bytes()
                .all(|byte| byte.is_ascii_digit())
                .then(|| value.parse::<u64>().ok())
                .flatten()
        })
        .filter(|value| (1..=i64::MAX as u64).contains(value));
    let Some(station) = station.filter(|_| fields.next().is_none()) else {
        return bad_request(&id, "station_id 必须为正整数");
    };
    let device = paging::query(raw, "device_id").unwrap_or_default();
    if !valid_device(&device) {
        return bad_request(&id, "请选择设备");
    }
    let result = async {
        let scope = DataScope::read(&service.db, profile.id).await?;
        let adaptor = require_target(&service.db, &scope, station, &device)
            .await?
            .ok_or(sqlx::Error::RowNotFound)?;
        let caps = protocol_capabilities(&adaptor).map_err(|_| Error::Unavailable)?;
        Ok(json!({
            "protocol_adapter":adaptor,
            "reports_energy":caps.reports_energy,
            "reports_segmented_power":caps.reports_segmented_power,
            "capabilities":caps,
        }))
    }
    .await;
    reply(&id, result)
}

async fn require_target<'a>(
    db: impl Executor<'a, Database = MySql>,
    scope: &DataScope,
    station: u64,
    device: &str,
) -> Result<Option<String>, Error> {
    if !scope.allows_station(station) {
        return Err(Error::Scope("该站点不在您的数据范围内"));
    }
    if device.is_empty() {
        return if scope.vendor_ids().is_empty() {
            Ok(None)
        } else {
            Err(Error::Scope("厂商数据范围受限，不能修改整站默认配置"))
        };
    }
    let row: Option<(Option<u64>, String)> = sqlx::query_as(
        "SELECT vendor_id,protocol_adapter FROM device_meta WHERE station_id=? AND live_device_id=?",
    )
    .bind(station).bind(device).fetch_optional(db).await?;
    if !scope.vendor_ids().is_empty() {
        let Some((vendor, _)) = &row else {
            return Err(sqlx::Error::RowNotFound.into());
        };
        if !vendor.is_some_and(|vendor| scope.allows_vendor(vendor)) {
            return Err(Error::Scope("该设备厂商不在您的数据范围内"));
        }
    }
    Ok(row.map(|(_, adapter)| adapter))
}

async fn lock_station(tx: &mut Transaction<'_, MySql>, station: u64) -> Result<(), sqlx::Error> {
    sqlx::query_scalar::<_, u64>(
        "SELECT id FROM station WHERE id=? AND deleted_at IS NULL FOR UPDATE",
    )
    .bind(station)
    .fetch_one(&mut **tx)
    .await?;
    Ok(())
}

async fn version<'a>(
    db: impl Executor<'a, Database = MySql>,
    station: u64,
    device: &str,
) -> Result<u32, sqlx::Error> {
    let version = sqlx::query_scalar(
        "SELECT version FROM pricing_rule WHERE station_id=? AND device_id <=> NULLIF(?, '')
         ORDER BY version DESC,id DESC LIMIT 1",
    )
    .bind(station)
    .bind(device)
    .fetch_optional(db)
    .await?;
    Ok(version.unwrap_or_default())
}

async fn disable(
    tx: &mut Transaction<'_, MySql>,
    station: u64,
    device: &str,
) -> Result<(), sqlx::Error> {
    let rows: Vec<u64> = sqlx::query_scalar(
        "SELECT id FROM pricing_rule WHERE station_id=? AND device_id <=> NULLIF(?, '')
         AND status='active' ORDER BY id",
    )
    .bind(station)
    .bind(device)
    .fetch_all(&mut **tx)
    .await?;
    for id in rows {
        sqlx::query("UPDATE pricing_rule SET status='disabled' WHERE id=? AND status='active'")
            .bind(id)
            .execute(&mut **tx)
            .await?;
    }
    Ok(())
}

async fn check_adapters(
    tx: &mut Transaction<'_, MySql>,
    station: u64,
    device: &str,
) -> Result<(), Error> {
    let mut query = sqlx::QueryBuilder::<MySql>::new(
        "SELECT d.device_id,d.protocol_adapter FROM device_meta d WHERE d.deleted_at IS NULL AND d.station_id=",
    );
    query.push_bind(station);
    if device.is_empty() {
        query
            .push(" AND d.device_id NOT IN (SELECT device_id FROM pricing_rule WHERE station_id=")
            .push_bind(station)
            .push(" AND device_id IS NOT NULL AND ")
            .push(ACTIVE)
            .push(")");
    } else {
        query.push(" AND d.live_device_id=").push_bind(device);
    }
    let rows: Vec<(String, String)> = query
        .push(" ORDER BY d.id FOR SHARE OF d")
        .build_query_as()
        .fetch_all(&mut **tx)
        .await?;
    if !device.is_empty() && rows.is_empty() {
        return Err(Error::Rejected("record not found".into()));
    }
    for (id, adapter) in rows {
        if let Err(reason) = protocol_capabilities(&adapter) {
            return Err(Error::Rejected(format!("设备{id}：{reason}")));
        }
    }
    Ok(())
}

fn rule_failure(cause: ActiveRuleError) -> Error {
    match cause {
        ActiveRuleError::Missing | ActiveRuleError::Invalid => Error::Unavailable,
        ActiveRuleError::Storage(cause) => Error::Storage(cause),
    }
}

fn reply<T: Serialize>(id: &RequestId, result: Result<T, Error>) -> Response {
    match result {
        Ok(value) => respond(id, StatusCode::OK, 0, "ok", value),
        Err(cause) => error_response(id, cause),
    }
}
