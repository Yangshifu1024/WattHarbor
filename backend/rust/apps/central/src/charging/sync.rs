//! 自动下发已支付订单，同步 Gateway 持久化的启动和结束回执。

use std::{
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};

use anyhow::Result;
use backend_infra::{diagnostics::Scanners, service_client::Client};
use reqwest::Method;
use serde::Deserialize;
use serde_json::json;
use sqlx::MySqlPool;
use tokio::time::{MissedTickBehavior, interval};
use tokio_util::sync::CancellationToken;

use super::{end, start::automation};

/// 每秒派发待启动订单、同步启动及结束结果。失败不会阻碍有效的下一笔。
pub(crate) async fn run(
    pool: MySqlPool,
    gateway: Client,
    ready: Arc<AtomicBool>,
    scanners: Arc<Scanners>,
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
            healthy = round(&pool, &gateway, &mut cursor, &scanners) => healthy,
        };
        ready.store(healthy, Ordering::Release);
    }
    ready.store(false, Ordering::Release);
    Ok(())
}

async fn round(pool: &MySqlPool, gateway: &Client, cursor: &mut u64, scanners: &Scanners) -> bool {
    let dispatched = scanners
        .run(
            "paid charge starts",
            automation::dispatch(pool, gateway, cursor),
        )
        .await;
    if let Err(error) = &dispatched {
        tracing::warn!(%error, "待启动订单派发未完成");
    }
    let synchronized = scanners
        .run(
            "charge start results",
            automation::synchronize(pool, gateway),
        )
        .await;
    if let Err(error) = &synchronized {
        tracing::warn!(%error, "启动回执同步未完成");
    }
    let ended = scanners
        .run(
            "charge end results",
            end::delivery::synchronize(pool, gateway),
        )
        .await;
    if let Err(error) = &ended {
        tracing::warn!(%error, "结束回执同步未完成");
    }
    dispatched.is_ok() && synchronized.is_ok() && ended.is_ok() && gateway.ready().await.is_ok()
}

#[derive(Deserialize)]
struct Deferral {
    deferred: bool,
}

pub(super) async fn defer(gateway: &Client, kind: &str, key: &str, category: &str) {
    let request = gateway
        .request(
            Method::POST,
            &["api", "v1", "internal", "sync-deliveries", "defer"],
        )
        .json(&json!({"kind":kind,"key":key,"category":category}));
    match Client::json::<Deferral>(request).await {
        Ok(Deferral { deferred: true }) => {}
        _ => tracing::warn!(kind, category, "Gateway 未确认回执退避"),
    }
}
