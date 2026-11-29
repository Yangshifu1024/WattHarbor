//! 独立 Gateway 入口，装配设备监听、存储和内部健康接口。

mod central;
mod commands;
mod device;
mod http_api;
mod ops;
mod outbox;
mod repo;

use std::{net::SocketAddr, path::PathBuf, sync::Arc, time::Duration};

use anyhow::{Context, Result};
use axum::{Extension, Router, extract::State, http::StatusCode, middleware, routing::get};
use backend_infra::{metrics::Metrics, mysql, redis_stream};
use clap::Parser;
use redis::aio::ConnectionManager;
use sqlx::MySqlPool;
use tokio::{net::TcpListener, task::JoinSet, time::timeout};
use tokio_util::sync::CancellationToken;

/// DC589 设备接入网关。
#[derive(Parser)]
#[command(version)]
struct Config {
    /// DC589 设备 TCP 监听地址。
    #[arg(long, env = "DC589_ADDR", default_value = "0.0.0.0:9100", value_parser = listener_addr)]
    dc589_addr: SocketAddr,
    /// 受控内网的 HTTP 监听地址。
    #[arg(long, env = "GATEWAY_INTERNAL_ADDR", default_value = "127.0.0.1:8082", value_parser = listener_addr)]
    http_addr: SocketAddr,
    /// 设备 TCP 并发连接数上限。
    #[arg(long, env = "DEVICE_MAX_CONNECTIONS", default_value_t = 10000, value_parser = clap::value_parser!(u32).range(1..))]
    device_max_connections: u32,
    /// Gateway 数据库连接地址，包含访问凭据。
    #[arg(
        long,
        env = "DATABASE_URL_GATEWAY",
        hide = true,
        hide_env_values = true
    )]
    database_url: String,
    /// 单库部署将设备事件写入 gateway_event_outbox。
    #[arg(long, env = "APP_UNIFIED_DATABASE", default_value_t = false, action = clap::ArgAction::Set, value_parser = clap::builder::BoolishValueParser::new())]
    unified_database: bool,
    /// MySQL 服务端证书的受信 CA 文件。
    #[arg(long, env = "MYSQL_CA_PATH")]
    mysql_ca: PathBuf,
    /// Gateway 设备记录池的最大连接数。
    #[arg(long, env = "DB_MAX_OPEN_CONNS", default_value_t = 20, value_parser = clap::value_parser!(u32).range(1..))]
    db_max_open_conns: u32,
    /// 设备事件使用的 Redis Stream 地址。
    #[arg(long, env = "REDIS_STREAM_URL", hide = true, hide_env_values = true)]
    redis_url: String,
    /// 受控内网的服务令牌，与 Go Central 的服务配置共用。
    #[arg(long, env = "SERVICE_TOKEN", hide = true, hide_env_values = true, value_parser = clap::builder::NonEmptyStringValueParser::new())]
    service_token: String,
    /// Central 授权接口的受控内网 HTTP(S) 根地址。
    #[arg(
        long,
        env = "CENTRAL_INTERNAL_URL",
        default_value = "http://127.0.0.1:8081"
    )]
    central_internal_url: String,
}

/// 接受完整 SocketAddr 及现有部署格式 `:port`。
fn listener_addr(value: &str) -> Result<SocketAddr, std::net::AddrParseError> {
    if value.starts_with(':') {
        return format!("0.0.0.0{value}").parse();
    }
    value.parse()
}

/// 就绪探测共享连接池，停机取消后立即拒绝就绪。
#[derive(Clone)]
struct Health {
    mysql: MySqlPool,
    redis: ConnectionManager,
    stop: CancellationToken,
    connections: Arc<device::ConnectionLimit>,
}

/// 同一截止时间内并行探测本地依赖，接口避免返回内部错误详情。
async fn ready(State(health): State<Health>) -> StatusCode {
    tokio::select! {
        biased;
        _ = health.stop.cancelled() => StatusCode::SERVICE_UNAVAILABLE,
        result = timeout(Duration::from_secs(2), async {
            tokio::try_join!(mysql::ping(&health.mysql), redis_stream::ping(&health.redis))
        }) => match result {
            Ok(Ok(_)) => StatusCode::OK,
            _ => StatusCode::SERVICE_UNAVAILABLE,
        },
    }
}

/// 启动两个监听器，退出时停止接收并等待已接受的设备会话写完审计。
#[tokio::main]
async fn main() -> Result<()> {
    let config = Config::parse();
    let central = central::Client::new(&config.central_internal_url, &config.service_token)?;
    let log_filter = tracing_subscriber::EnvFilter::builder()
        .with_default_directive(tracing::level_filters::LevelFilter::INFO.into())
        .from_env_lossy();
    tracing_subscriber::fmt()
        .with_env_filter(log_filter)
        .with_target(false)
        .init();
    let limits = mysql::PoolLimits {
        max_connections: config.db_max_open_conns,
        ..mysql::PoolLimits::default()
    };
    let (mysql, redis) = tokio::try_join!(
        mysql::connect(
            &config.database_url,
            &config.mysql_ca,
            limits,
            mysql::Isolation::ReadCommitted
        ),
        redis_stream::connect(&config.redis_url),
    )?;
    let outbox_table = if config.unified_database {
        outbox::Table::Unified
    } else {
        outbox::Table::Dedicated
    };
    outbox_table.validate(&mysql).await?;
    let http = TcpListener::bind(config.http_addr)
        .await
        .context("绑定 Gateway 内网 HTTP 失败")?;
    let dc589 = TcpListener::bind(config.dc589_addr)
        .await
        .context("绑定 DC589 TCP 失败")?;
    let stop = CancellationToken::new();
    let stop_devices = CancellationToken::new();
    let registry = Arc::new(device::Registry::default());
    let latest = Arc::new(repo::LatestSamples::default());
    let scanners = Arc::new(ops::Scanners::default());
    let connections = Arc::new(device::ConnectionLimit::new(
        config.device_max_connections as usize,
    ));
    let schema = if config.unified_database {
        "wattharbor"
    } else {
        "gateway_db"
    };
    let metrics = Metrics::new("gateway", vec![(schema, mysql.clone())])?;
    let exporter = metrics.clone();
    let router = Router::new()
        .route("/health/live", get(|| async { StatusCode::OK }))
        .route("/health/ready", get(ready))
        .route(
            "/metrics",
            get(move |State(health): State<Health>| async move {
                exporter.response(&health.connections.metrics())
            }),
        )
        .with_state(Health {
            mysql: mysql.clone(),
            redis: redis.clone(),
            stop: stop.clone(),
            connections: connections.clone(),
        })
        .merge(
            http_api::router(
                mysql.clone(),
                config.service_token,
                latest.clone(),
                registry.clone(),
                central,
            )
            .layer(Extension(scanners.clone())),
        )
        .fallback(|| async { StatusCode::NOT_FOUND })
        .layer(middleware::from_fn_with_state(metrics, Metrics::observe));
    tracing::info!(http = %http.local_addr()?, dc589 = %dc589.local_addr()?, "Gateway 开始监听");

    let mut services = JoinSet::new();
    let http_stop = stop.clone();
    let close_devices = stop_devices.clone();
    let operations = registry.tasks.clone();
    services.spawn(async move {
        let result = axum::serve(http, router)
            .with_graceful_shutdown(http_stop.cancelled_owned())
            .await
            .context("Gateway HTTP 服务退出");
        operations.close();
        operations.wait().await;
        close_devices.cancel();
        result
    });
    services.spawn(device::serve(
        dc589,
        device::Runtime {
            db: mysql.clone(),
            outbox: outbox_table,
            connections,
            latest,
            registry: registry.clone(),
        },
        stop.clone(),
        stop_devices,
    ));
    services.spawn(outbox::run(
        mysql.clone(),
        outbox_table,
        redis,
        scanners.clone(),
        stop.clone(),
    ));
    services.spawn(commands::retry_stops(
        mysql.clone(),
        registry,
        scanners.clone(),
        stop.clone(),
    ));
    services.spawn(ops::maintain_sync_history(
        mysql.clone(),
        scanners,
        stop.clone(),
    ));
    let mut result = tokio::select! {
        result = shutdown() => result,
        exiting = services.join_next() => exiting.expect("已启动 Gateway 服务任务").context("Gateway 服务任务未正常退出").and_then(|result| result),
    };
    stop.cancel();
    while let Some(exiting) = services.join_next().await {
        result = result.and(
            exiting
                .context("Gateway 服务任务未正常退出")
                .and_then(|result| result),
        );
    }
    mysql.close().await;
    result
}

/// 等待 Ctrl+C 或容器发送的 SIGTERM。
async fn shutdown() -> Result<()> {
    #[cfg(unix)]
    {
        use tokio::signal::unix::{SignalKind, signal};
        let mut sigterm = signal(SignalKind::terminate()).context("注册 SIGTERM 失败")?;
        tokio::select! {
            result = tokio::signal::ctrl_c() => result.context("等待退出信号失败"),
            _ = sigterm.recv() => Ok(()),
        }
    }
    #[cfg(not(unix))]
    tokio::signal::ctrl_c().await.context("等待退出信号失败")
}
