//! 依照现有发布契约将设备 Outbox 交付到 Redis Stream。

use std::time::Duration;

use anyhow::{Context, Result};
use redis::aio::ConnectionManager;
use sqlx::{AssertSqlSafe, MySqlPool};
use tokio::time::{MissedTickBehavior, interval, timeout};
use tokio_util::sync::CancellationToken;

/// 保留 Go 发布器的最大批量和单条 Redis 响应上限。
const BATCH_SIZE: u32 = 100;
const SEND_TIMEOUT: Duration = Duration::from_secs(3);

/// 单库中中央事件与设备事件各有独立 Outbox。
#[derive(Clone, Copy)]
pub enum Table {
    Dedicated,
    Unified,
}

impl Table {
    pub fn name(self) -> &'static str {
        match self {
            Self::Dedicated => "event_outbox",
            Self::Unified => "gateway_event_outbox",
        }
    }

    /// 绑定 TCP 前核对设备表和实际 Outbox 分布，避免误向单库的中央 Outbox 写入。
    pub async fn validate(self, pool: &MySqlPool) -> Result<()> {
        let separate: i64 = sqlx::query_scalar(
            "SELECT CAST(EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema = DATABASE() \
             AND table_name = 'gateway_event_outbox') AS SIGNED)",
        ).fetch_one(pool).await?;
        anyhow::ensure!(
            (separate != 0) == matches!(self, Self::Unified),
            "APP_UNIFIED_DATABASE 与设备 Outbox 布局不符"
        );
        let table = self.name();
        sqlx::query(AssertSqlSafe(format!("SELECT o.event_id, e.event_key FROM {table} o JOIN device_event e ON e.event_key = o.event_id LIMIT 0")))
            .execute(pool)
            .await
            .context("核对设备 Outbox 表")?;
        Ok(())
    }
}

/// 每秒领取到期事件。退出时停止领取，已取得 Redis 应答的写入由当前事务结清。
pub async fn run(
    pool: MySqlPool,
    table: Table,
    mut stream: ConnectionManager,
    stop: CancellationToken,
) -> Result<()> {
    let mut clock = interval(Duration::from_secs(1));
    clock.set_missed_tick_behavior(MissedTickBehavior::Skip);
    loop {
        tokio::select! {
            biased;
            _ = stop.cancelled() => return Ok(()),
            _ = clock.tick() => if let Err(error) = publish_batch(&pool, table, &mut stream, &stop).await {
                tracing::warn!(%error, "设备 Outbox 发布事务失败");
            },
        }
    }
}

/// 按 ID 领取未锁定记录，行锁持续到 Redis 发布和 MySQL 提交完成。
/// Redis 收到但 MySQL 未提交时重试沿用原 event_id，下游按该 ID 去重。
async fn publish_batch(
    pool: &MySqlPool,
    table: Table,
    stream: &mut ConnectionManager,
    stop: &CancellationToken,
) -> Result<()> {
    let mut tx = pool.begin().await.context("启动设备 Outbox 发布事务")?;
    let table = table.name();
    let rows: Vec<(u64, String, String, String, u32)> = sqlx::query_as(AssertSqlSafe(format!(
        "SELECT id, event_id, stream, CAST(envelope_json AS CHAR), retry_count FROM {table} \
         WHERE status IN ('pending', 'failed') AND scheduled_at <= UTC_TIMESTAMP(3) \
         ORDER BY id LIMIT ? FOR UPDATE SKIP LOCKED"
    )))
    .bind(BATCH_SIZE)
    .fetch_all(&mut *tx)
    .await
    .context("领取待发布事件")?;
    for (id, event, target, payload, retries) in rows {
        if stop.is_cancelled() {
            break;
        }
        let mut command = redis::cmd("XADD");
        command
            .arg(target)
            .arg("*")
            .arg("event_id")
            .arg(event)
            .arg("source")
            .arg("gateway")
            .arg("payload")
            .arg(payload);
        match timeout(SEND_TIMEOUT, command.query_async::<String>(stream)).await {
            Ok(Ok(_)) => {
                sqlx::query(AssertSqlSafe(format!("UPDATE {table} SET status = 'published', published_at = UTC_TIMESTAMP(3), last_error = NULL WHERE id = ?")))
                    .bind(id).execute(&mut *tx).await.context("标记设备 Outbox 已发布")?;
            }
            response => {
                let last_error = match response {
                    Ok(Err(error)) if !error.is_io_error() && !error.is_timeout() => {
                        "Redis 拒绝写入 Stream"
                    }
                    _ => "Redis Stream 写入超时或连接中断",
                };
                let backoff = 1_u32 << retries.min(8);
                sqlx::query(AssertSqlSafe(format!(
                    "UPDATE {table} SET status = 'failed', retry_count = retry_count + 1, last_error = ?, \
                     scheduled_at = TIMESTAMPADD(SECOND, ?, UTC_TIMESTAMP(3)) WHERE id = ?"
                ))).bind(last_error).bind(backoff).bind(id).execute(&mut *tx).await.context("记录设备 Outbox 发布退避")?;
            }
        }
    }
    tx.commit().await.context("提交设备 Outbox 发布事务")
}
