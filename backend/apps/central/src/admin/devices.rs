//! 后台设备运营资料。Gateway 摘要只补充当页或详情已授权的设备。

use std::{collections::HashSet, net::SocketAddr};

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{
        ConnectInfo, Path, RawQuery, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::{get, put},
};
use backend_infra::{
    http::{RequestId, respond},
    mysql::begin_read_committed,
};
use serde::{Deserialize, Deserializer, Serialize};
use serde_json::{Value, json};
use sqlx::{Executor, MySql, QueryBuilder, Row, mysql::MySqlRow, types::Json};
use time::{Duration, OffsetDateTime, UtcOffset, format_description::well_known::Rfc3339};

use super::{
    Service, bad_request, client_ip, failure, repo::lock_management_profile, require_permission,
    resource::resource_input,
};
use crate::{
    audit::{self, Actor, Change},
    charging::pricing::protocol_capabilities,
    device_summaries, paging,
    scope::DataScope,
};

const FIELDS: &str = "SELECT d.id,d.device_id,d.station_id,d.vendor_id,d.model,d.serial_no,
 CAST(d.status AS CHAR) AS status,d.warranty_until,d.tags_json,d.updated_at,d.charge_mode,
 d.protocol_adapter,s.name AS station_name";
const FROM: &str = " FROM device_meta d
 LEFT JOIN station s ON s.id=d.station_id AND s.deleted_at IS NULL
 WHERE d.deleted_at IS NULL";
const CONFLICT: &str = "当前记录状态不允许此操作，请刷新后重试";

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/devices", get(list))
        .route("/api/v1/admin/devices/{id}", get(detail).put(update))
        .route("/api/v1/admin/devices/{id}/status", put(change_status))
}

#[derive(Serialize)]
struct Device {
    id: u64,
    device_id: String,
    station_id: Option<u64>,
    station_name: Option<String>,
    vendor_id: Option<u64>,
    vendor_name: Option<String>,
    #[serde(with = "time::serde::rfc3339::option")]
    last_heartbeat_at: Option<OffsetDateTime>,
    signal_strength: Option<u8>,
    #[serde(with = "time::serde::rfc3339::option")]
    signal_at: Option<OffsetDateTime>,
    ports: Vec<device_summaries::Port>,
    runtime_available: bool,
    #[serde(flatten)]
    metadata: Metadata,
    status: String,
    #[serde(with = "time::serde::rfc3339")]
    updated_at: OffsetDateTime,
    protocol_adapter: String,
    charge_mode: String,
    reports_energy: bool,
    reports_segmented_power: bool,
}

#[derive(Serialize)]
struct Metadata {
    model: Option<String>,
    serial_no: Option<String>,
    #[serde(with = "time::serde::rfc3339::option")]
    warranty_until: Option<OffsetDateTime>,
    tags: Vec<String>,
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Input {
    #[serde(deserialize_with = "present_value")]
    model: Option<Value>,
    #[serde(deserialize_with = "present_value")]
    serial_no: Option<Value>,
    #[serde(deserialize_with = "present_value")]
    warranty_until: Option<Value>,
    #[serde(deserialize_with = "present_value")]
    tags: Option<Value>,
    #[serde(deserialize_with = "present_value")]
    expected_updated_at: Option<Value>,
}

fn present_value<'de, D: Deserializer<'de>>(decoder: D) -> Result<Option<Value>, D::Error> {
    Value::deserialize(decoder).map(Some)
}

impl Input {
    fn metadata(self) -> Result<(Metadata, OffsetDateTime), &'static str> {
        let (Some(model), Some(serial), Some(warranty), Some(tags), Some(expected)) = (
            self.model,
            self.serial_no,
            self.warranty_until,
            self.tags,
            self.expected_updated_at,
        ) else {
            return Err("请完整提交设备资料和原更新时间");
        };
        let model = input_text(model)?;
        let serial_no = input_text(serial)?;
        let warranty_until = input_date(&warranty)?;
        let tags: Vec<Option<String>> = serde_json::from_value(tags)
            .ok()
            .filter(|tags: &Vec<_>| tags.len() <= 20)
            .ok_or("标签必须是数组，最多 20 项")?;
        let mut seen = HashSet::new();
        let mut normalized = Vec::with_capacity(tags.len());
        for tag in &tags {
            let tag = tag.as_deref().unwrap_or_default().trim();
            if tag.is_empty() || tag.chars().count() > 32 || !seen.insert(tag) {
                return Err("标签不能为空、重复或超过 32 个字符");
            }
            normalized.push(tag.to_owned());
        }
        let expected = input_date(&expected)
            .ok()
            .flatten()
            .ok_or("请提供设备原更新时间 expected_updated_at")?;
        Ok((
            Metadata {
                model,
                serial_no,
                warranty_until,
                tags: normalized,
            },
            expected,
        ))
    }
}

fn input_text(value: Value) -> Result<Option<String>, &'static str> {
    let Value::String(value) = value else {
        return if value.is_null() {
            Ok(None)
        } else {
            Err("型号和序列号必须是文本或 null")
        };
    };
    let value = value.trim();
    if value.chars().count() > 128 {
        return Err("型号和序列号不能超过 128 个字符");
    }
    Ok((!value.is_empty()).then(|| value.to_owned()))
}

fn input_date(value: &Value) -> Result<Option<OffsetDateTime>, &'static str> {
    if value.is_null() {
        return Ok(None);
    }
    let invalid = "日期必须是带时区的 ISO 8601 时间或 null";
    let value = value.as_str().ok_or(invalid)?;
    let date = OffsetDateTime::parse(value, &Rfc3339)
        .map_err(|_| invalid)?
        .checked_to_offset(UtcOffset::UTC)
        .filter(|date| (1000..=9999).contains(&date.year()))
        .ok_or("日期年份必须在 1000 至 9999 之间")?;
    Ok(Some(crate::database_time::utc_millis(date)))
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct StatusInput {
    status: Option<String>,
}

enum Mutation {
    Status(String),
    Metadata(Metadata, OffsetDateTime),
}

fn manageable(status: &str) -> bool {
    matches!(status, "enabled" | "disabled")
}

fn read_row(row: MySqlRow) -> Result<Device, sqlx::Error> {
    let tags: Option<Json<Option<Vec<Option<String>>>>> = row.try_get("tags_json")?;
    Ok(Device {
        id: row.try_get("id")?,
        device_id: row.try_get("device_id")?,
        station_id: row.try_get("station_id")?,
        station_name: row.try_get("station_name")?,
        vendor_id: row.try_get("vendor_id")?,
        vendor_name: None,
        last_heartbeat_at: None,
        signal_strength: None,
        signal_at: None,
        ports: Vec::new(),
        runtime_available: false,
        metadata: Metadata {
            model: row.try_get("model")?,
            serial_no: row.try_get("serial_no")?,
            warranty_until: row
                .try_get::<Option<OffsetDateTime>, _>("warranty_until")?
                .map(crate::database_time::utc_millis),
            tags: tags
                .and_then(|tags| tags.0)
                .unwrap_or_default()
                .into_iter()
                .map(Option::unwrap_or_default)
                .collect(),
        },
        status: row.try_get("status")?,
        updated_at: crate::database_time::utc_millis(row.try_get("updated_at")?),
        protocol_adapter: row.try_get("protocol_adapter")?,
        charge_mode: row.try_get("charge_mode")?,
        reports_energy: false,
        reports_segmented_power: false,
    })
}

fn scope_query(query: &mut QueryBuilder<MySql>, scope: &DataScope) {
    scope.stations(query, "d.station_id");
    scope.vendors(query, "d.vendor_id");
}

async fn find<'a>(
    db: impl Executor<'a, Database = MySql>,
    device: &str,
    scope: &DataScope,
    lock: bool,
) -> Result<Device, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(FIELDS);
    query
        .push(FROM)
        .push(" AND d.live_device_id=")
        .push_bind(device);
    scope_query(&mut query, scope);
    if lock {
        query.push(" FOR UPDATE OF d");
    }
    query.build().try_map(read_row).fetch_one(db).await
}

async fn enrich(service: &Service, devices: &mut [Device]) {
    let ids: Vec<_> = devices.iter().map(|row| row.device_id.as_str()).collect();
    let mut summaries = device_summaries::read(service.gateway.as_ref(), &ids).await;
    for row in devices {
        let capabilities = protocol_capabilities(&row.protocol_adapter).unwrap_or_default();
        row.reports_energy = capabilities.reports_energy;
        row.reports_segmented_power = capabilities.reports_segmented_power;
        if let Some(summary) = summaries.remove(&row.device_id) {
            row.vendor_name = summary.vendor_name;
            row.last_heartbeat_at = summary.last_heartbeat_at;
            row.signal_strength = summary.signal_strength;
            row.signal_at = summary.signal_at;
            row.ports = summary.ports.unwrap_or_default();
            row.runtime_available = true;
        }
    }
}

fn query_station(raw: &str) -> Result<Option<u64>, &'static str> {
    let message = "station_id 必须为正整数";
    let mut station = None;
    for (_, value) in form_urlencoded::parse(raw.as_bytes()).filter(|(key, _)| key == "station_id")
    {
        if station.is_some() || !value.bytes().all(|byte| byte.is_ascii_digit()) {
            return Err(message);
        }
        station = Some(
            value
                .parse::<u64>()
                .ok()
                .filter(|value| (1..=i64::MAX as u64).contains(value))
                .ok_or(message)?,
        );
    }
    Ok(station)
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    let profile = match require_permission(&service, &headers, "device.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let raw = raw.as_deref().unwrap_or_default();
    let page = match paging::read_limit(raw, 20, 1_000_000) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    let status = paging::query(raw, "status").unwrap_or_default();
    let keyword = paging::query(raw, "keyword").unwrap_or_default();
    let keyword = keyword.trim();
    if keyword.chars().count() > 128
        || !matches!(
            status.as_ref(),
            "" | "enabled" | "disabled" | "retired" | "fault"
        )
    {
        return bad_request(&id, "关键词过长或状态无效");
    }
    let station = match query_station(raw) {
        Ok(station) => station,
        Err(message) => return bad_request(&id, message),
    };
    let scope = match DataScope::read(&service.db, profile.id).await {
        Ok(scope) => scope,
        Err(cause) => return storage_failure(&id, cause),
    };
    if station.is_some_and(|station| !scope.allows_station(station)) {
        return respond(
            &id,
            StatusCode::FORBIDDEN,
            1003,
            "该站点不在您的数据范围内",
            Value::Null,
        );
    }
    let mut count = QueryBuilder::<MySql>::new("SELECT COUNT(*)");
    let mut rows = QueryBuilder::<MySql>::new(FIELDS);
    let pattern = paging::like_pattern(keyword);
    for query in [&mut count, &mut rows] {
        query.push(FROM);
        scope_query(query, &scope);
        if let Some(station) = station {
            query.push(" AND d.station_id=").push_bind(station);
        }
        if !status.is_empty() {
            query.push(" AND d.status=").push_bind(status.as_ref());
        }
        if !keyword.is_empty() {
            query
                .push(" AND (d.device_id LIKE ")
                .push_bind(&pattern)
                .push(" ESCAPE '!' OR d.model LIKE ")
                .push_bind(&pattern)
                .push(" ESCAPE '!' OR s.name LIKE ")
                .push_bind(&pattern)
                .push(" ESCAPE '!')");
        }
    }
    let result = async {
        let total: i64 = count.build_query_scalar().fetch_one(&service.db).await?;
        let mut items = rows
            .push(" ORDER BY d.id DESC LIMIT ")
            .push_bind(page.size)
            .push(" OFFSET ")
            .push_bind(page.offset())
            .build()
            .try_map(read_row)
            .fetch_all(&service.db)
            .await?;
        enrich(&service, &mut items).await;
        Ok((total, items))
    }
    .await;
    match result {
        Ok((total, items)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({
                "items":items,"total":total,"page":page.number,"page_size":page.size,"permissions":profile.permissions,
            }),
        ),
        Err(cause) => storage_failure(&id, cause),
    }
}

async fn detail(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let profile = match require_permission(&service, &headers, "device.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Ok(Path(device)) = path else {
        return bad_request(&id, "设备编号无效");
    };
    if device.len() > 64 {
        return bad_request(&id, "设备编号过长");
    }
    let result = async {
        let scope = DataScope::read(&service.db, profile.id).await?;
        let mut row = find(&service.db, &device, &scope, false).await?;
        enrich(&service, std::slice::from_mut(&mut row)).await;
        Ok(row)
    }
    .await;
    match result {
        Ok(row) => respond(&id, StatusCode::OK, 0, "ok", row),
        Err(cause) => storage_failure(&id, cause),
    }
}

async fn update(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    save(service, id, peer, headers, path, || {
        let input: Input = resource_input(body)?;
        let (metadata, expected) = input.metadata()?;
        Ok(Mutation::Metadata(metadata, expected))
    })
    .await
}

async fn change_status(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    save(service, id, peer, headers, path, || {
        let input: StatusInput = resource_input(body)?;
        input
            .status
            .filter(|status| manageable(status))
            .map(Mutation::Status)
            .ok_or("运营状态只允许启用或禁用")
    })
    .await
}

async fn save(
    service: Service,
    id: RequestId,
    peer: SocketAddr,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    mutation: impl FnOnce() -> Result<Mutation, &'static str>,
) -> Response {
    const PERMISSION: &str = "device.operate";
    let profile = match require_permission(&service, &headers, PERMISSION).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Ok(Path(device)) = path else {
        return bad_request(&id, "设备编号无效");
    };
    if !(1..=64).contains(&device.len()) {
        return bad_request(&id, "设备编号无效");
    }
    let mutation = match mutation() {
        Ok(mutation) => mutation,
        Err(message) => return bad_request(&id, message),
    };
    let mut tx = match begin_read_committed(&service.db).await {
        Ok(tx) => tx,
        Err(cause) => return storage_failure(&id, cause),
    };
    let current = match lock_management_profile(&mut tx, &profile, PERMISSION).await {
        Ok(profile) => profile,
        Err(super::Error::Database(cause)) => return storage_failure(&id, cause),
        Err(cause) => return failure(&id, cause),
    };
    let locked = async {
        let scope = DataScope::read(&mut *tx, current.id).await?;
        let row = find(&mut *tx, &device, &scope, true).await?;
        let scope = DataScope::lock(&mut tx, current.id).await?;
        if !scope.allows_device(row.station_id, row.vendor_id) {
            return Err(sqlx::Error::RowNotFound);
        }
        Ok(row)
    }
    .await;
    let mut row = match locked {
        Ok(row) => row,
        Err(cause) => return storage_failure(&id, cause),
    };
    match &mutation {
        Mutation::Status(_) if !manageable(&row.status) => return conflict(&id, CONFLICT),
        Mutation::Metadata(_, expected) if row.updated_at != *expected => {
            return conflict(
                &id,
                "当前记录状态不允许此操作，请刷新后重试：设备资料已被修改，请刷新后重试",
            );
        }
        _ => {}
    }
    let before = json!(row);
    let previous = match row.updated_at.checked_add(Duration::milliseconds(1)) {
        Some(value) if value.year() <= 9999 => value,
        _ => return conflict(&id, CONFLICT),
    };
    row.updated_at = crate::database_time::utc_millis(OffsetDateTime::now_utc()).max(previous);
    let result = async {
        let action = match mutation {
            Mutation::Status(status) => {
                row.status = status;
                sqlx::query("UPDATE device_meta SET status=?,updated_at=? WHERE id=?")
                    .bind(&row.status).bind(row.updated_at).bind(row.id).execute(&mut *tx).await?;
                "device.status"
            }
            Mutation::Metadata(metadata, _) => {
                row.metadata = metadata;
                sqlx::query("UPDATE device_meta SET model=?,serial_no=?,warranty_until=?,tags_json=?,updated_at=? WHERE id=?")
                    .bind(&row.metadata.model).bind(&row.metadata.serial_no).bind(row.metadata.warranty_until)
                    .bind(Json(&row.metadata.tags)).bind(row.updated_at).bind(row.id).execute(&mut *tx).await?;
                "device.update"
            }
        };
        let ip = client_ip(peer, &headers, &service.trusted).to_string();
        audit::append(
            &mut tx, &Actor { id: current.id, username: &current.username, client_ip: &ip },
            Change { module: "device", action, target_id: row.id, request_id: id.as_str(),
                before, after: json!(row) },
        ).await?;
        tx.commit().await?;
        Ok(action)
    }.await;
    match result {
        Ok(action) => {
            if action == "device.update" {
                enrich(&service, std::slice::from_mut(&mut row)).await;
            }
            respond(&id, StatusCode::OK, 0, "ok", row)
        }
        Err(cause) => storage_failure(&id, cause),
    }
}

fn conflict(id: &RequestId, message: &str) -> Response {
    respond(id, StatusCode::CONFLICT, 2009, message, Value::Null)
}

fn storage_failure(id: &RequestId, cause: sqlx::Error) -> Response {
    if matches!(cause, sqlx::Error::RowNotFound) {
        return respond(
            id,
            StatusCode::NOT_FOUND,
            1004,
            "记录不存在或已删除",
            Value::Null,
        );
    }
    tracing::warn!(%cause, "后台设备操作未完成");
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        "数据暂时无法读取或保存，请稍后重试",
        Value::Null,
    )
}
