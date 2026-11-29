//! 使用单个 MySQL 会话，临时表随测试连接释放。
use backend_infra::mysql::{self, Isolation, PoolLimits};
use std::path::Path;

pub(crate) async fn single_connection() -> anyhow::Result<sqlx::MySqlPool> {
    mysql::connect(
        &std::env::var("TEST_MYSQL_URL")?,
        Path::new(&std::env::var("MYSQL_CA_PATH")?),
        PoolLimits {
            max_connections: 1,
            ..Default::default()
        },
        Isolation::ReadCommitted,
    )
    .await
}
