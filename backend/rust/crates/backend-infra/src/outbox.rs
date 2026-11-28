//! 在原表上领取到期事件并按 Go Stream 契约发布。

use std::{sync::Arc, time::Duration};

use anyhow::{Context, Result};
use redis::aio::ConnectionManager;
use sqlx::{AssertSqlSafe, MySqlPool};
use tokio::time::{MissedTickBehavior, interval, timeout};
use tokio_util::sync::CancellationToken;

use crate::{diagnostics::Scanners, mysql::begin_read_committed};

/// 保留 Go 发布器的最大批量和单条 Redis 响应上限。
const BATCH_SIZE: u32 = 100;
const SEND_TIMEOUT: Duration = Duration::from_secs(3);

/// 各表和来源为固定映射；部署仅指定 Redis 连接，不提供任意表名。
#[derive(Clone, Copy)]
pub enum Queue {
    Gateway,
    GatewayUnified,
    User,
    Admin,
}

impl Queue {
    pub fn table(self) -> &'static str {
        match self {
            Self::Gateway | Self::User => "event_outbox",
            Self::GatewayUnified => "gateway_event_outbox",
            Self::Admin => "admin_event_outbox",
        }
    }

    fn source(self) -> &'static str {
        match self {
            Self::Gateway | Self::GatewayUnified => "gateway",
            Self::User => "user",
            Self::Admin => "admin",
        }
    }

    fn scanner(self) -> &'static str {
        match self {
            Self::Gateway | Self::GatewayUnified => "outbox gateway",
            Self::User => "outbox user",
            Self::Admin => "outbox admin",
        }
    }

    /// 确认已应用对应队列的迁移，启动时无须领取或写入事件。
    pub async fn validate(self, pool: &MySqlPool) -> Result<()> {
        let table = self.table();
        sqlx::query(AssertSqlSafe(format!(
            "SELECT event_id, stream, envelope_json, status, scheduled_at FROM {table} LIMIT 0"
        )))
        .execute(pool)
        .await
        .with_context(|| format!("核对 {table} Outbox 表"))?;
        Ok(())
    }
}

/// 每秒领取到期事件。退出时停止领取，已取得 Redis 应答的写入由当前事务结清。
pub async fn run(
    pool: MySqlPool,
    queue: Queue,
    mut stream: ConnectionManager,
    scanners: Arc<Scanners>,
    stop: CancellationToken,
) -> Result<()> {
    let mut clock = interval(Duration::from_secs(1));
    clock.set_missed_tick_behavior(MissedTickBehavior::Skip);
    loop {
        tokio::select! {
            biased;
            _ = stop.cancelled() => return Ok(()),
            _ = clock.tick() => if let Err(error) = scanners.run(queue.scanner(),publish_batch(&pool, queue, &mut stream, &stop)).await {
                tracing::warn!(%error, source = queue.source(), "Outbox 发布事务失败");
            },
        }
    }
}

/// 按 ID 领取未锁定记录，行锁持续到 Redis 发布和 MySQL 提交完成。
/// Redis 收到但 MySQL 未提交时重试沿用原 event_id，下游按该 ID 去重。
async fn publish_batch(
    pool: &MySqlPool,
    queue: Queue,
    stream: &mut ConnectionManager,
    stop: &CancellationToken,
) -> Result<()> {
    let mut tx = begin_read_committed(pool)
        .await
        .context("启动 Outbox 发布事务")?;
    let table = queue.table();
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
            .arg(queue.source())
            .arg("payload")
            .arg(payload);
        match timeout(SEND_TIMEOUT, command.query_async::<String>(stream)).await {
            Ok(Ok(_)) => {
                sqlx::query(AssertSqlSafe(format!("UPDATE {table} SET status = 'published', published_at = UTC_TIMESTAMP(3), last_error = NULL WHERE id = ?")))
                    .bind(id).execute(&mut *tx).await.context("标记 Outbox 已发布")?;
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
                ))).bind(last_error).bind(backoff).bind(id).execute(&mut *tx).await.context("记录 Outbox 发布退避")?;
            }
        }
    }
    tx.commit().await.context("提交Outbox 发布事务")
}
