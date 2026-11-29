//! Redis Stream 的长驻复用连接。

use std::time::Duration;

use anyhow::{Context, Result};
use redis::aio::{ConnectionManager, ConnectionManagerConfig};

/// 连接现有 Redis，使用内置的连接重建与有限的单次响应等待时间。
/// 写入返回网络错误时，业务按原事件标识处理未知结果。
pub async fn connect(url: &str) -> Result<ConnectionManager> {
    let client = redis::Client::open(url).map_err(|_| anyhow::anyhow!("Redis URL 配置无效"))?;
    let config = ConnectionManagerConfig::new()
        .set_connection_timeout(Some(Duration::from_secs(2)))
        .set_response_timeout(Some(Duration::from_secs(2)))
        .set_number_of_retries(3);
    client
        .get_connection_manager_with_config(config)
        .await
        .context("连接 Redis 失败")
}

/// 对当前连接发送 PING。克隆句柄共享原连接和重建状态。
pub async fn ping(redis: &ConnectionManager) -> Result<()> {
    let mut connection = redis.clone();
    let reply: String = redis::cmd("PING").query_async(&mut connection).await?;
    anyhow::ensure!(reply == "PONG", "Redis PING 返回异常响应");
    Ok(())
}
