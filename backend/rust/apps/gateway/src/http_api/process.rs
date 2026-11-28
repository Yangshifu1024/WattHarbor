//! 内部订单过程采样按采样 ID 分页，筛选附加的订单、设备及端口身份。

use axum::{
    Extension,
    extract::{Path, RawQuery, State, rejection::PathRejection},
    http::StatusCode,
    response::Response,
};
use serde::Serialize;
use serde_json::Value;
use sqlx::{MySql, MySqlPool, QueryBuilder, Row};
use time::{OffsetDateTime, PrimitiveDateTime};

use super::{RequestId, respond};

/// 可选的订单和设备筛选，以及总览的分页限制。
struct Filters<'a> {
    after_id: u64,
    limit: usize,
    order_id: Option<u64>,
    device_id: Option<&'a str>,
    port: Option<u8>,
}

/// 过程采样的现有业务 DTO。设备未上报的扩展字段使用 JSON null。
#[derive(Serialize)]
struct Point {
    id: u64,
    #[serde(with = "time::serde::rfc3339")]
    ts: OffsetDateTime,
    power_w: f64,
    charged_kwh: f64,
    remaining_kwh: f64,
    charged_seconds: u32,
    remaining_seconds: u32,
    signal_strength: u8,
    port_status: Option<u8>,
    voltage_v: Option<u16>,
    temperature_c: Option<i16>,
    device_status: Option<u8>,
}

/// 分页响应。没有下一页时，游标为 null。
#[derive(Serialize)]
struct Page {
    items: Vec<Point>,
    next_after_id: Option<u64>,
}

/// 验证请求参数后查询该业务订单的过程点。
pub(super) async fn get(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    path: Result<Path<String>, PathRejection>,
    RawQuery(raw): RawQuery,
) -> Response {
    let bad_request = |message| respond(&id, StatusCode::BAD_REQUEST, 1005, message, Value::Null);
    let Ok(Path(order_no)) = path else {
        return bad_request("订单编号无效");
    };
    if order_no.trim().is_empty() || order_no.len() > 64 {
        return bad_request("订单编号无效");
    }
    let parameters: Vec<_> =
        form_urlencoded::parse(raw.as_deref().unwrap_or_default().as_bytes()).collect();
    let value = |key: &str| {
        parameters
            .iter()
            .find(|(name, _)| name == key)
            .map(|(_, value)| value.as_ref())
    };
    let filters = match filters(value) {
        Ok(filters) => filters,
        Err(message) => return bad_request(message),
    };
    match list(&pool, &order_no, filters).await {
        Ok(page) => respond(&id, StatusCode::OK, 0, "ok", page),
        Err(error) => {
            tracing::warn!(%error, "充电过程查询失败");
            respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "充电过程暂不可读取",
                Value::Null,
            )
        }
    }
}

/// 按 Go 验证顺序处理参数。重复查询键由调用方取首值。
fn filters<'a>(value: impl Fn(&str) -> Option<&'a str>) -> Result<Filters<'a>, &'static str> {
    let after_id = value("after_id")
        .map(|raw| unsigned(raw).ok_or("after_id 须为非负整数"))
        .transpose()?
        .unwrap_or(0);
    let limit = value("limit")
        .map(|raw| {
            raw.parse::<usize>()
                .ok()
                .filter(|limit| (1..=2000).contains(limit))
                .ok_or("limit 须为1至2000")
        })
        .transpose()?
        .unwrap_or(1000);
    let order_id = value("charge_order_id")
        .map(|raw| {
            unsigned(raw)
                .filter(|id| *id > 0)
                .ok_or("charge_order_id 须为有效订单ID")
        })
        .transpose()?;
    let device_id = value("device_id");
    if device_id.is_some_and(|id| id.trim().is_empty() || id.len() > 64) {
        return Err("设备编号无效");
    }
    let port = value("port_no")
        .map(|raw| {
            unsigned(raw)
                .and_then(|port| u8::try_from(port).ok())
                .filter(|port| *port > 0)
                .ok_or("port_no 须为有效端口号")
        })
        .transpose()?;
    Ok(Filters {
        after_id,
        limit,
        order_id,
        device_id,
        port,
    })
}

/// 设备标识和游标均按无符号十进制解析，不接受符号或空白。
fn unsigned(input: &str) -> Option<u64> {
    input
        .bytes()
        .all(|byte| byte.is_ascii_digit())
        .then(|| input.parse().ok())
        .flatten()
}

/// 多取一点检查下一页。保留数据库里的完整整数 ID，计量仅在响应边界转换为 W 和 kWh。
async fn list(pool: &MySqlPool, order_no: &str, filters: Filters<'_>) -> Result<Page, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT id, ts, power_deciwatts, charged_mwh, remaining_mwh, charged_seconds, remaining_seconds, \
         signal_strength, port_status, voltage_v, temperature_c, device_status FROM charge_process WHERE order_no = ",
    );
    query
        .push_bind(order_no)
        .push(" AND id > ")
        .push_bind(filters.after_id);
    if let Some(order_id) = filters.order_id {
        query.push(" AND charge_order_id = ").push_bind(order_id);
    }
    if let Some(device_id) = filters.device_id {
        query.push(" AND device_id = ").push_bind(device_id);
    }
    if let Some(port) = filters.port {
        query.push(" AND port_no = ").push_bind(port);
    }
    query
        .push(" ORDER BY id LIMIT ")
        .push_bind((filters.limit + 1) as u32);
    let mut items = query
        .build()
        .try_map(|row: sqlx::mysql::MySqlRow| {
            Ok(Point {
                id: row.try_get("id")?,
                ts: row.try_get::<PrimitiveDateTime, _>("ts")?.assume_utc(),
                power_w: f64::from(row.try_get::<u32, _>("power_deciwatts")?) / 10.0,
                charged_kwh: f64::from(row.try_get::<u32, _>("charged_mwh")?) / 1_000_000.0,
                remaining_kwh: f64::from(row.try_get::<u32, _>("remaining_mwh")?) / 1_000_000.0,
                charged_seconds: row.try_get("charged_seconds")?,
                remaining_seconds: row.try_get("remaining_seconds")?,
                signal_strength: row.try_get("signal_strength")?,
                port_status: row.try_get("port_status")?,
                voltage_v: row.try_get("voltage_v")?,
                temperature_c: row.try_get("temperature_c")?,
                device_status: row.try_get("device_status")?,
            })
        })
        .fetch_all(pool)
        .await?;
    let next_after_id = if items.len() > filters.limit {
        items.truncate(filters.limit);
        items.last().map(|point| point.id)
    } else {
        None
    };
    Ok(Page {
        items,
        next_after_id,
    })
}
