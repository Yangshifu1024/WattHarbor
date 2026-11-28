//! 充电命令持久化及协议下发。

mod compensation;
mod start;
mod stop;

use std::{sync::Arc, time::Duration};

use sqlx::MySqlPool;
use tokio::time::{MissedTickBehavior, interval};
use tokio_util::sync::CancellationToken;

use crate::{device::Registry, ops::Scanners};

pub use compensation::request as compensate_start;
pub use start::{AuthorizedStart, start};
pub use stop::request as request_stop;

#[derive(Debug, thiserror::Error)]
pub enum CommandError {
    #[error("命令授权或端口占用冲突")]
    Conflict,
    #[error("存储命令失败")]
    Storage(#[from] sqlx::Error),
    #[error("命令依赖调用失败")]
    Dependency(#[from] anyhow::Error),
}

/// 每五秒先恢复启动补偿，再恢复用户停机。单批失败不阻止后续处理。
pub async fn retry_stops(
    pool: MySqlPool,
    registry: Arc<Registry>,
    scanners: Arc<Scanners>,
    cancel: CancellationToken,
) -> anyhow::Result<()> {
    let mut clock = interval(Duration::from_secs(5));
    clock.set_missed_tick_behavior(MissedTickBehavior::Skip);
    clock.tick().await;
    loop {
        tokio::select! {
            biased;
            _ = cancel.cancelled() => return Ok(()),
            _ = clock.tick() => {
                if let Err(error) = scanners.run("compensation stop retry", compensation::retry_batch(&pool, &registry, &cancel)).await {
                    tracing::warn!(%error, "补偿任务查询失败");
                }
                if !cancel.is_cancelled() && let Err(error) = scanners.run("user stop retry", stop::retry_batch(&pool, &registry, &cancel)).await {
                    tracing::warn!(%error, "用户停机重试查询失败");
                }
            }
        }
    }
}
