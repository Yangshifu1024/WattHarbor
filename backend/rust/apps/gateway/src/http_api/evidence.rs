//! 分页读取自动停机等业务所需的设备心跳计量证据。

use axum::{
    Extension,
    body::Bytes,
    extract::{
        Path, RawQuery, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::StatusCode,
    response::Response,
};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sqlx::{MySqlPool, types::Json};
use time::{Duration, OffsetDateTime, format_description::well_known::Rfc3339};

use super::{Parameters, RequestId, respond, sql_time, unsigned};

/// 一次证据请求的最大回溯期和单端口扫描上限。
const WINDOW: Duration = Duration::days(7);
const MAX_ROWS: usize = 10_080;
const MAX_BATCH: usize = 20;

/// 从设备的计量起点开始，按心跳事件主键继续分页。
#[derive(Deserialize)]
struct Target {
    device_id: Option<String>,
    port_no: Option<u8>,
    #[serde(default, with = "time::serde::rfc3339::option")]
    started_at: Option<OffsetDateTime>,
    after_id: Option<u64>,
}

#[derive(Deserialize)]
struct BatchRequest {
    requests: Option<Vec<Target>>,
    // 每个端口一页的最大行数；旧调用方沿用默认上限。
    page_size: Option<usize>,
}

/// 与 Go PortTelemetry 的 JSON 大小写和单位一致。
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "PascalCase")]
struct Meter {
    port: u8,
    remaining_secs: u32,
    charged_seconds: u32,
    #[serde(rename = "RemainingMWh")]
    remaining_mwh: u32,
    #[serde(rename = "ChargedMWh")]
    charged_mwh: u32,
    power_deci_watts: u32,
}

/// 只读取 Go 或 Rust 已保存的必要事件字段，允许未报告充电端口。
#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct StoredHeartbeat {
    #[serde(rename = "DeviceID", default)]
    device: String,
    #[serde(rename = "Type", default)]
    kind: String,
    #[serde(with = "time::serde::rfc3339")]
    received_at: OffsetDateTime,
    charging_ports: Option<Vec<Meter>>,
}

/// 响应只带目标端口证据，显式保留没有计量的心跳。
#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Sample<'a> {
    #[serde(rename = "Type")]
    kind: &'static str,
    #[serde(rename = "DeviceID")]
    device: &'a str,
    #[serde(with = "time::serde::rfc3339")]
    received_at: OffsetDateTime,
    charging_ports: Vec<Meter>,
}

#[derive(Serialize)]
struct Evidence<'a> {
    samples: Vec<Sample<'a>>,
    complete: bool,
    next_after_id: u64,
}

#[derive(Serialize)]
struct EvidenceEntry<'a> {
    device_id: &'a str,
    port_no: u8,
    #[serde(flatten)]
    page: Evidence<'a>,
}

#[derive(Serialize)]
struct EvidenceBatch<'a> {
    evidence: Vec<EvidenceEntry<'a>>,
}

/// 保留单端口接口和已有参数错误顺序。
pub(super) async fn single(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    path: Result<Path<String>, PathRejection>,
    RawQuery(raw): RawQuery,
) -> Response {
    let params = Parameters::new(raw.as_deref());
    let port = params
        .first("port_no")
        .and_then(unsigned)
        .and_then(|port| u8::try_from(port).ok());
    let (Ok(Path(device)), Some(port @ 1..=u8::MAX)) = (path, port) else {
        return bad_request(&id, "设备或端口无效");
    };
    if device.is_empty() || device.len() > 64 {
        return bad_request(&id, "设备或端口无效");
    }
    let start = params
        .first("started_at")
        .and_then(|raw| OffsetDateTime::parse(raw, &Rfc3339).ok());
    let Some(start) = start.filter(|start| in_window(*start, OffsetDateTime::now_utc())) else {
        return bad_request(&id, "计量时间窗无效");
    };
    let Some(after) = params
        .first("after_id")
        .filter(|raw| !raw.is_empty())
        .map_or(Some(0), unsigned)
    else {
        return bad_request(&id, "after_id 无效");
    };
    match collect(&pool, &device, port, start, after, MAX_ROWS).await {
        Ok(page) => respond(&id, StatusCode::OK, 0, "ok", page),
        Err(error) => failure(&id, error),
    }
}

/// 验证整个批次后按请求顺序读取，任一查询失败则返回统一错误。
pub(super) async fn batch(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let request = body
        .ok()
        .and_then(|body| serde_json::from_slice::<BatchRequest>(&body).ok());
    let limit = request
        .as_ref()
        .and_then(|r| r.page_size)
        .unwrap_or(MAX_ROWS);
    if !(1..=MAX_ROWS).contains(&limit) {
        return bad_request(&id, "证据页大小无效");
    }
    let targets = request
        .and_then(|request| request.requests)
        .filter(|targets| (1..=MAX_BATCH).contains(&targets.len()));
    let Some(targets) = targets else {
        return bad_request(&id, "批量证据请求须为 1–20 条");
    };
    let now = OffsetDateTime::now_utc();
    let mut inputs = Vec::with_capacity(targets.len());
    for (index, target) in targets.iter().enumerate() {
        let device = target
            .device_id
            .as_deref()
            .filter(|device| !device.is_empty() && device.len() <= 64);
        let port = target.port_no.filter(|port| *port > 0);
        let start = target.started_at.filter(|start| in_window(*start, now));
        let (Some(device), Some(port), Some(start)) = (device, port, start) else {
            return bad_request(&id, &format!("第 {} 条证据请求无效", index + 1));
        };
        inputs.push((device, port, start, target.after_id.unwrap_or(0)));
    }
    let mut evidence = Vec::with_capacity(inputs.len());
    for (device, port, start, after) in inputs {
        match collect(&pool, device, port, start, after, limit).await {
            Ok(page) => evidence.push(EvidenceEntry {
                device_id: device,
                port_no: port,
                page,
            }),
            Err(error) => return failure(&id, error),
        }
    }
    respond(&id, StatusCode::OK, 0, "ok", EvidenceBatch { evidence })
}

/// 以事件 ID 为游标，空读数留在原序列中，供停机逻辑中断连续窗口。
async fn collect<'a>(
    pool: &MySqlPool,
    device: &'a str,
    port: u8,
    start: OffsetDateTime,
    after: u64,
    limit: usize,
) -> Result<Evidence<'a>, sqlx::Error> {
    let mut rows = sqlx::query_as::<_, (u64, Json<Value>)>(
        "SELECT id, event_json FROM device_event WHERE device_id = ? AND event_type = 'heartbeat' \
            AND received_at >= ? AND received_at <= ? AND id > ? ORDER BY id LIMIT ?",
    )
    .bind(device)
    .bind(sql_time(start))
    .bind(sql_time(OffsetDateTime::now_utc()))
    .bind(after)
    .bind((limit + 1) as u32)
    .fetch_all(pool)
    .await?;
    let complete = rows.len() <= limit;
    rows.truncate(limit);
    let next_after_id = if complete {
        0
    } else {
        rows.last().map_or(0, |(id, _)| *id)
    };
    let mut samples = Vec::with_capacity(rows.len());
    for (_, Json(value)) in rows {
        let event: StoredHeartbeat =
            serde_json::from_value(value).map_err(|error| sqlx::Error::Decode(Box::new(error)))?;
        if event.device != device || event.kind != "heartbeat" {
            continue;
        }
        let meter = event
            .charging_ports
            .into_iter()
            .flatten()
            .find(|meter| meter.port == port);
        samples.push(Sample {
            kind: "heartbeat",
            device,
            received_at: event.received_at,
            charging_ports: meter.into_iter().collect(),
        });
    }
    Ok(Evidence {
        samples,
        complete,
        next_after_id,
    })
}

fn in_window(start: OffsetDateTime, now: OffsetDateTime) -> bool {
    start <= now && now - start <= WINDOW
}

fn bad_request(id: &RequestId, message: &str) -> Response {
    respond(id, StatusCode::BAD_REQUEST, 1005, message, Value::Null)
}

fn failure(id: &RequestId, error: sqlx::Error) -> Response {
    tracing::warn!(%error, "查询计量证据失败");
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        "计量证据暂不可读取",
        Value::Null,
    )
}
