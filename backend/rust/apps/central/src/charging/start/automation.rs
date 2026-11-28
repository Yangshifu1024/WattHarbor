//! 自动分页下发已支付订单，并同步 Gateway 持久化的启动回执。

use std::{
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};

use anyhow::{Context, Result, ensure};
use backend_infra::service_client::Client;
use reqwest::Method;
use serde::Deserialize;
use serde_json::{Value, json};
use sqlx::MySqlPool;
use time::OffsetDateTime;
use tokio::time::{MissedTickBehavior, interval};
use tokio_util::sync::CancellationToken;

use super::{
    repo,
    result::{self, ApplyError, StartResult},
};

/// 每秒按原顺序派发待启动订单、同步结果。游标留在同一实例，失败不会阻碍有效的下一笔。
pub(crate) async fn run(
    pool: MySqlPool,
    gateway: Client,
    ready: Arc<AtomicBool>,
    stop: CancellationToken,
) -> Result<()> {
    let mut cursor = 0;
    let mut clock = interval(Duration::from_secs(1));
    clock.set_missed_tick_behavior(MissedTickBehavior::Skip);
    clock.tick().await;
    loop {
        tokio::select! {
            biased;
            _ = stop.cancelled() => break,
            _ = clock.tick() => {}
        }
        let healthy = tokio::select! {
            biased;
            _ = stop.cancelled() => break,
            healthy = round(&pool, &gateway, &mut cursor) => healthy,
        };
        ready.store(healthy, Ordering::Release);
    }
    ready.store(false, Ordering::Release);
    Ok(())
}

async fn round(pool: &MySqlPool, gateway: &Client, cursor: &mut u64) -> bool {
    let dispatched = dispatch(pool, gateway, cursor).await;
    if let Err(error) = &dispatched {
        tracing::warn!(%error, "待启动订单派发未完成");
    }
    let synchronized = synchronize(pool, gateway).await;
    if let Err(error) = &synchronized {
        tracing::warn!(%error, "启动回执同步未完成");
    }
    dispatched.is_ok() && synchronized.is_ok() && gateway.ready().await.is_ok()
}

#[derive(Deserialize)]
struct Started {
    order_no: String,
    command_id: String,
}

async fn dispatch(pool: &MySqlPool, gateway: &Client, cursor: &mut u64) -> Result<()> {
    let orders = repo::pending(pool, *cursor)
        .await
        .context("读取已支付订单")?;
    if orders.is_empty() {
        *cursor = 0;
        return Ok(());
    }
    let mut previous = *cursor;
    for row in &orders {
        ensure!(
            row.id > previous && !row.order_no.is_empty(),
            "待启动订单游标不一致"
        );
        previous = row.id;
    }
    let mut first = None;
    for row in orders {
        *cursor = row.id;
        let request = gateway
            .request(
                Method::POST,
                &["api", "v1", "internal", "charge-orders", "start"],
            )
            .json(&json!({"order_no":row.order_no}));
        if let Err(error) = Client::json::<Started>(request).await.and_then(|started| {
            ensure!(
                started.order_no == row.order_no && !started.command_id.is_empty(),
                "Gateway 未返回原订单的启动命令"
            );
            Ok(())
        }) {
            first.get_or_insert(error);
        }
    }
    first.map_or(Ok(()), Err)
}

#[derive(Deserialize)]
struct CommandPage {
    items: Vec<Command>,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Command {
    command_id: String,
    charge_order_id: u64,
    order_no: String,
    device_id: String,
    port_no: u8,
    port_id: Option<i64>,
    status: String,
    result_code: Option<i16>,
    #[serde(default, with = "time::serde::rfc3339::option")]
    ack_at: Option<OffsetDateTime>,
}

#[derive(Deserialize)]
struct Compensation {
    accepted: bool,
}

#[derive(Deserialize)]
struct Deferral {
    deferred: bool,
}

impl Command {
    fn outcome(&self) -> Result<StartResult, &'static str> {
        let Some((port_id, result_code, occurred_at)) = self
            .port_id
            .filter(|id| *id > 0)
            .zip(self.result_code.and_then(|code| u8::try_from(code).ok()))
            .zip(self.ack_at)
            .map(|((id, code), at)| (id as u64, code, at))
        else {
            return Err("invalid");
        };
        let success = self.status == "acked";
        if success != (result_code == 0) {
            return Err("invalid");
        }
        if result_code > 3 {
            return Err("unknown");
        }
        let mut request = StartResult {
            command_id: self.command_id.clone(),
            charge_order_id: self.charge_order_id,
            order_no: self.order_no.clone(),
            device_id: self.device_id.clone(),
            port_no: self.port_no,
            port_id,
            result_code,
            success,
            occurred_at,
        };
        if !request.valid_request(&request.order_no) {
            return Err("retry");
        }
        request.convert_time();
        Ok(request)
    }
}

/// 仅在 Central 提交后确认投递。成功起充与订单冲突时请求补偿并保留人工核实。
async fn synchronize(pool: &MySqlPool, gateway: &Client) -> Result<()> {
    let get = gateway.request(Method::GET, &["api", "v1", "internal", "start-results"]);
    let page: CommandPage = Client::json(get).await?;
    ensure!(page.items.len() <= 50, "待同步启动回执超过原有批量");
    let mut reported = Vec::new();
    let mut failed = 0;
    for row in page.items {
        let category = match row.outcome() {
            Ok(result) => match result::apply(pool, &result).await {
                Ok(_) => {
                    reported.push(row.command_id);
                    continue;
                }
                Err(ApplyError::Conflict) if result.success => {
                    let command = gateway
                        .request(
                            Method::POST,
                            &[
                                "api",
                                "v1",
                                "internal",
                                "charge-orders",
                                &result.order_no,
                                "compensate",
                            ],
                        )
                        .json(&json!({"command_id":result.command_id}));
                    match Client::json::<Compensation>(command).await {
                        Ok(Compensation { accepted: true }) => {}
                        _ => tracing::warn!("Gateway 未确认启动补偿"),
                    }
                    "unknown"
                }
                Err(_) => "retry",
            },
            Err(category) => category,
        };
        failed += 1;
        let defer = gateway
            .request(
                Method::POST,
                &["api", "v1", "internal", "sync-deliveries", "defer"],
            )
            .json(&json!({"kind":"start","key":row.command_id,"category":category}));
        match Client::json::<Deferral>(defer).await {
            Ok(Deferral { deferred: true }) => {}
            _ => tracing::warn!("Gateway 未确认启动回执退避"),
        }
    }
    if !reported.is_empty() {
        let mark = gateway
            .request(
                Method::POST,
                &["api", "v1", "internal", "start-results", "mark-reported"],
            )
            .json(&json!({"command_ids":reported}));
        let _: Value = Client::json(mark).await?;
    }
    ensure!(failed == 0, "启动回执批次有 {failed} 条等待重试或核实");
    Ok(())
}
