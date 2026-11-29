//! Central 应用入口。

mod admin;
mod announcements;
mod audit;
mod card;
mod charging;
mod database_time;
mod dev_seed;
mod device_alerts;
mod device_summaries;
mod discovery;
mod faults;
mod feedback;
mod jwt;
mod marketing;
mod migrations;
mod operations;
mod outbox;
mod paging;
mod payment_channel;
mod payments;
mod refunds;
mod schedule;
mod scope;
mod server;
mod session;
mod snowflake;
mod stations;
#[cfg(test)]
mod test_db;
mod user;
mod wallet;
mod web;
mod web_url;

use std::path::PathBuf;

use anyhow::Result;
use clap::{Parser, Subcommand};

/// WattHarbor 中央业务应用。
#[derive(Parser)]
#[command(version)]
struct Cli {
    #[command(subcommand)]
    command: Command,
}

#[derive(Subcommand)]
enum Command {
    /// 启动 Central 的公开和内网 HTTP 入口。
    Serve(Box<server::Config>),
    /// 用现有 Goose 版本记录执行 MySQL 迁移。
    Migrate {
        /// 默认迁移开发环境的三个数据库，单库部署指定 unified。
        #[arg(long, value_enum, default_value = "all")]
        schema: migrations::Selection,
        /// 用于验证 MySQL 服务证书的 CA 文件。
        #[arg(long, env = "MYSQL_CA_PATH")]
        mysql_ca: PathBuf,
    },
    /// 创建或清理本地开发示例。
    DevSeed(dev_seed::Config),
}

#[tokio::main]
async fn main() -> Result<()> {
    match Cli::parse().command {
        Command::Serve(config) => server::run(*config, time::OffsetDateTime::now_utc).await,
        Command::Migrate { schema, mysql_ca } => migrations::run(schema, &mysql_ca).await,
        Command::DevSeed(config) => dev_seed::run(config).await,
    }
}

#[cfg(test)]
mod tests {
    use clap::{CommandFactory, Parser};

    /// 长订单脚本单独启动此服务并用 SIGTERM 关闭；手动和后台停机扫描共用夹具时钟。
    #[tokio::test]
    #[ignore = "长订单脚本启动的 Central 测试进程"]
    async fn serve_long_order_fixture() -> anyhow::Result<()> {
        let timestamp = std::env::var("TEST_LONG_ORDER_SCAN_UNIX")?.parse()?;
        let scan_at = time::OffsetDateTime::from_unix_timestamp(timestamp)?;
        let super::Command::Serve(config) =
            super::Cli::try_parse_from(["central", "serve"])?.command
        else {
            unreachable!()
        };
        super::server::run(*config, move || scan_at).await
    }

    #[test]
    fn cli_groups_and_flags_are_unique() {
        super::Cli::command().debug_assert();
    }

    #[test]
    fn simulation_accepts_empty_optional_merchant_key() {
        super::Cli::try_parse_from([
            "central",
            "serve",
            "--database-url",
            "mysql://localhost/central_db",
            "--redis-url",
            "redis://localhost",
            "--mysql-ca",
            "ca.pem",
            "--jwt-secret",
            "fixture-session-secret-at-least-32-bytes",
            "--service-token",
            "fixture-token",
            "--payment-mode",
            "simulation",
            "--private-key",
            "",
        ])
        .unwrap();
    }
}
