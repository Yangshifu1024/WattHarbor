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
    #[serde(default, with = "time::serde::rfc3339::option")]
    live_until: Option<OffsetDateTime>,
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
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    latest_only: bool,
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

impl Evidence<'_> {
    /// 完整历史按实际 JSON 字节数扣减总预算；放不下时只展示本端口最新读数。
    fn fit_live_history(&mut self, remaining: &mut usize) -> serde_json::Result<()> {
        let bytes = serde_json::to_vec(&self.samples)?.len();
        if let Some(left) = remaining.checked_sub(bytes) {
            *remaining = left;
        } else {
            let latest = self
                .samples
                .drain(..)
                .filter(|s| !s.charging_ports.is_empty())
                .max_by_key(|s| s.received_at);
            self.samples.extend(latest);
            self.complete = false;
            self.latest_only = true;
        }
        Ok(())
    }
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
    match collect(
        &pool,
        &device,
        port,
        start,
        after,
        OffsetDateTime::now_utc(),
        MAX_ROWS,
    )
    .await
    {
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
    let live_until = request.as_ref().and_then(|r| r.live_until);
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
    // Central 对整个响应限 4 MiB。预留信封、端口标识及最多 20 条最新读数的空间。
    let mut history_bytes = (4 << 20) - (64 << 10);
    let mut evidence = Vec::with_capacity(inputs.len());
    for (device, port, start, after) in inputs {
        let page = if let Some(until) = live_until {
            live_page(&pool, device, port, start, until.min(now), limit).await
        } else {
            collect(&pool, device, port, start, after, now, limit).await
        };
        match page {
            Ok(mut page) => {
                if live_until.is_some()
                    && page.complete
                    && let Err(error) = page.fit_live_history(&mut history_bytes)
                {
                    return failure(&id, sqlx::Error::Encode(Box::new(error)));
                }
                evidence.push(EvidenceEntry {
                    device_id: device,
                    port_no: port,
                    page,
                });
            }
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
    until: OffsetDateTime,
    limit: usize,
) -> Result<Evidence<'a>, sqlx::Error> {
    let mut rows = sqlx::query_as::<_, (u64, Json<Value>)>(
        "SELECT id, event_json FROM device_event WHERE device_id = ? AND event_type = 'heartbeat' \
            AND received_at >= ? AND received_at <= ? AND id > ? ORDER BY id LIMIT ?",
    )
    .bind(device)
    .bind(sql_time(start))
    .bind(sql_time(until))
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
        if let Some(sample) = port_sample(value, device, port)? {
            samples.push(sample);
        }
    }
    Ok(Evidence {
        samples,
        complete,
        next_after_id,
        latest_only: false,
    })
}

/// 长订单不把早期心跳当成最新读数。先用索引探测是否溢出，溢出时只读取指定端口最后一次上报。
async fn live_page<'a>(
    pool: &MySqlPool,
    device: &'a str,
    port: u8,
    start: OffsetDateTime,
    until: OffsetDateTime,
    limit: usize,
) -> Result<Evidence<'a>, sqlx::Error> {
    let overflow: Option<u64> = sqlx::query_scalar(
        "SELECT id FROM device_event WHERE device_id = ?
        AND event_type = 'heartbeat' AND received_at BETWEEN ? AND ? LIMIT 1 OFFSET ?",
    )
    .bind(device)
    .bind(sql_time(start))
    .bind(sql_time(until))
    .bind(limit as u32)
    .fetch_optional(pool)
    .await?;
    if overflow.is_none() {
        let page = collect(pool, device, port, start, 0, until, limit).await?;
        if page.complete {
            return Ok(page);
        }
    }
    let latest: Option<Json<Value>> = sqlx::query_scalar(
        "SELECT event_json FROM device_event WHERE device_id = ?
        AND event_type = 'heartbeat' AND received_at BETWEEN ? AND ?
        AND JSON_CONTAINS(event_json->'$.ChargingPorts', JSON_OBJECT('Port', CAST(? AS UNSIGNED)))
        ORDER BY received_at DESC, id DESC LIMIT 1",
    )
    .bind(device)
    .bind(sql_time(start))
    .bind(sql_time(until))
    .bind(port)
    .fetch_optional(pool)
    .await?;
    let sample = latest
        .map(|Json(value)| port_sample(value, device, port))
        .transpose()?
        .flatten();
    Ok(Evidence {
        samples: sample.into_iter().collect(),
        complete: false,
        latest_only: true,
        next_after_id: 0,
    })
}

fn port_sample(value: Value, device: &str, port: u8) -> Result<Option<Sample<'_>>, sqlx::Error> {
    let event: StoredHeartbeat =
        serde_json::from_value(value).map_err(|error| sqlx::Error::Decode(Box::new(error)))?;
    if event.device != device || event.kind != "heartbeat" {
        return Ok(None);
    }
    let meter = event
        .charging_ports
        .into_iter()
        .flatten()
        .find(|meter| meter.port == port);
    Ok(Some(Sample {
        kind: "heartbeat",
        device,
        received_at: event.received_at,
        charging_ports: meter.into_iter().collect(),
    }))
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

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{central, http_api};
    use backend_infra::{
        mysql::{self, Isolation, PoolLimits},
        service_client::Client,
    };
    use reqwest::Method;
    use serde_json::json;

    #[tokio::test]
    #[ignore = "需要隔离 Gateway MySQL"]
    async fn live_uses_latest_port_and_end_evidence_pages_stop_at_end_id() -> anyhow::Result<()> {
        let pool = mysql::connect(
            &std::env::var("TEST_MYSQL_URL")?,
            std::path::Path::new(&std::env::var("TEST_MYSQL_CA")?),
            PoolLimits {
                max_connections: 1,
                ..Default::default()
            },
            Isolation::ReadCommitted,
        )
        .await?;
        sqlx::query("CREATE TEMPORARY TABLE device_event (id BIGINT UNSIGNED PRIMARY KEY, device_id VARCHAR(32), event_type VARCHAR(32), received_at DATETIME(3), event_json JSON)").execute(&pool).await?;
        sqlx::query("CREATE TEMPORARY TABLE charge_end_delivery (device_event_id BIGINT UNSIGNED PRIMARY KEY, charge_order_id BIGINT UNSIGNED, payload_json JSON)").execute(&pool).await?;
        // 夹具与 DATETIME(3) 对齐，使结束时刻精确命中最后一行。
        let start = OffsetDateTime::now_utc().replace_nanosecond(0)? - Duration::days(2);
        let until = start + Duration::hours(44);
        let mut insert = sqlx::QueryBuilder::new("INSERT INTO device_event ");
        insert.push_values(1..=258, |mut row, id: u32| {
            let at = if id < 257 {start + Duration::seconds(i64::from(id))} else {until};
            let port = if id == 258 {2} else {1};
            let reading = json!({"Port":port,"ChargedSeconds":(at-start).whole_seconds(),
                "RemainingSecs":0,"RemainingMWh":0,"ChargedMWh":1000*id,"PowerDeciWatts":1000});
            let event = json!({"DeviceID":"board","Type":"heartbeat","ReceivedAt":at.format(&Rfc3339).unwrap(),"ChargingPorts":[reading]});
            row.push_bind(id).push_bind("board").push_bind("heartbeat").push_bind(sql_time(at)).push_bind(Json(event));
        });
        insert.build().execute(&pool).await?;
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await?;
        let url = format!("http://{}", listener.local_addr()?);
        let app = http_api::router(
            pool,
            "fixture".into(),
            Default::default(),
            Default::default(),
            central::Client::new(&url, "fixture")?,
        );
        let server = tokio::spawn(async move { axum::serve(listener, app).await });
        let client = Client::new(&url, "fixture")?;
        let live: Value = Client::json(client.request(Method::POST,&["api","v1","internal","charging-evidence"])
            .json(&json!({"requests":[{"device_id":"board","port_no":1,"started_at":start.format(&Rfc3339)?}],
                "live_until":until.format(&Rfc3339)?,"page_size":2}))).await?;
        let first = &live["evidence"][0];
        assert_eq!(first["complete"], false);
        assert_eq!(first["latest_only"], true);
        assert_eq!(
            first["samples"][0]["ChargingPorts"][0]["ChargedMWh"],
            257000
        );
        assert_eq!(
            first["samples"][0]["ChargingPorts"][0]["ChargedSeconds"],
            44 * 3600
        );

        for (after, count, last, next) in [(0, 256, 256, 256), (256, 1, 257, 0)] {
            let page: Value = Client::json(
                client
                    .request(
                        Method::GET,
                        &["api", "v1", "internal", "devices", "board", "meter-samples"],
                    )
                    .query(&[
                        ("ack_at", start.format(&Rfc3339)?),
                        ("end_at", until.format(&Rfc3339)?),
                        ("end_id", "257".into()),
                        ("after_id", after.to_string()),
                    ]),
            )
            .await?;
            let items = page["items"].as_array().unwrap();
            assert_eq!(items.len(), count);
            assert_eq!(items.last().unwrap()["id"], last);
            assert_eq!(page["next_after_id"], next);
        }
        // 超过默认 2 MiB 的含分段回执仍能从正常冻结入口写入、精确重放。
        let segment = json!({"started_at":"2026-10-01T00:00:00Z","ended_at":"2026-10-01T00:00:15Z","energy_wh":1,"power_w":100,"peak_w":100});
        let payload = json!({"order_no":"A","meter":{"segments":vec![segment;20000]}});
        let encoded = serde_json::to_string(&payload)?;
        assert!(encoded.len() > 2 << 20);
        for frozen in [false, true] {
            let reply: Value = Client::json(
                client
                    .request(
                        Method::POST,
                        &["api", "v1", "internal", "charge-end-deliveries", "freeze"],
                    )
                    .json(&json!({"device_event_id":259,"charge_order_id":1,"payload":encoded})),
            )
            .await?;
            assert_eq!(reply["frozen"], frozen);
            assert_eq!(
                serde_json::from_str::<Value>(reply["payload"].as_str().unwrap())?,
                payload
            );
        }
        server.abort();
        Ok(())
    }
}
