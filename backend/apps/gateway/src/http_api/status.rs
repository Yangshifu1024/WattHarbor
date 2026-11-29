//! 扫码解析和批量设备状态。两者共用在线时间窗及端口可用性。

use std::collections::HashMap;

use axum::{
    Extension,
    extract::{RawQuery, State},
    http::StatusCode,
    response::Response,
};
use serde::Serialize;
use serde_json::Value;
use sqlx::{MySql, MySqlPool, QueryBuilder, Row};
use time::{Duration, OffsetDateTime, PrimitiveDateTime};

use super::{Parameters, RequestId, respond};

#[derive(Serialize)]
struct ScanReply {
    kind: &'static str,
    device_id: String,
    station_id: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    port: Option<ScanPort>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    ports: Vec<ScanPort>,
}

#[derive(Serialize)]
struct ScanPort {
    port_id: String,
    device_id: String,
    port_no: u8,
    port_status: String,
    online: bool,
    available: bool,
}

#[derive(Serialize)]
struct SummaryPage {
    items: Vec<DeviceSummary>,
}

#[derive(Serialize)]
struct DeviceSummary {
    device_id: String,
    vendor_name: Option<String>,
    #[serde(with = "time::serde::rfc3339::option")]
    last_heartbeat_at: Option<OffsetDateTime>,
    signal_strength: Option<u8>,
    #[serde(with = "time::serde::rfc3339::option")]
    signal_at: Option<OffsetDateTime>,
    available_port_count: u32,
    ports: Vec<PortSummary>,
}

#[derive(Serialize)]
struct PortSummary {
    port_no: u8,
    status_code: Option<u8>,
    #[serde(with = "time::serde::rfc3339::option")]
    status_at: Option<OffsetDateTime>,
}

/// 查询扫码记录，端口二维码优先，设备码读取设备上的端口列表。
pub(super) async fn scan(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    RawQuery(raw): RawQuery,
) -> Response {
    let params = Parameters::new(raw.as_deref());
    let code = params.first("code").unwrap_or_default();
    if !(1..=64).contains(&code.len())
        || !code
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'_' | b':' | b'-'))
    {
        return respond(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "invalid scan code",
            Value::Null,
        );
    }
    match lookup(&pool, code).await {
        Ok(Some(scan)) => respond(&id, StatusCode::OK, 0, "ok", scan),
        Ok(None) => respond(
            &id,
            StatusCode::NOT_FOUND,
            1004,
            "scan code not found",
            Value::Null,
        ),
        Err(error) => failed(&id, error, "device lookup unavailable"),
    }
}

async fn lookup(pool: &MySqlPool, code: &str) -> Result<Option<ScanReply>, sqlx::Error> {
    const SELECT: &str = "SELECT p.port_code, p.device_id, p.port_no, CAST(p.status AS CHAR) AS port_status, \
                        p.current_order_id, d.last_seen_at, d.station_id FROM device_port p \
                        JOIN device d ON d.device_id = p.device_id JOIN vendor v ON v.id = d.vendor_id \
                        WHERE p.deleted_at IS NULL AND d.status = 'enabled' AND d.deleted_at IS NULL \
                        AND v.status = 'enabled' AND v.deleted_at IS NULL";
    let now = OffsetDateTime::now_utc();
    let mut query = QueryBuilder::<MySql>::new(SELECT);
    query
        .push(" AND p.port_code = ")
        .push_bind(code)
        .push(" LIMIT 1");
    if let Some(row) = query.build().fetch_optional(pool).await? {
        let port = scan_port(&row, now)?;
        return Ok(Some(ScanReply {
            kind: "port",
            device_id: port.device_id.clone(),
            station_id: row.try_get::<Option<u64>, _>("station_id")?.unwrap_or(0),
            port: Some(port),
            ports: Vec::new(),
        }));
    }
    let mut query = QueryBuilder::<MySql>::new(SELECT);
    query
        .push(" AND d.device_id = ")
        .push_bind(code)
        .push(" ORDER BY p.port_no");
    let rows = query.build().fetch_all(pool).await?;
    let Some(first) = rows.first() else {
        return Ok(None);
    };
    let ports = rows
        .iter()
        .map(|row| scan_port(row, now))
        .collect::<Result<Vec<_>, _>>()?;
    Ok(Some(ScanReply {
        kind: "device",
        device_id: code.to_owned(),
        station_id: first.try_get::<Option<u64>, _>("station_id")?.unwrap_or(0),
        port: None,
        ports,
    }))
}

fn scan_port(row: &sqlx::mysql::MySqlRow, now: OffsetDateTime) -> Result<ScanPort, sqlx::Error> {
    let port_status: String = row.try_get("port_status")?;
    let current_order: Option<String> = row.try_get("current_order_id")?;
    let seen = row.try_get::<Option<PrimitiveDateTime>, _>("last_seen_at")?;
    let online = is_online(seen, now);
    Ok(ScanPort {
        available: is_available(&port_status, current_order.as_deref(), online),
        port_id: row.try_get("port_code")?,
        device_id: row.try_get("device_id")?,
        port_no: row.try_get("port_no")?,
        port_status,
        online,
    })
}

/// 摘要返回已找到的设备和报告端口，保留未知的状态、时间及信号字段。
pub(super) async fn summaries(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    RawQuery(raw): RawQuery,
) -> Response {
    let params = Parameters::new(raw.as_deref());
    let ids: Vec<_> = params.values("device_id").collect();
    if !(1..=100).contains(&ids.len()) {
        return respond(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "请选择1至100台设备",
            Value::Null,
        );
    }
    if ids.iter().any(|id| id.is_empty() || id.len() > 64) {
        return respond(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "设备编号无效",
            Value::Null,
        );
    }
    let mut page = match summary_metadata(&pool, &ids).await {
        Ok(page) => page,
        Err(error) => return failed(&id, error, "设备信息暂不可读取"),
    };
    if !page.items.is_empty()
        && let Err(error) = fill_ports(&pool, &ids, &mut page).await
    {
        return failed(&id, error, "设备端口状态暂不可读取");
    }
    respond(&id, StatusCode::OK, 0, "ok", page)
}

async fn summary_metadata(pool: &MySqlPool, ids: &[&str]) -> Result<SummaryPage, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT d.device_id, v.vendor_name, d.last_heartbeat_at, d.signal_strength, d.signal_at \
        FROM device d LEFT JOIN vendor v ON v.id = d.vendor_id AND v.deleted_at IS NULL \
        WHERE d.deleted_at IS NULL AND d.device_id IN (",
    );
    push_ids(&mut query, ids);
    query.push(")");
    let items = query
        .build()
        .try_map(|row: sqlx::mysql::MySqlRow| {
            Ok(DeviceSummary {
                device_id: row.try_get("device_id")?,
                vendor_name: row.try_get("vendor_name")?,
                last_heartbeat_at: optional_time(&row, "last_heartbeat_at")?,
                signal_strength: row.try_get("signal_strength")?,
                signal_at: optional_time(&row, "signal_at")?,
                available_port_count: 0,
                ports: Vec::new(),
            })
        })
        .fetch_all(pool)
        .await?;
    Ok(SummaryPage { items })
}

async fn fill_ports(
    pool: &MySqlPool,
    ids: &[&str],
    page: &mut SummaryPage,
) -> Result<(), sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT p.device_id, p.port_no, p.reported_status, p.reported_status_at, \
        CAST(p.status AS CHAR) AS port_status, p.current_order_id, d.last_seen_at, \
        IF(d.status = 'enabled' AND v.status = 'enabled', 1, 0) AS enabled \
        FROM device_port p JOIN device d ON d.device_id = p.device_id AND d.deleted_at IS NULL \
        LEFT JOIN vendor v ON v.id = d.vendor_id AND v.deleted_at IS NULL \
        WHERE p.deleted_at IS NULL AND p.device_id IN (",
    );
    push_ids(&mut query, ids);
    query.push(") ORDER BY p.device_id, p.port_no");
    let rows = query.build().fetch_all(pool).await?;
    let indexes: HashMap<_, _> = page
        .items
        .iter()
        .enumerate()
        .map(|(index, device)| (device.device_id.clone(), index))
        .collect();
    let now = OffsetDateTime::now_utc();
    for row in rows {
        let device: &str = row.try_get("device_id")?;
        if let Some(&index) = indexes.get(device) {
            let summary = &mut page.items[index];
            let status: &str = row.try_get("port_status")?;
            let order: Option<&str> = row.try_get("current_order_id")?;
            let enabled: i64 = row.try_get("enabled")?;
            let online = is_online(row.try_get("last_seen_at")?, now);
            if enabled != 0 && is_available(status, order, online) {
                summary.available_port_count += 1;
            }
            summary.ports.push(PortSummary {
                port_no: row.try_get("port_no")?,
                status_code: row.try_get("reported_status")?,
                status_at: optional_time(&row, "reported_status_at")?,
            });
        }
    }
    Ok(())
}

fn is_online(seen: Option<PrimitiveDateTime>, now: OffsetDateTime) -> bool {
    seen.is_some_and(|seen| {
        let age = now - seen.assume_utc();
        (-Duration::minutes(1)..=Duration::minutes(2)).contains(&age)
    })
}

fn is_available(status: &str, current_order: Option<&str>, online: bool) -> bool {
    online && status == "idle" && current_order.is_none()
}

fn optional_time(
    row: &sqlx::mysql::MySqlRow,
    field: &str,
) -> Result<Option<OffsetDateTime>, sqlx::Error> {
    Ok(row
        .try_get::<Option<PrimitiveDateTime>, _>(field)?
        .map(PrimitiveDateTime::assume_utc))
}

fn push_ids(query: &mut QueryBuilder<MySql>, ids: &[&str]) {
    let mut values = query.separated(", ");
    for id in ids {
        values.push_bind(id);
    }
}

fn failed(id: &RequestId, error: sqlx::Error, message: &str) -> Response {
    tracing::warn!(%error, "查询设备状态失败");
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5001,
        message,
        Value::Null,
    )
}
