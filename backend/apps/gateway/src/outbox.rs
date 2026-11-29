//! 依照现有发布契约将设备 Outbox 交付到 Redis Stream。

use std::sync::Arc;

use anyhow::{Context, Result};
use backend_infra::{
    diagnostics::Scanners,
    outbox::{self, Queue},
};
use redis::aio::ConnectionManager;
use sqlx::{AssertSqlSafe, MySqlPool};
use tokio_util::sync::CancellationToken;

/// 单库中中央事件与设备事件各有独立 Outbox。
#[derive(Clone, Copy)]
pub enum Table {
    Dedicated,
    Unified,
}

impl Table {
    pub fn name(self) -> &'static str {
        self.queue().table()
    }

    fn queue(self) -> Queue {
        match self {
            Self::Dedicated => Queue::Gateway,
            Self::Unified => Queue::GatewayUnified,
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

/// 使用共享发布事务，设备事件在单库和独立库中保持相同来源。
pub async fn run(
    pool: MySqlPool,
    table: Table,
    stream: ConnectionManager,
    scanners: Arc<Scanners>,
    stop: CancellationToken,
) -> Result<()> {
    outbox::run(pool, table.queue(), stream, scanners, stop).await
}
