//! Gateway 后台任务状态与待确认命令积压。

use std::{sync::Arc, time::Duration};

pub use backend_infra::diagnostics::Scanners;
use backend_infra::diagnostics::{Snapshot, queue};
use sqlx::MySqlPool;
use tokio::time::{Instant, MissedTickBehavior, interval};
use tokio_util::sync::CancellationToken;

/// 两条查询共用一秒预算，各自报告可用性。
pub async fn diagnostics(pool: &MySqlPool, scanners: &Scanners) -> Snapshot {
    let deadline = Instant::now() + Duration::from_secs(1);
    let (starts, stops) = tokio::join!(
        queue(
            pool,
            "SELECT COUNT(*), MIN(sent_at) FROM charge_command WHERE status = 'sent'",
            deadline
        ),
        queue(
            pool,
            "SELECT COUNT(*), MIN(sent_at) FROM charge_stop_command WHERE status = 'sent'",
            deadline
        ),
    );
    let mut snapshot = Snapshot {
        scanners: scanners.snapshot(),
        ..Default::default()
    };
    snapshot.record_queue("start_commands_sent", starts);
    snapshot.record_queue("stop_commands_unacked", stops);
    snapshot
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
