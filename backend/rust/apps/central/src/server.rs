//! 组装 Central 的资源及 HTTP 监听器。

use std::{
    net::{IpAddr, SocketAddr},
    path::PathBuf,
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};

use anyhow::{Context, Result, ensure};
use axum::{Router, extract::State, http::StatusCode, middleware, routing::get};
use backend_infra::{
    diagnostics::Scanners,
    http::trace,
    metrics::Metrics,
    mysql,
    outbox::{self, Queue},
    redis_stream, service_client,
};
use clap::Args;
use ipnet::IpNet;
use redis::aio::ConnectionManager;
use sqlx::MySqlPool;
use tokio::{net::TcpListener, task::JoinSet, time::timeout};
use tokio_util::{sync::CancellationToken, task::TaskTracker};

use crate::{
    admin, announcements, card, charging,
    charging::pricing::Catalogue,
    discovery::Discovery,
    jwt::Jwt,
    operations as internal_ops,
    payment_channel::{Mode as PaymentMode, WechatConfig},
    payments::Payments,
    refunds::Refunds,
    schedule::Scheduler,
    stations,
    user::{self, LoginMode},
    web,
};

#[derive(Args)]
pub struct Config {
    /// 与现有公开 HTTP 入口共用监听配置。
    #[arg(long, env = "APP_HTTP_ADDR", default_value = "0.0.0.0:8080", value_parser = address)]
    http_addr: SocketAddr,
    /// 仅在受控内网监听。
    #[arg(long, env = "CENTRAL_INTERNAL_ADDR", default_value = "127.0.0.1:8081", value_parser = address)]
    internal_addr: SocketAddr,
    #[arg(
        long,
        env = "DATABASE_URL_CENTRAL",
        hide = true,
        hide_env_values = true
    )]
    database_url: String,
    /// 配置后接管原 Worker 数据库的定时任务和执行历史。
    #[arg(long, env = "DATABASE_URL_WORKER", hide = true, hide_env_values = true)]
    worker_url: Option<String>,
    #[arg(long, env = "MYSQL_CA_PATH")]
    mysql_ca: PathBuf,
    #[arg(long, env = "DB_MAX_OPEN_CONNS", default_value_t = 20, value_parser = clap::value_parser!(u32).range(1..))]
    db_max_open_conns: u32,
    #[arg(long, env = "REDIS_CACHE_URL", hide = true, hide_env_values = true)]
    redis_url: String,
    /// 配置后接管用户和后台业务 Outbox 发布。
    #[arg(long, env = "REDIS_STREAM_URL", hide = true, hide_env_values = true)]
    stream_url: Option<String>,
    #[arg(long, env = "JWT_SECRET", hide = true, hide_env_values = true)]
    jwt_secret: String,
    /// Gateway 内部请求使用相同令牌。
    #[arg(long, env = "SERVICE_TOKEN", hide = true, hide_env_values = true, value_parser = clap::builder::NonEmptyStringValueParser::new())]
    service_token: String,
    /// 配置受控 Gateway 地址后接管待启动与启动回执自动扫描。
    #[arg(long, env = "GATEWAY_REMOTE_URL")]
    gateway_remote_url: Option<String>,
    #[arg(long, env = "LOGIN_MODE", default_value = "wechat")]
    login_mode: LoginMode,
    /// 支付渠道停用时仍保留持久退款任务，模拟和微信直连各自核对交易来源。
    #[arg(long, env = "PAYMENT_MODE", default_value = "disabled")]
    payment_mode: PaymentMode,
    #[command(flatten)]
    wechat_payment: WechatConfig,
    #[arg(long, env = "WECHAT_APPID", hide_env_values = true)]
    wechat_app_id: Option<String>,
    #[arg(long, env = "WECHAT_SECRET", hide = true, hide_env_values = true)]
    wechat_secret: Option<String>,
    /// 导出文件目录，默认使用系统临时目录。
    #[arg(long, env = "EXPORT_DIR")]
    export_dir: Option<PathBuf>,
    /// 生产镜像的前端目录，包含 admin 与 h5 两个子目录。
    #[arg(long, env = "WEB_ROOT")]
    web_root: Option<PathBuf>,
    /// 逗号分隔的受信代理 IP 或网段，默认忽略所有转发头。
    #[arg(long, env = "ADMIN_TRUSTED_PROXIES", value_delimiter = ',')]
    admin_trusted_proxies: Vec<String>,
    #[arg(long, env = "ADMIN_BOOTSTRAP_USER")]
    admin_bootstrap_user: Option<String>,
    #[arg(
        long,
        env = "ADMIN_BOOTSTRAP_PASSWORD",
        hide = true,
        hide_env_values = true
    )]
    admin_bootstrap_password: Option<String>,
}

/// 原配置同时接受 `:端口` 和完整地址。
fn address(value: &str) -> Result<SocketAddr, std::net::AddrParseError> {
    if value.starts_with(':') {
        return format!("0.0.0.0{value}").parse();
    }
    value.parse()
}

#[derive(Clone)]
struct Health {
    mysql: MySqlPool,
    worker: Option<MySqlPool>,
    cache: ConnectionManager,
    stream: Option<ConnectionManager>,
    stop: CancellationToken,
    sync_ready: Option<Arc<AtomicBool>>,
}

async fn ready(State(health): State<Health>) -> (StatusCode, &'static str) {
    let ready_to_sync = || {
        health
            .sync_ready
            .as_ref()
            .is_none_or(|ready| ready.load(Ordering::Acquire))
    };
    if !ready_to_sync() {
        return (StatusCode::SERVICE_UNAVAILABLE, "degraded");
    }
    tokio::select! {
        biased;
        _ = health.stop.cancelled() => (StatusCode::SERVICE_UNAVAILABLE, "degraded"),
        outcome = timeout(Duration::from_secs(2), async {
            tokio::try_join!(
                mysql::ping(&health.mysql),
                async {
                    if let Some(worker) = &health.worker {
                        mysql::ping(worker).await?;
                    }
                    Ok(())
                },
                redis_stream::ping(&health.cache),
                async {
                    if let Some(stream) = &health.stream {
                        redis_stream::ping(stream).await?;
                    }
                    Ok(())
                },
            )
        }) => match outcome {
            Ok(Ok(_)) if !health.stop.is_cancelled() && ready_to_sync() => (StatusCode::OK, "ok"),
            _ => (StatusCode::SERVICE_UNAVAILABLE, "degraded"),
        }
    }
}

pub async fn run(
    config: Config,
    auto_stop_clock: impl Fn() -> time::OffsetDateTime + Send + Sync + 'static,
) -> Result<()> {
    let web = web::router(config.web_root)?;
    let gateway = config
        .gateway_remote_url
        .as_deref()
        .filter(|value| !value.is_empty())
        .map(|url| service_client::Client::new(url, &config.service_token))
        .transpose()?;
    let sync_ready = gateway.as_ref().map(|_| Arc::new(AtomicBool::new(false)));
    let jwt = Arc::new(Jwt::new(&config.jwt_secret)?);
    let trusted = config
        .admin_trusted_proxies
        .iter()
        .map(|entry| entry.trim())
        .filter(|entry| !entry.is_empty())
        .map(|entry| {
            entry
                .parse::<IpNet>()
                .or_else(|_| entry.parse::<IpAddr>().map(IpNet::from))
                .context("ADMIN_TRUSTED_PROXIES 中的 IP 或网段无效")
        })
        .collect::<Result<Vec<_>>>()?;
    let exchanger = user::Login::new(
        config.login_mode,
        config.wechat_app_id.clone(),
        config.wechat_secret,
    )?;
    ensure!(
        config.http_addr != config.internal_addr,
        "Central 公开和内网 HTTP 需要独立监听地址"
    );
    tracing_subscriber::fmt()
        .with_env_filter(
            tracing_subscriber::EnvFilter::builder()
                .with_default_directive(tracing::level_filters::LevelFilter::INFO.into())
                .from_env_lossy(),
        )
        .with_target(false)
        .init();
    let limits = mysql::PoolLimits {
        max_connections: config.db_max_open_conns,
        ..mysql::PoolLimits::default()
    };
    let worker_url = config.worker_url.as_deref().filter(|url| !url.is_empty());
    let unified = worker_url == Some(config.database_url.as_str());
    let (db, worker, cache, stream) = tokio::try_join!(
        mysql::connect(
            &config.database_url,
            &config.mysql_ca,
            limits,
            mysql::Isolation::RepeatableRead
        ),
        async {
            match worker_url.filter(|url| *url != config.database_url) {
                Some(url) => Ok(Some(
                    mysql::connect(
                        url,
                        &config.mysql_ca,
                        limits,
                        mysql::Isolation::ReadCommitted,
                    )
                    .await
                    .context("连接定时任务数据库")?,
                )),
                None => Ok(None),
            }
        },
        redis_stream::connect(&config.redis_url),
        async {
            match config.stream_url.as_deref().filter(|url| !url.is_empty()) {
                Some(url) => Ok(Some(
                    redis_stream::connect(url).await.context("连接业务事件流")?,
                )),
                None => Ok(None),
            }
        },
    )?;
    let schema = if unified { "wattharbor" } else { "central_db" };
    let mut metric_pools = vec![(schema, db.clone())];
    if let Some(worker) = &worker {
        metric_pools.push(("worker_db", worker.clone()));
    }
    let metrics = Metrics::new("central", metric_pools)?;
    let worker = worker.or_else(|| worker_url.map(|_| db.clone()));
    if stream.is_some() {
        tokio::try_join!(Queue::User.validate(&db), Queue::Admin.validate(&db))?;
    }
    let channel = config
        .payment_mode
        .provider(config.wechat_app_id.as_deref(), config.wechat_payment)
        .await?;
    let refunds = Refunds::new(db.clone(), channel.clone());
    let auto_stop = charging::AutoStop::new(db.clone(), gateway.clone(), auto_stop_clock);
    let discovery = Discovery::new(db.clone(), gateway.clone());
    let catalogue = Catalogue::new(db.clone(), discovery.clone());
    let payments = Payments::new(
        db.clone(),
        cache.clone(),
        jwt.clone(),
        catalogue.clone(),
        channel,
        config.wechat_app_id,
    );
    admin::bootstrap(
        &db,
        config.admin_bootstrap_user,
        config.admin_bootstrap_password,
    )
    .await
    .context("初始化后台账号")?;
    let stop = CancellationToken::new();
    let operations = TaskTracker::new();
    let scheduler = Scheduler::new(worker.clone(), stop.clone(), operations.clone());
    let checks = Router::new()
        .route("/health/live", get(|| async { "ok" }))
        .route("/health/ready", get(ready))
        .with_state(Health {
            mysql: db.clone(),
            worker: worker.clone().filter(|_| !unified),
            cache: cache.clone(),
            stream: stream.clone(),
            stop: stop.clone(),
            sync_ready: sync_ready.clone(),
        });
    let scanners = Arc::new(Scanners::default());
    let export_directory = admin::ExportDirectory::new(config.export_dir);
    let public = checks
        .clone()
        .merge(web)
        .merge(internal_ops::metrics(metrics.clone(), gateway.clone()))
        .merge(user::router(
            db.clone(),
            cache.clone(),
            jwt.clone(),
            exchanger,
            gateway.clone(),
        ))
        .merge(payments.public_router())
        .merge(discovery.router())
        .merge(catalogue.router())
        .merge(announcements::router(db.clone()))
        .merge(stations::router(db.clone(), gateway.clone()))
        .merge(
            admin::router(
                db.clone(),
                cache,
                jwt,
                trusted,
                operations.clone(),
                gateway.clone(),
                scanners.clone(),
            )
            .layer(axum::Extension(export_directory.clone())),
        )
        .fallback(|| async { StatusCode::NOT_FOUND })
        .layer(middleware::from_fn(trace))
        .layer(middleware::from_fn_with_state(
            metrics.clone(),
            Metrics::observe,
        ));
    let alert_sync = crate::device_alerts::Sync::new(db.clone(), gateway.clone());
    let internal_routes = checks
        .merge(card::internal_router(
            db.clone(),
            discovery.clone(),
            catalogue.clone(),
            &config.service_token,
        ))
        .merge(charging::internal_router(db.clone(), &config.service_token))
        .merge(alert_sync.router(&config.service_token))
        .merge(auto_stop.router(&config.service_token))
        .merge(refunds.router(&config.service_token))
        .merge(payments.internal_router(&config.service_token))
        .merge(scheduler.router(&config.service_token))
        .merge(internal_ops::router(
            db.clone(),
            stream.clone(),
            scanners.clone(),
            &config.service_token,
        ))
        .merge(internal_ops::metrics(metrics.clone(), gateway.clone()))
        .fallback(|| async { StatusCode::NOT_FOUND })
        .layer(middleware::from_fn(trace))
        .layer(middleware::from_fn_with_state(metrics, Metrics::observe));
    let (http, internal) = tokio::try_join!(
        async {
            TcpListener::bind(config.http_addr)
                .await
                .context("绑定 Central 公开 HTTP")
        },
        async {
            TcpListener::bind(config.internal_addr)
                .await
                .context("绑定 Central 内网 HTTP")
        },
    )?;
    tracing::info!(http = %http.local_addr()?, internal = %internal.local_addr()?, "Central 开始监听");
    let mut services = JoinSet::new();
    for (listener, router) in [(http, public), (internal, internal_routes)] {
        let cancel = stop.clone();
        services.spawn(async move {
            axum::serve(
                listener,
                router.into_make_service_with_connect_info::<SocketAddr>(),
            )
            .with_graceful_shutdown(cancel.cancelled_owned())
            .await
            .context("Central HTTP 服务退出")
        });
    }
    if let Some(stream) = stream {
        services.spawn(outbox::run(
            db.clone(),
            Queue::User,
            stream.clone(),
            scanners.clone(),
            stop.clone(),
        ));
        services.spawn(outbox::run(
            db.clone(),
            Queue::Admin,
            stream,
            scanners.clone(),
            stop.clone(),
        ));
    }
    if let Some((gateway, ready)) = gateway.zip(sync_ready) {
        services.spawn(alert_sync.run(scanners.clone(), stop.clone()));
        services.spawn(auto_stop.run(scanners.clone(), stop.clone()));
        services.spawn(card::run(
            db.clone(),
            discovery,
            catalogue,
            gateway.clone(),
            scanners.clone(),
            stop.clone(),
        ));
        services.spawn(charging::run_sync(
            db.clone(),
            gateway,
            ready,
            scanners.clone(),
            stop.clone(),
        ));
    }
    services.spawn(charging::run_billing(
        db.clone(),
        scanners.clone(),
        stop.clone(),
    ));
    services.spawn(admin::run_export_cleanup(
        db.clone(),
        export_directory,
        scanners.clone(),
        stop.clone(),
    ));
    if worker.is_some() {
        services.spawn(scheduler.run(scanners.clone()));
    }
    if refunds.enabled() {
        services.spawn(refunds.run(scanners, stop.clone()));
    }
    let mut result = tokio::select! {
        result = shutdown_signal() => result,
        result = services.join_next() => result.expect("已启动 Central 监听服务").context("Central 服务任务异常").and_then(|result| result),
    };
    stop.cancel();
    while let Some(service) = services.join_next().await {
        result = result.and(
            service
                .context("Central 服务任务异常")
                .and_then(|result| result),
        );
    }
    operations.close();
    operations.wait().await;
    db.close().await;
    if let Some(worker) = worker {
        worker.close().await;
    }
    result
}

/// 退出前停止接收请求，再等待已受理的 HTTP 请求。
async fn shutdown_signal() -> Result<()> {
    #[cfg(unix)]
    {
        use tokio::signal::unix::{SignalKind, signal};
        let mut term = signal(SignalKind::terminate()).context("注册 SIGTERM 失败")?;
        tokio::select! {
            result = tokio::signal::ctrl_c() => result.context("等待退出信号失败"),
            _ = term.recv() => Ok(()),
        }
    }
    #[cfg(not(unix))]
    tokio::signal::ctrl_c().await.context("等待退出信号失败")
}
