//! 从 Gateway 读取已持久化故障，中央提交后确认，再按当前故障水印检查恢复。

mod repo;

use std::{collections::HashSet, sync::Arc, time::Duration};

use anyhow::{Context, Result, ensure};
use axum::{
    Extension, Router, extract::State, http::StatusCode, middleware, response::Response,
    routing::post,
};
use backend_infra::{
    diagnostics::Scanners,
    http::{RequestId, authenticate, respond, token_digest},
    service_client::Client,
};
use base64::{Engine, engine::general_purpose::STANDARD};
use reqwest::Method;
use serde::Deserialize;
use serde_json::json;
use sqlx::MySqlPool;
use time::{OffsetDateTime, UtcOffset};
use tokio::time::{MissedTickBehavior, interval, timeout};
use tokio_util::sync::CancellationToken;

#[derive(Clone)]
pub(crate) struct Sync {
    central: MySqlPool,
    gateway: Option<Client>,
}

#[derive(Deserialize)]
struct Batch {
    reports: Option<Vec<Report>>,
}

#[derive(Deserialize)]
struct Report {
    id: u64,
    event_key: String,
    device_id: String,
    #[serde(with = "time::serde::rfc3339")]
    received_at: OffsetDateTime,
    payload: String,
}

#[derive(Deserialize)]
struct Marked {
    marked: usize,
}

#[derive(Deserialize)]
struct Heartbeat {
    found: bool,
    #[serde(default, with = "time::serde::rfc3339::option")]
    after_received_at: Option<OffsetDateTime>,
    #[serde(default, with = "time::serde::rfc3339::option")]
    received_at: Option<OffsetDateTime>,
    payload: Option<String>,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Event {
    protocol: String,
    #[serde(rename = "DeviceID")]
    device: String,
    #[serde(rename = "Type")]
    kind: String,
    #[serde(with = "time::serde::rfc3339")]
    received_at: OffsetDateTime,
    #[serde(default)]
    port: u8,
    #[serde(default)]
    fault_code: u8,
    device_status: Option<u8>,
    port_states: Option<PortStates>,
}

#[derive(Deserialize)]
#[serde(untagged)]
enum PortStates {
    Bytes(String),
    Legacy(Vec<u8>),
}

impl Event {
    fn validate(&self, kind: &str, device: &str, at: OffsetDateTime) -> Result<()> {
        ensure!(
            self.protocol == "dc589"
                && self.kind == kind
                && self.device == device
                && at != crate::charging::go_zero_time()
                && self.received_at != crate::charging::go_zero_time()
                && (self.received_at - at).abs() < time::Duration::milliseconds(1),
            "设备告警证据身份或时间不一致",
        );
        Ok(())
    }
}

impl Sync {
    pub(crate) fn new(central: MySqlPool, gateway: Option<Client>) -> Self {
        Self { central, gateway }
    }

    pub(crate) fn router(&self, token: &str) -> Router {
        Router::new()
            .route("/api/v1/internal/device-alerts/sync", post(trigger))
            .route_layer(middleware::from_fn_with_state(
                token_digest(token),
                authenticate,
            ))
            .with_state(self.clone())
    }

    pub(crate) async fn run(self, scanners: Arc<Scanners>, stop: CancellationToken) -> Result<()> {
        let mut timer = interval(Duration::from_secs(1));
        timer.set_missed_tick_behavior(MissedTickBehavior::Skip);
        loop {
            tokio::select! {
                biased;
                _ = stop.cancelled() => return Ok(()),
                _ = timer.tick() => {}
            }
            tokio::select! {
                biased;
                _ = stop.cancelled() => return Ok(()),
                result = scanners.run("device alerts", async { self.batch().await.1 }) => {
                    if let Err(cause) = result {
                        tracing::warn!(%cause, "设备告警同步未完成");
                    }
                }
            }
        }
    }

    async fn batch(&self) -> (usize, Result<()>) {
        let mut raised = 0;
        let result = timeout(Duration::from_secs(25), self.sweep(&mut raised))
            .await
            .unwrap_or_else(|_| Err(anyhow::anyhow!("设备告警扫描超时")));
        (raised, result)
    }

    async fn sweep(&self, raised: &mut usize) -> Result<()> {
        let gateway = self.gateway.as_ref().context("设备告警 Gateway 未配置")?;
        let request = gateway.request(Method::GET, &["api", "v1", "internal", "device-faults"]);
        let response = Client::send(request).await?;
        let page: Batch = Client::bounded_json(response, StatusCode::OK, 2 << 20).await?;
        let reports = page.reports.unwrap_or_default();
        let mut seen = HashSet::new();
        ensure!(
            reports.len() <= 100 && reports.iter().all(|report| seen.insert(report.id)),
            "故障摘要批次数量或事件主键无效"
        );
        let mut processed = Vec::new();
        let mut first_error = None;
        for report in reports {
            match self.record(gateway, &report).await {
                Ok(created) => {
                    *raised += usize::from(created);
                    processed.push(report.id);
                }
                Err(cause) => {
                    first_error.get_or_insert(cause);
                }
            }
        }
        if !processed.is_empty()
            && let Err(cause) = mark(gateway, &processed).await
        {
            first_error.get_or_insert(cause);
        }
        if let Err(cause) = self.recover(gateway).await {
            first_error.get_or_insert(cause);
        }
        first_error.map_or(Ok(()), Err)
    }

    async fn record(&self, gateway: &Client, report: &Report) -> Result<bool> {
        ensure!(
            report.id != 0
                && (1..=64).contains(&report.event_key.len())
                && (1..=64).contains(&report.device_id.len()),
            "故障报告身份无效"
        );
        let event: Event = serde_json::from_str(&report.payload).context("故障报告无法解码")?;
        event.validate("fault", &report.device_id, report.received_at)?;
        if event.fault_code == 0 {
            return Ok(false);
        }
        let (metric, severity, note) =
            protocol_dc589::alert_description(event.port, event.fault_code);
        // 与现有 Go 同用设备告警范围锁。首次空区间由 InnoDB 间隙锁保护。
        let mut tx = self
            .central
            .begin_with("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ; START TRANSACTION")
            .await?;
        if let Some(previous) = repo::latest(&mut tx, &report.device_id, &metric).await? {
            if previous.event_id.as_deref() == Some(&report.event_key)
                || report.received_at < previous.created_at
                || previous
                    .resolved_at
                    .is_some_and(|resolved| report.received_at <= resolved)
            {
                return Ok(false);
            }
            let key = previous
                .event_id
                .as_deref()
                .context("旧告警缺少故障事件键")?;
            let latest = heartbeat(gateway, &previous.device_id, key)
                .await?
                .after_received_at
                .context("旧告警缺少接收时间证据")?;
            if report.received_at <= latest {
                return Ok(false);
            }
            if matches!(previous.status.as_str(), "active" | "acknowledged") {
                repo::advance(&mut tx, &previous, &report.event_key, event.fault_code).await?;
                tx.commit().await?;
                return Ok(false);
            }
        }
        let at = report
            .received_at
            .checked_to_offset(UtcOffset::UTC)
            .context("故障时间超出 UTC 范围")?;
        repo::insert(
            &mut tx,
            report,
            at,
            &metric,
            severity,
            &note,
            event.fault_code,
        )
        .await?;
        tx.commit().await?;
        Ok(true)
    }

    async fn recover(&self, gateway: &Client) -> Result<()> {
        let mut first_error = None;
        for alert in repo::recoverable(&self.central).await? {
            if let Err(cause) = self.recover_one(gateway, &alert).await {
                first_error.get_or_insert(cause);
            }
        }
        first_error.map_or(Ok(()), Err)
    }

    async fn recover_one(&self, gateway: &Client, alert: &repo::Alert) -> Result<()> {
        // 只有已持久化的设备事件键可建立水印，历史配置告警继续保留。
        let Some(key) = alert.event_id.as_deref().filter(|key| !key.is_empty()) else {
            return Ok(());
        };
        let hb = heartbeat(gateway, &alert.device_id, key).await?;
        if !hb.found {
            return Ok(());
        }
        let (after, at, payload) = (
            hb.after_received_at.context("缺少故障水印")?,
            hb.received_at.context("缺少恢复心跳时间")?,
            hb.payload.context("缺少恢复心跳内容")?,
        );
        ensure!(at > after, "恢复心跳早于故障水印");
        let event: Event = serde_json::from_str(&payload).context("恢复心跳无法解码")?;
        event.validate("heartbeat", &alert.device_id, at)?;
        if matches!(
            alert.metric.as_str(),
            "smoke" | "high_temperature" | "device_fault"
        ) {
            ensure!(event.device_status.is_some(), "恢复心跳缺少整机状态");
        }
        let ports = match event.port_states {
            Some(PortStates::Bytes(text)) => {
                STANDARD.decode(text).context("恢复心跳端口状态编码无效")?
            }
            Some(PortStates::Legacy(values)) => values,
            None => return Ok(()),
        };
        if protocol_dc589::alert_recovered(&alert.metric, event.device_status, &ports) {
            repo::resolve(&self.central, alert, key, at).await?;
        }
        Ok(())
    }
}

async fn mark(gateway: &Client, processed: &[u64]) -> Result<()> {
    let request = gateway
        .request(
            Method::POST,
            &["api", "v1", "internal", "device-faults", "mark-processed"],
        )
        .json(&json!({"ids":processed}));
    let response = Client::send(request).await?;
    let mark: Marked = Client::bounded_json(response, StatusCode::OK, 32 << 10).await?;
    ensure!(
        mark.marked <= processed.len(),
        "Gateway 返回超出范围的故障确认数"
    );
    Ok(())
}

async fn heartbeat(gateway: &Client, device: &str, key: &str) -> Result<Heartbeat> {
    let request = gateway
        .request(
            Method::GET,
            &[
                "api",
                "v1",
                "internal",
                "devices",
                device,
                "latest-heartbeat",
            ],
        )
        .query(&[("after_key", key)]);
    let response = Client::send(request).await?;
    Client::bounded_json(response, StatusCode::OK, 64 << 10).await
}

async fn trigger(State(sync): State<Sync>, Extension(id): Extension<RequestId>) -> Response {
    let (raised, result) = sync.batch().await;
    let reply = json!({"raised":raised});
    match result {
        Ok(()) => respond(&id, StatusCode::OK, 0, "ok", reply),
        Err(cause) => {
            tracing::warn!(%cause,"设备告警同步未完成");
            respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "device alert sync incomplete; retry scheduled",
                reply,
            )
        }
    }
}
