//! Gateway 后台任务状态与待确认命令积压。

use std::{
    collections::BTreeMap,
    future::Future,
    sync::{Arc, Mutex},
    time::Duration,
};

use serde::Serialize;
use sqlx::MySqlPool;
use time::{OffsetDateTime, PrimitiveDateTime};
use tokio::time::{Instant, MissedTickBehavior, interval, timeout};
use tokio_util::sync::CancellationToken;

#[derive(Default)]
pub struct Scanners(Mutex<BTreeMap<&'static str, TaskStatus>>);

#[derive(Clone, Serialize)]
struct TaskStatus {
    #[serde(with = "time::serde::rfc3339")]
    started_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339::option")]
    finished_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339::option")]
    last_success: Option<OffsetDateTime>,
    duration_ms: u64,
    state: &'static str,
}

impl Scanners {
    /// 登记任务当前状态，失败时保留上次成功时间。
    pub async fn run<T, E>(
        &self,
        name: &'static str,
        operation: impl Future<Output = Result<T, E>>,
    ) -> Result<T, E> {
        let clock = Instant::now();
        {
            let mut tasks = self.0.lock().expect("扫描器状态锁未中毒");
            let previous = tasks.get(name);
            let start = TaskStatus {
                started_at: OffsetDateTime::now_utc(),
                finished_at: None,
                last_success: previous.and_then(|task| task.last_success),
                duration_ms: previous.map_or(0, |task| task.duration_ms),
                state: "running",
            };
            tasks.insert(name, start);
        }
        let result = operation.await;
        let mut tasks = self.0.lock().expect("扫描器状态锁未中毒");
        let status = tasks.get_mut(name).expect("任务已登记开始时间");
        let end = OffsetDateTime::now_utc();
        status.finished_at = Some(end);
        status.duration_ms = clock.elapsed().as_millis().try_into().unwrap_or(u64::MAX);
        if result.is_ok() {
            status.state = "ok";
            status.last_success = Some(end);
        } else {
            status.state = "failed";
        }
        result
    }
}

#[derive(Serialize)]
pub struct Diagnostics {
    scanners: BTreeMap<&'static str, TaskStatus>,
    queues: BTreeMap<&'static str, QueueDepth>,
    unavailable: Vec<&'static str>,
}

#[derive(Serialize)]
struct QueueDepth {
    count: i64,
    #[serde(with = "time::serde::rfc3339::option")]
    oldest_at: Option<OffsetDateTime>,
}

/// 两条查询共用一秒预算，各自报告可用性。
pub async fn diagnostics(pool: &MySqlPool, scanners: &Scanners) -> Diagnostics {
    let (starts, stops) = tokio::join!(
        queue(
            pool,
            "SELECT COUNT(*), MIN(sent_at) FROM charge_command WHERE status = 'sent'"
        ),
        queue(
            pool,
            "SELECT COUNT(*), MIN(sent_at) FROM charge_stop_command WHERE status = 'sent'"
        ),
    );
    let mut snapshot = Diagnostics {
        scanners: scanners.0.lock().expect("扫描器状态锁未中毒").clone(),
        queues: BTreeMap::new(),
        unavailable: Vec::new(),
    };
    for (name, depth) in [
        ("start_commands_sent", starts),
        ("stop_commands_unacked", stops),
    ] {
        match depth {
            Some(depth) => {
                snapshot.queues.insert(name, depth);
            }
            None => snapshot.unavailable.push(name),
        }
    }
    snapshot
}

async fn queue(pool: &MySqlPool, query: &'static str) -> Option<QueueDepth> {
    let (count, oldest_at): (i64, Option<PrimitiveDateTime>) = timeout(
        Duration::from_secs(1),
        sqlx::query_as(query).fetch_one(pool),
    )
    .await
    .ok()?
    .ok()?;
    Some(QueueDepth {
        count,
        oldest_at: oldest_at.map(PrimitiveDateTime::assume_utc),
    })
}

/// 启动时及每小时清理同步历史，退出时取消未完成的清理事务。
pub async fn maintain_sync_history(
    pool: MySqlPool,
    scanners: Arc<Scanners>,
    stop: CancellationToken,
) -> anyhow::Result<()> {
    let mut clock = interval(Duration::from_secs(3600));
    clock.set_missed_tick_behavior(MissedTickBehavior::Skip);
    loop {
        tokio::select! {
            biased;
            _ = stop.cancelled() => return Ok(()),
            _ = clock.tick() => {}
        }
        tokio::select! {
            biased;
            _ = stop.cancelled() => return Ok(()),
            result = scanners.run("sync history cleanup", crate::repo::sync_history::purge(&pool)) => {
                if let Err(error) = result {
                    tracing::warn!(%error, "同步退避历史清理失败");
                }
            }
        }
    }
}
