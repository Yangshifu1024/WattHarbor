//! 在经身份验证的 TLS 上连接 MySQL，并初始化连接池会话。

use std::{path::Path, time::Duration};

use anyhow::{Context, Result, ensure};
use sqlx::{
    Connection, MySql, MySqlPool, Transaction,
    mysql::{MySqlConnectOptions, MySqlPoolOptions, MySqlSslMode},
};

/// 池内每个新连接采用的事务隔离级别。
#[derive(Clone, Copy)]
pub enum Isolation {
    /// 常规事务使用 `REPEATABLE READ`。
    RepeatableRead,
    /// 设备事件及业务重放使用 `READ COMMITTED`。
    ReadCommitted,
}

/// MySQL 池的连接预算。多个用途的池由调用方分配预算后分别创建。
#[derive(Clone, Copy)]
pub struct PoolLimits {
    /// 池的连接上限，必须为正。
    pub max_connections: u32,
    /// 单个连接的最长生命周期。`None` 表示不限。
    pub max_lifetime: Option<Duration>,
    /// 空闲连接的最长保留时间。`None` 表示不限。
    pub idle_timeout: Option<Duration>,
}

impl Default for PoolLimits {
    fn default() -> Self {
        Self {
            max_connections: 20,
            max_lifetime: Some(Duration::from_secs(30 * 60)),
            idle_timeout: Some(Duration::from_secs(5 * 60)),
        }
    }
}

/// 验证服务证书的 CA 与主机名，建立并检查至少一条 MySQL 连接。
/// 无论 URL 中指定何种 TLS 参数，均由调用方传入的 CA 启用 `VerifyIdentity`。
pub async fn connect(
    url: &str,
    ca: &Path,
    limits: PoolLimits,
    isolation: Isolation,
) -> Result<MySqlPool> {
    ensure!(!ca.as_os_str().is_empty(), "必须提供 MySQL CA 文件");
    ensure!(limits.max_connections > 0, "MySQL 池连接上限必须为正");
    let options = url
        .parse::<MySqlConnectOptions>()
        .map_err(|_| anyhow::anyhow!("MySQL URL 配置无效"))?
        .ssl_mode(MySqlSslMode::VerifyIdentity)
        .ssl_ca(ca)
        // 沿用 Go MySQL 驱动默认语义，UPDATE 返回实际变更行数。
        .found_rows(false);
    let setup = match isolation {
        Isolation::RepeatableRead => {
            "SET SESSION time_zone = '+00:00', SESSION transaction_isolation = 'REPEATABLE-READ'"
        }
        Isolation::ReadCommitted => {
            "SET SESSION time_zone = '+00:00', SESSION transaction_isolation = 'READ-COMMITTED'"
        }
    };
    MySqlPoolOptions::new()
        .max_connections(limits.max_connections)
        .acquire_timeout(Duration::from_secs(5))
        .max_lifetime(limits.max_lifetime)
        .idle_timeout(limits.idle_timeout)
        // 连接重建时同样设置 UTC 和隔离级别，避免取决于服务器会话默认值。
        .after_connect(move |connection, _| {
            Box::pin(async move {
                sqlx::query(setup).execute(connection).await?;
                Ok(())
            })
        })
        .connect_with(options)
        .await
        .context("连接 MySQL 失败")
}

/// 从池借用一条连接进行实际探测。调用方可按就绪接口预算限制总耗时。
pub async fn ping(pool: &MySqlPool) -> Result<()> {
    pool.acquire()
        .await?
        .ping()
        .await
        .context("MySQL PING 失败")
}

/// 只为本次事务切换隔离级别，下一事务继续使用连接池的默认隔离级别。
pub async fn begin_read_committed(
    pool: &MySqlPool,
) -> Result<Transaction<'static, MySql>, sqlx::Error> {
    pool.begin_with("SET TRANSACTION ISOLATION LEVEL READ COMMITTED; START TRANSACTION")
        .await
}
